// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

// Only the disposable systemd container owns the account, journal and daemon.
func TestSSHKeyRotationOnRealDocker(t *testing.T) {
	const inside = "DOCKWELL_SSH_FIXTURE"
	if os.Getenv(inside) == "1" {
		if _, err := os.Stat("/run/dockwell-ssh-fixture"); err != nil {
			t.Fatal(err)
		}
		exerciseOpenSSH(t)
		return
	}
	dockertest.Real(t)
	dir := t.TempDir()
	name := "dockwell-ssh-" + strings.ToLower(dockertest.Scope(t))
	docker := func(t *testing.T, args ...string) string {
		t.Helper()
		if socket := os.Getenv(dockertest.EnvReal); socket != "1" {
			args = append([]string{"--host", "unix://" + socket}, args...)
		}
		out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", filepath.Join(dir, "agent.test"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	const image = `ARG BASE
FROM ${BASE}
ENV container=docker
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus openssh-server openssh-client e2fsprogs && useradd -m -s /bin/sh deploy && systemctl enable ssh
COPY agent.test /agent.test
CMD ["/bin/sh","-ec","test -w /sys/fs/cgroup/cgroup.controllers || mount -o remount,rw /sys/fs/cgroup; exec /sbin/init --unit=multi-user.target"]
`
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(image), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, base := range []string{"ubuntu:20.04", "debian:12", "debian:13"} {
		t.Run(base, func(t *testing.T) {
			docker(t, "build", "--build-arg", "BASE="+base, "-t", name, dir)
			defer docker(t, "image", "rm", name)
			container := strings.TrimSpace(docker(t, "run", "-d", "--privileged", "--cgroupns=private", "--network=none", "--tmpfs", "/run", "--tmpfs", "/run/lock", name))
			defer docker(t, "rm", "-fv", container)
			docker(t, "exec", container, "sh", "-ec", `
 for i in $(seq 1 60); do systemctl is-active --quiet ssh && break; sleep 1; done
 systemctl is-active ssh systemd-journald
 touch /run/dockwell-ssh-fixture
 mkdir -p /etc/ssh/sshd_config.d
 echo 'MaxAuthTries 2' >/etc/ssh/sshd_config.d/01-test.conf
 # The fixture makes many intentionally failed logins from one IP.
 if sshd -T | grep -q '^persourcepenalties '; then echo 'PerSourcePenalties no' >>/etc/ssh/sshd_config.d/01-test.conf; fi
 systemctl restart ssh
 # Pin the fixture's own public host key for every client, including the
 # long-lived session. Older clients may not create root's ~/.ssh on login.
 sed 's/^/127.0.0.1 /' /etc/ssh/ssh_host_ed25519_key.pub >/run/fixture-known-hosts
 cat >/usr/local/bin/fixture-ssh <<'EOF'
#!/bin/sh
exec ssh -F /dev/null -o BatchMode=yes -o HostKeyAlgorithms=ssh-ed25519 \
  -o UserKnownHostsFile=/run/fixture-known-hosts -o StrictHostKeyChecking=yes "$@"
EOF
 chmod 700 /usr/local/bin/fixture-ssh
 for key in old new other1 other2 other3; do ssh-keygen -q -t ed25519 -N '' -f "/run/$key"; done
 install -d -m700 -o deploy /home/deploy/.ssh
 install -m600 -o deploy /run/old.pub /home/deploy/.ssh/authorized_keys
 `)
			out := docker(t, "exec", "-e", inside+"=1", container, "/agent.test", "-test.run", "^TestSSHKeyRotationOnRealDocker$", "-test.v", "-test.timeout=4m")
			if !strings.Contains(out, "--- PASS: TestSSHKeyRotationOnRealDocker ") || strings.Contains(out, "--- SKIP:") {
				t.Fatal(out)
			}
		})
	}
}

func exerciseOpenSSH(t *testing.T) {
	ctx := t.Context()
	run := func(script string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "sh", "-ec", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	const file = "/home/deploy/.ssh/authorized_keys"
	old, newKey := run("cat /run/old.pub"), run("cat /run/new.pub")
	oldFP := parseSSHKeys([]byte(old))[0].key.Fingerprint
	dir := t.TempDir()
	restart := func() *sshReader {
		r := newSSHReader(Config{Tools: &hosttool.Runner{}})
		r.rotations = dir
		return r
	}
	r := restart()
	ask := &wire.SshKeyRotation{Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", PublicKey: newKey, Replace: oldFP}}
	reject := func() {
		t.Helper()
		if _, err := r.previewRotation(ctx, ask); err == nil {
			t.Fatal("unsafe rotation accepted")
		}
	}
	// Before the first login even a valid public key can only be added.
	run("echo 'sshd[101]: Accepted publickey for deploy from 127.0.0.1 port 60000 ssh2: ED25519 " + oldFP + "' >/var/log/auth.log")
	reject()
	if plan := rotationPlan(t, r, &wire.SshKeyRotation{Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", PublicKey: newKey}}); plan.Reviewed.AddOnly == "" {
		t.Fatal("trusted auth.log alone")
	}
	run("/usr/local/bin/fixture-ssh -o IdentitiesOnly=yes -i /run/old deploy@127.0.0.1 true && journalctl --sync")
	rotationPlan(t, r, ask)
	if supportsExpiry("OpenSSH_8.1p1") || !supportsExpiry(r.version(ctx)) {
		t.Fatal("wrong expiry version boundary")
	}
	run("chattr +i " + file)
	reject()
	run("chattr -i " + file)
	run("mv " + file + " /home/deploy/keys && ln -s ../keys " + file)
	reject()
	run("rm " + file + " && mv /home/deploy/keys " + file)
	run("echo '# Ansible managed' >>" + file)
	reject()
	run("cat /run/old.pub >" + file)
	const drop = "/etc/ssh/sshd_config.d/02-check.conf"
	for _, rule := range []string{"AuthorizedKeysCommand /bin/false\nAuthorizedKeysCommandUser root", "AuthenticationMethods publickey,keyboard-interactive\nKbdInteractiveAuthentication yes", "Match LocalAddress 127.0.0.1 LocalPort 22\n PubkeyAuthentication no"} {
		run("printf '%s\\n' '" + rule + "' >" + drop)
		reject()
		run("rm " + drop)
	}
	run("echo 'PermitRootLogin no' >" + drop)
	if _, err := r.rotationSettings(ctx, sshAccount{name: "root", home: "/root"}, nil, true); err == nil {
		t.Fatal("root login policy ignored")
	}
	run("rm " + drop)
	// Keep the running daemon more restrictive than the on-disk settings.
	// A real unsigned probe must back the new line out before asking for proof.
	run("echo 'DenyUsers deploy' >" + drop + "; systemctl restart ssh; rm " + drop)
	denied := rotationPlan(t, r, ask)
	denied.Change = "denied"
	advanceKeys(t, r, denied, "failed")
	if run("cat "+file) != old {
		t.Fatal("the rejected line was left behind")
	}
	run("systemctl restart ssh")
	remove := &wire.SshKeyRotation{Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", Remove: oldFP, Keep: parseSSHKeys([]byte(newKey))[0].key.Fingerprint}}
	for _, opts := range []string{"", "no-pty ", "restrict ", `expiry-time="20991231" `} {
		run("cat /run/old.pub >" + file)
		if opts != "" {
			run("printf '%s' '" + opts + newKey + "' >>" + file)
		}
		if _, err := r.previewRotation(ctx, remove); err == nil {
			t.Fatalf("removed last unrestricted key with options %q", opts)
		}
	}
	run("cat /run/old.pub >" + file)
	login := func(ctx context.Context, key, command string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "/usr/local/bin/fixture-ssh", "-o", "IdentitiesOnly=yes", "-i", "/run/"+key, "deploy@127.0.0.1", command)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	live := login(ctx, "old", "sleep 120")
	time.Sleep(time.Second)
	q := rotationPlan(t, r, ask)
	if len(q.Reviewed.Sessions) == 0 || q.Reviewed.Sessions[0].Fingerprint != oldFP {
		t.Fatalf("old login absent from review: %v", q.Reviewed.Sessions)
	}
	if _, err := r.advanceLocked(ctx, q, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	advanceKeys(t, restart(), q, "waiting")
	restarted := restart()
	m := &access.Manager{SSH: &sshSettings{reader: restarted}, SSHReservation: restarted.settingsReservation}
	if _, err := m.CheckSSH(ctx, nil); err == nil || !strings.Contains(err.Error(), q.Change) {
		t.Fatalf("settings reservation: %v", err)
	}
	if _, err := restarted.previewRotation(ctx, ask); err == nil || !strings.Contains(err.Error(), q.Change) {
		t.Fatalf("key reservation: %v", err)
	}
	run("echo '# other writer' >>" + file)
	if _, err := r.advanceRotation(ctx, q); err == nil {
		t.Fatal("ignored outside edit")
	}
	run("sed -i '$d' " + file)
	run(`eval "$(ssh-agent -s)"
 trap 'ssh-agent -k' EXIT
 ssh-add /run/other1 /run/other2 /run/other3 /run/new
 if /usr/local/bin/fixture-ssh deploy@127.0.0.1 true 2>/run/attempt; then exit 1; fi
 grep -i 'too many authentication failures' /run/attempt
 /usr/local/bin/fixture-ssh -o IdentitiesOnly=yes -i /run/new.pub deploy@127.0.0.1 true`)
	prove := func(q *wire.SshKeyRotation, key string) *v1.SshKeyProgress {
		time.Sleep(100 * time.Millisecond)
		login(ctx, key, fmt.Sprintf("exec /bin/sh -c '%s' %s", sshProofScript, q.Reviewed.Challenge))
		for range 40 {
			time.Sleep(250 * time.Millisecond)
			rec, err := r.readRotation(r.receiptPath(q.Change))
			if err != nil {
				t.Fatal(err)
			}
			proof, err := restart().rotationProof(ctx, rec)
			if err != nil {
				t.Fatal(err)
			}
			if proof == nil {
				continue
			}
			checkJournalIdentity(t, r, rec, proof)
			for _, phase := range []string{"waiting", "proven", "committed"} {
				if _, err := restart().advanceLocked(ctx, q, phase, proof, nil); err != nil {
					t.Fatal(err)
				}
			}
			// Once committed, Stop cannot take the proven key back off.
			q.Operation = "cancel"
			advanceKeys(t, restart(), q, "removed")
			q.Operation = "ack"
			return advanceKeys(t, restart(), q, "removed")
		}
		t.Fatalf("proof missing: %s", run("journalctl -u ssh -n 20 --no-pager"))
		return nil
	}
	receipt := prove(q, "new")
	if run("cat "+file) != newKey {
		t.Fatal("old key still present")
	}
	run(fmt.Sprintf("kill -0 %d", live.Process.Pid))
	undo := &wire.SshKeyRotation{Operation: "undo", Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", Remove: q.Reviewed.Added.Fingerprint}, Reviewed: &v1.HostSshKeys{BeforeHash: receipt.Hash}, Add: q.Remove}
	run("echo '# edited' >>" + file)
	if _, err := r.previewRotation(ctx, undo); err == nil {
		t.Fatal("undo ignored changed hash")
	}
	run("cat /run/new.pub >" + file)
	back := rotationPlan(t, r, undo)
	back.Change = "undo"
	advanceKeys(t, r, back, "waiting")
	if pending := run("cat " + file); !strings.HasPrefix(pending, newKey+"expiry-time=") || !strings.HasSuffix(pending, old) {
		t.Fatal("undo removed the new key before proof")
	}
	prove(back, "old")
	if run("cat "+file) != old {
		t.Fatal("undo changed original line")
	}
	// Password sign-in is the alternative only on the single-server route.
	run("echo deploy:$(cat /proc/sys/kernel/random/uuid) | chpasswd; cat /run/new.pub >>" + file)
	remove.Request.Remove, remove.Request.Keep, remove.Request.PasswordRoute = remove.Request.Keep, "", true
	password := rotationPlan(t, r, remove)
	password.Change = "password"
	advanceKeys(t, r, password, "removed")
	password.Operation = "ack"
	advanceKeys(t, r, password, "removed")
	if run("cat "+file) != old {
		t.Fatal("password route lost the wrong key")
	}
	clean := rotationPlan(t, r, ask)
	clean.Change = "clean"
	advanceKeys(t, r, clean, "waiting")
	cleanRec, err := r.readRotation(r.receiptPath(clean.Change))
	if err != nil {
		t.Fatal(err)
	}
	cleanRec.Progress.Expiry.Seconds = time.Now().Add(-time.Hour).Unix()
	if err := r.saveRotation(cleanRec); err != nil {
		t.Fatal(err)
	}
	advanceKeys(t, restart(), clean, "expired")
	if run("cat "+file) != old {
		t.Fatal("matching hash cleanup left the pending line")
	}
	// Advance the expiry fixture without changing the host's clock.
	expired := rotationPlan(t, r, ask)
	expired.Change = "expired"
	advanceKeys(t, r, expired, "waiting")
	rec, err := r.readRotation(r.receiptPath(expired.Change))
	if err != nil {
		t.Fatal(err)
	}
	rec.Progress.Expiry.Seconds = time.Now().Add(-time.Hour).Unix()
	rec.Pending = []byte("expiry-time=\"20010101000000\" " + newKey)
	rec.Progress.Hash = keysHash(append([]byte(old), rec.Pending...))
	if err := r.saveRotation(rec); err != nil {
		t.Fatal(err)
	}
	run("printf '%s' '" + old + string(rec.Pending) + "# outside edit\n' >" + file)
	out, err := exec.CommandContext(ctx, "/usr/local/bin/fixture-ssh", "-o", "IdentitiesOnly=yes", "-i", "/run/new", "deploy@127.0.0.1", "true").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "Permission denied") {
		t.Fatalf("expected an authentication failure for the expired key, got %v: %s", err, out)
	}
	advanceKeys(t, r, expired, "expired")
	if r.expiredWarning("deploy", parseSSHKeys([]byte(run("cat "+file)))) == "" {
		t.Fatal("missing cleanup warning")
	}
}

func checkJournalIdentity(t *testing.T, r *sshReader, rec *rotationReceipt, proof *v1.SshKeyProof) {
	t.Helper()
	sessions, err := r.sessions(t.Context(), []uint16{22})
	if err != nil {
		t.Fatal(err)
	}
	entries, _, err := r.sshJournalLog(t.Context(), rec.Started, true)
	if err != nil {
		t.Fatal(err)
	}
	trial := &access.SSHChange{Account: proof.Account, ProofKeys: []string{proof.Fingerprint}, StartedAt: rec.Started}
	for i := range sessions {
		s := &sessions[i]
		if s.Inode != proof.Inode {
			continue
		}
		for _, entry := range entries {
			if sessionAuthentication(r.proc(), s, entry, trial) == nil {
				continue
			}
			wrong := entry
			wrong.PID = "1"
			if sessionAuthentication(r.proc(), s, wrong, trial) != nil {
				t.Fatal("accepted another PID")
			}
			wrong = entry
			wrong.Message = strings.Replace(wrong.Message, fmt.Sprintf(" port %d ", s.Peer.Port()), " port 1 ", 1)
			if sessionAuthentication(r.proc(), s, wrong, trial) != nil {
				t.Fatal("accepted another port")
			}
			return
		}
	}
	t.Fatal("live session lost its journal identity")
}
