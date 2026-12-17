// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
)

const (
	fixtureOld   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOo8aYl+Fb2y0L53TbVo7kP1E9qnqqVxYz8SSpBBt+/G old workstation\n"
	fixtureNew   = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEo8aYl+Fb2y0L53TbVo7kP1E9qnqqVxYz8SSpBBt+/G new workstation\n"
	rotationPath = "deploy/.ssh/authorized_keys"
)

func rotationStand(t *testing.T) (standIns, *sshReader, *wire.SshKeyRotation) {
	t.Helper()
	s := newStandIns(t)
	s.file(t, "etc/passwd", fmt.Sprintf("deploy:x:%d:%d::/deploy:/bin/sh\n", max(os.Getuid(), 1), os.Getgid()), 0o600)
	s.file(t, "etc/group", "", 0o600)
	s.file(t, "etc/shadow", "deploy:active:0", 0o600)
	s.file(t, "proc/uptime", "101.2 0", 0o600)
	s.file(t, "proc/net/tcp", "header\n", 0o600)
	s.file(t, rotationPath, fixtureOld, 0o600)
	s.tool(t, "usr/sbin/sshd", "if [ \"$1\" = -V ]; then echo OpenSSH_9.6; exit 0; fi\ncat <<END\n"+ubuntuSSHD+"authenticationmethods any\nEND")
	s.tool(t, "usr/bin/journalctl", fmt.Sprintf(`echo '{"_UID":"0","_PID":"101","SYSLOG_IDENTIFIER":"sshd","__REALTIME_TIMESTAMP":"%d","MESSAGE":"Accepted publickey for deploy from 192.0.2.5 port 42000 ssh2: ED25519 SHA256:old"}'`, time.Now().UnixMicro()))
	r := newSSHReader(Config{Tools: s.runner()})
	r.rotations = t.TempDir()
	r.precheck = func(context.Context, string, uint32, []byte) error { return nil }
	q := &wire.SshKeyRotation{Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", PublicKey: fixtureNew, Replace: parseSSHKeys([]byte(fixtureOld))[0].key.Fingerprint}}
	return s, r, q
}

func rotationPlan(t *testing.T, r *sshReader, ask *wire.SshKeyRotation) *wire.SshKeyRotation {
	t.Helper()
	q, err := r.previewRotation(t.Context(), ask)
	if err != nil {
		t.Fatal(err)
	}
	q.Step = "server"
	q.Change = "change"
	q.Reviewed.Host = "web"
	if q.Reviewed.Address == "" {
		q.Reviewed.Address = "192.0.2.15"
	}
	return q
}

func advanceKeys(t *testing.T, r *sshReader, q *wire.SshKeyRotation, phase string) *v1.SshKeyProgress {
	t.Helper()
	p, err := r.advanceRotation(t.Context(), q)
	if err != nil || p.GetPhase() != phase {
		t.Fatalf("want phase %s, got %v, %v", phase, p, err)
	}
	return p
}

func keyFile(t *testing.T, s standIns) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(string(s), rotationPath))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSSHRotationConnection(t *testing.T) {
	s, r, _ := rotationStand(t)
	start := time.Now().Truncate(time.Second)
	s.file(t, "proc/stat", fmt.Sprintf("btime %d", start.Unix()-100), 0o600)
	s.file(t, "proc/101/stat", "101 (sshd) S 1"+strings.Repeat(" 0", 17)+" 10000", 0o600)
	session := access.SSHSession{User: "deploy", PID: 101, Local: netip.MustParseAddrPort("10.0.0.5:2222"), Peer: netip.MustParseAddrPort("192.0.2.5:42000")}
	trial := &access.SSHChange{Account: "deploy", ProofKeys: []string{"SHA256:kept"}, StartedAt: start.Add(-time.Second)}
	e := sshJournalEntry{At: strconv.FormatInt(start.UnixMicro(), 10), PID: "101", UID: "0", Identifier: "sshd", Message: "Accepted publickey for deploy from 192.0.2.5 port 42000 ssh2: ED25519 SHA256:kept"}
	if sessionAuthentication(r.proc(), &session, e, trial) == nil {
		t.Fatal("rejected the verified connection")
	}
	for name, edit := range map[string]func(*sshJournalEntry){
		"other PID":   func(x *sshJournalEntry) { x.PID = "102" },
		"other port":  func(x *sshJournalEntry) { x.Message = strings.ReplaceAll(x.Message, "42000", "42001") },
		"auth.log":    func(x *sshJournalEntry) { x.UID = ""; x.Identifier = ""; x.PID = "" },
		"certificate": func(x *sshJournalEntry) { x.Message = strings.ReplaceAll(x.Message, "ED25519", "ED25519-CERT") },
		"late":        func(x *sshJournalEntry) { x.At = strconv.FormatInt(start.Add(121*time.Second).UnixMicro(), 10) },
		"wrong key":   func(x *sshJournalEntry) { x.Message = strings.ReplaceAll(x.Message, "kept", "wrong") },
	} {
		x := e
		edit(&x)
		if sessionAuthentication(r.proc(), &session, x, trial) != nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestSSHRotationRecovery(t *testing.T) {
	for _, phase := range []string{"prepared", "added", "waiting", "proven", "committed", "permanent", "removed"} {
		t.Run(phase, func(t *testing.T) {
			s, r, ask := rotationStand(t)
			q := rotationPlan(t, r, ask)
			proof := &v1.SshKeyProof{Fingerprint: q.Reviewed.Kept.Fingerprint, Peer: "192.0.2.5:42000", Listener: "10.0.0.5:2222"}
			observed := ""
			for range 8 {
				_, err := r.advanceLocked(t.Context(), q, observed, proof, nil)
				if err != nil {
					t.Fatal(err)
				}
				rec, err := r.readRotation(r.receiptPath(q.Change))
				if err != nil {
					t.Fatal(err)
				}
				observed = rec.Progress.Phase
				if observed == phase || phase == "prepared" && observed == "added" {
					break
				}
			}
			if phase == "prepared" {
				rec, err := r.readRotation(r.receiptPath(q.Change))
				if err != nil {
					t.Fatal(err)
				}
				rec.Intent, rec.After = "added", rec.Progress.Hash
				rec.Progress.Hash, rec.Progress.Phase = q.Reviewed.BeforeHash, "prepared"
				rec.Progress.WriteHashes = nil
				if err := r.saveRotation(rec); err != nil {
					t.Fatal(err)
				}
			}
			restarted := newSSHReader(Config{Tools: s.runner()})
			restarted.rotations = r.rotations
			restarted.precheck = r.precheck
			if phase == "added" || phase == "prepared" || phase == "waiting" {
				if err := restarted.settingsReservation(); err == nil {
					t.Fatal("lost reservation")
				}
				if _, err := restarted.previewRotation(t.Context(), ask); err == nil {
					t.Fatal("concurrent edit")
				}
				advanceKeys(t, restarted, q, "waiting")
				if !strings.Contains(keyFile(t, s), "expiry-time=") {
					t.Fatal("no expiry")
				}
				q.Operation = "cancel"
				advanceKeys(t, restarted, q, "cancelled")
				if keyFile(t, s) != fixtureOld {
					t.Fatal("did not back out exact line")
				}
				return
			}
			if phase == "committed" || phase == "permanent" {
				q.Operation = "cancel"
			}
			for range 2 {
				p := advanceKeys(t, restarted, q, "removed")
				if len(p.WriteHashes) != 3 || keyFile(t, s) != fixtureNew {
					t.Fatalf("resume wrote wrong keys: %v", p)
				}
			}
			if restarted.settingsReservation() == nil {
				t.Fatal("removed receipt lost its hold before audit")
			}
			q.Operation = "ack"
			advanceKeys(t, restarted, q, "removed")
			if err := restarted.settingsReservation(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSSHRotationExpiryAndRefusals(t *testing.T) {
	for _, edited := range []bool{false, true} {
		s, r, ask := rotationStand(t)
		q := rotationPlan(t, r, ask)
		advanceKeys(t, r, q, "waiting")
		rec, err := r.readRotation(r.receiptPath(q.Change))
		if err != nil {
			t.Fatal(err)
		}
		if edited {
			s.file(t, rotationPath, keyFile(t, s)+"# local\n", 0o600)
			if _, err := r.advanceRotation(t.Context(), q); err == nil {
				t.Fatal("ignored hash mismatch")
			}
		}
		rec.Progress.Expiry = timestamppb.New(time.Now().Add(-time.Minute))
		if err := r.saveRotation(rec); err != nil {
			t.Fatal(err)
		}
		advanceKeys(t, r, q, "expired")
		if (r.expiredWarning("deploy", parseSSHKeys([]byte(keyFile(t, s)))) != "") != edited || (keyFile(t, s) == fixtureOld) == edited {
			t.Fatal("unsafe cleanup")
		}
	}
	s, r, ask := rotationStand(t)
	r.precheck = func(context.Context, string, uint32, []byte) error { return errors.New("no PK_OK") }
	q := rotationPlan(t, r, ask)
	advanceKeys(t, r, q, "failed")
	if keyFile(t, s) != fixtureOld {
		t.Fatal("denied key left behind")
	}
	s.tool(t, "usr/bin/journalctl", "exit 0")
	if _, err := r.previewRotation(t.Context(), ask); err == nil {
		t.Fatal("no journal")
	}
	ask.Request.Replace = ""
	if rotationPlan(t, r, ask).Reviewed.AddOnly == "" {
		t.Fatal("missing Add-only reason")
	}
	s.file(t, rotationPath, "# Ansible managed\n"+fixtureOld, 0o600)
	if _, err := r.previewRotation(t.Context(), ask); err == nil {
		t.Fatal("managed file")
	}
	if supportsExpiry("OpenSSH_8.1p1") || !supportsExpiry("OpenSSH_8.2p1") {
		t.Fatal("expiry version")
	}
}

func TestSSHRotationPasswordAndKeptKey(t *testing.T) {
	s, r, ask := rotationStand(t)
	ask.Request.Remove, ask.Request.Replace, ask.Request.PublicKey, ask.Request.PasswordRoute = ask.Request.Replace, "", "", true
	for _, option := range []string{"restrict ", "no-pty ", `expiry-time="20991231" `, `command="true" `, `from="192.0.2.5" `} {
		s.file(t, rotationPath, fixtureOld+option+fixtureNew, 0o600)
		if _, err := r.previewRotation(t.Context(), ask); err == nil {
			t.Fatalf("counted %s", option)
		}
	}
	s.file(t, rotationPath, fixtureOld+fixtureNew, 0o600)
	q := rotationPlan(t, r, ask)
	advanceKeys(t, r, q, "removed")
	q.Operation = "ack"
	advanceKeys(t, r, q, "removed")
	if keyFile(t, s) != fixtureNew {
		t.Fatal("password removal failed")
	}
	undo := &wire.SshKeyRotation{Operation: "undo", Request: &v1.PlanSshKeyRotationRequest{Account: "deploy"}, Add: q.Remove, Reviewed: &v1.HostSshKeys{BeforeHash: keysHash([]byte(fixtureNew))}}
	back := rotationPlan(t, r, undo)
	back.Change = "undo"
	advanceKeys(t, r, back, "done")
	if !bytes.Equal([]byte(keyFile(t, s)), []byte(fixtureNew+fixtureOld)) {
		t.Fatal("lost original line")
	}
	if _, err := r.previewRotation(t.Context(), undo); err == nil {
		t.Fatal("undo ignored changed hash")
	}
}

func TestSSHRotationConnectionSettings(t *testing.T) {
	s, r, ask := rotationStand(t)
	q := rotationPlan(t, r, ask)
	advanceKeys(t, r, q, "waiting")
	proof := &v1.SshKeyProof{Account: "deploy", Fingerprint: q.Reviewed.Kept.Fingerprint, Peer: "192.0.2.5:42000", Listener: "10.0.0.5:2222"}
	if _, err := r.advanceLocked(t.Context(), q, "waiting", proof, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.advanceLocked(t.Context(), q, "proven", nil, nil); err != nil {
		t.Fatal(err)
	}
	// A listener-specific change after commit must still block the last write.
	s.tool(t, "usr/sbin/sshd", `if [ "$*" = "-T -C user=deploy,addr=192.0.2.5,host=192.0.2.5,laddr=10.0.0.5,lport=2222" ]; then echo "pubkeyauthentication no"; fi
cat <<END
`+ubuntuSSHD+"authenticationmethods any\nEND")
	if _, err := r.advanceRotation(t.Context(), q); err == nil || !strings.Contains(err.Error(), "public key alone") {
		t.Fatalf("ignored Match: %v", err)
	}
	if keyFile(t, s) != fixtureOld+fixtureNew {
		t.Fatal("removed key before listener check")
	}
	a, err := r.rotationAccount("deploy")
	if err != nil {
		t.Fatal(err)
	}
	s.file(t, "etc/group", "ops:x:40000:deploy\n", 0o600)
	for _, rule := range []string{"denyusers deploy@192.0.2.0/24", "allowusers another", "denygroups ops", "allowgroups other"} {
		if r.connectionAllowed(a, "192.0.2.5", rule) == nil {
			t.Errorf("ignored %q", rule)
		}
	}
	if err := r.connectionAllowed(a, "192.0.2.5", "allowusers deploy@192.0.2.*\nallowgroups ops"); err != nil {
		t.Fatal(err)
	}
}

func TestSSHRotationEligibility(t *testing.T) {
	s, r, ask := rotationStand(t)
	s.tool(t, "usr/sbin/sshd", "if [ \"$1\" = -V ]; then echo OpenSSH_8.1; exit 0; fi\ncat <<END\n"+ubuntuSSHD+"authenticationmethods any\nEND")
	if _, err := r.previewRotation(t.Context(), ask); err == nil || !strings.Contains(err.Error(), "8.2") {
		t.Fatalf("accepted old daemon: %v", err)
	}
	s.file(t, rotationPath, "", 0o600)
	if _, err := r.previewRotation(t.Context(), ask); err == nil {
		t.Fatal("granted additional access by default")
	}
	ask.Request.AddWhereMissing = true
	q := rotationPlan(t, r, ask)
	if q.Reviewed.Mode != "add" || q.Reviewed.Removed != nil || !q.Reviewed.NewAccess {
		t.Fatal("missing key is not a replacement")
	}
	advanceKeys(t, r, q, "done")
	if keyFile(t, s) != fixtureNew {
		t.Fatal("Add should be permanent")
	}
}

func TestSSHRotationUndoReplacement(t *testing.T) {
	s, r, _ := rotationStand(t)
	s.file(t, rotationPath, fixtureNew, 0o600)
	restricted := []byte("  no-pty,command=\"echo hello\" " + fixtureOld)
	plain := []byte(fixtureOld)
	restricted = bytes.TrimSuffix(restricted, []byte{'\n'})
	ask := &wire.SshKeyRotation{Operation: "undo", Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", Remove: parseSSHKeys([]byte(fixtureNew))[0].key.Fingerprint}, Add: [][]byte{plain, restricted}, Reviewed: &v1.HostSshKeys{BeforeHash: keysHash([]byte(fixtureNew))}}
	q := rotationPlan(t, r, ask)
	advanceKeys(t, r, q, "waiting")
	if got := keyFile(t, s); !strings.HasPrefix(got, fixtureNew) || strings.Count(got, "expiry-time=") != 2 || !strings.Contains(got, ",no-pty,command=") {
		t.Fatalf("unsafe provisional restoration: %s", got)
	}
	advanceKeys(t, r, q, "waiting")
	proof := &v1.SshKeyProof{Account: "deploy", Fingerprint: q.Reviewed.Kept.Fingerprint, Peer: "192.0.2.5:42000", Listener: "10.0.0.5:2222"}
	if _, err := r.advanceLocked(t.Context(), q, "waiting", proof, nil); err != nil {
		t.Fatal(err)
	}
	advanceKeys(t, r, q, "removed")
	q.Operation = "ack"
	advanceKeys(t, r, q, "removed")
	if keyFile(t, s) != string(plain)+string(restricted) {
		t.Fatal("undo did not restore exact lines, options and final newline")
	}
	if _, err := r.previewRotation(t.Context(), ask); err == nil {
		t.Fatal("accepted an undo on another hash")
	}
}

func TestSSHRotationSecondFileAndFirstMatch(t *testing.T) {
	s, r, ask := rotationStand(t)
	s.file(t, rotationPath, fixtureOld+fixtureNew, 0o600)
	keep := parseSSHKeys([]byte(fixtureNew))[0].key.Fingerprint
	ask.Request = &v1.PlanSshKeyRotationRequest{Account: "deploy", Remove: ask.Request.Replace, Keep: keep}
	q := rotationPlan(t, r, ask)
	other := strings.Replace(fixtureNew, "IEo8", "IAo8", 1)
	for _, line := range []string{fixtureOld, fixtureNew, "no-pty " + fixtureNew, other} {
		s.file(t, rotationPath+"2", line, 0o600)
		if _, err := r.previewRotation(t.Context(), ask); err == nil || !strings.Contains(err.Error(), "authorized_keys2") || !strings.Contains(err.Error(), "Move") {
			t.Fatalf("secondary key ignored: %v", err)
		}
	}
	if _, err := r.advanceRotation(t.Context(), q); err == nil || !strings.Contains(err.Error(), "authorized_keys2") {
		t.Fatalf("accepted a new secondary key at apply: %v", err)
	}
	add := &wire.SshKeyRotation{Request: &v1.PlanSshKeyRotationRequest{Account: "deploy", PublicKey: strings.Replace(fixtureNew, "IEo8", "IGo8", 1)}}
	if !strings.Contains(rotationPlan(t, r, add).Reviewed.AddOnly, "authorized_keys2") {
		t.Fatal("missing Add-only explanation")
	}
	s.file(t, rotationPath+"2", "# retired\n", 0o600)
	data := fixtureOld + "restrict " + fixtureNew + fixtureNew
	s.file(t, rotationPath, data, 0o600)
	if _, err := r.previewRotation(t.Context(), ask); err == nil || !strings.Contains(err.Error(), "first line") {
		t.Fatalf("accepted restricted first match: %v", err)
	}
	if _, err := removeReviewed([]byte(data), q, keep); err == nil {
		t.Fatal("ignored restricted first match before removal")
	}
}

func TestSSHRotationPasswordLockedAfterReview(t *testing.T) {
	s, r, ask := rotationStand(t)
	s.file(t, rotationPath, fixtureOld+fixtureNew, 0o600)
	ask.Request = &v1.PlanSshKeyRotationRequest{Account: "deploy", Remove: ask.Request.Replace, PasswordRoute: true}
	q := rotationPlan(t, r, ask)
	s.file(t, "etc/shadow", "deploy:!locked:0", 0o600)
	if _, err := r.advanceRotation(t.Context(), q); err == nil {
		t.Fatal("removed after password locked")
	}
	rec, err := r.readRotation(r.receiptPath(q.Change))
	if err != nil || rec.Progress.Expiry == nil || rec.Progress.Expiry.AsTime() != rec.Started.Add(24*time.Hour).UTC().Truncate(time.Second) {
		t.Fatalf("missing password deadline: %v %v", rec, err)
	}
	q.Operation = "abort"
	advanceKeys(t, r, q, "cancelled")
	if err := r.settingsReservation(); err != nil || keyFile(t, s) != fixtureOld+fixtureNew {
		t.Fatalf("reservation or edit left behind: %v", err)
	}
}

func TestSSHRotationHeldUntilDecision(t *testing.T) {
	for _, decision := range []string{"retry", "release"} {
		t.Run(decision, func(t *testing.T) {
			s, r, ask := rotationStand(t)
			q := rotationPlan(t, r, ask)
			waiting := advanceKeys(t, r, q, "waiting")
			expiry := waiting.Expiry.AsTime().UTC().Format("20060102150405Z")
			if !strings.Contains(keyFile(t, s), "expiry-time=\""+expiry+"\" ") || !strings.Contains(waiting.Command, "-o HostName=192.0.2.15 ") || !strings.Contains(waiting.Command, "-- 'web' ") {
				t.Fatalf("pending line or SSH destination: %s, %s", keyFile(t, s), waiting.Command)
			}
			proof := &v1.SshKeyProof{Fingerprint: q.Reviewed.Kept.Fingerprint, Peer: "192.0.2.5:42000", Listener: "10.0.0.5:2222"}
			for _, phase := range []string{"waiting", "proven", "committed"} {
				if _, err := r.advanceLocked(t.Context(), q, phase, proof, nil); err != nil {
					t.Fatal(err)
				}
			}
			s.file(t, rotationPath+"2", fixtureOld, 0o600)
			if _, err := r.advanceRotation(t.Context(), q); err == nil {
				t.Fatal("removed after duplicate appeared")
			}
			s.file(t, rotationPath+"2", "", 0o600)
			restarted := newSSHReader(Config{Tools: s.runner()})
			restarted.rotations = r.rotations
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			restarted.cleanRotations(ctx)
			advanceKeys(t, restarted, q, "permanent")
			list, err := restarted.listSSHKeys(t.Context(), &v1.ListServerSshKeysRequest{Account: "deploy"})
			if err != nil || list.HeldChange != q.Change || restarted.settingsReservation() == nil || keyFile(t, s) != fixtureOld+fixtureNew {
				t.Fatalf("lost hold: %v, %v", list, err)
			}
			if unlock, err := restarted.holdKeyFiles([]string{"deploy"}); err == nil {
				unlock()
				t.Fatal("file edit bypassed hold")
			}
			if decision == "release" {
				s.tool(t, "usr/sbin/sshd", "exit 1")
				list, err = restarted.listSSHKeys(t.Context(), &v1.ListServerSshKeysRequest{Account: "deploy"})
				if err != nil || list.HeldChange != q.Change || len(list.Keys) > 0 {
					t.Fatalf("recovery inaccessible: %v %v", list, err)
				}
			}
			q.Operation = decision
			if decision == "retry" {
				advanceKeys(t, restarted, q, "removed")
				if keyFile(t, s) != fixtureNew {
					t.Fatal("retry did not finish removal")
				}
				q.Operation = "ack"
				advanceKeys(t, restarted, q, "removed")
			} else {
				advanceKeys(t, restarted, q, "released")
				if keyFile(t, s) != fixtureOld+fixtureNew {
					t.Fatal("release edited keys")
				}
			}
			if err := restarted.settingsReservation(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSSHRotationUndoAddAcceptsAnotherKey(t *testing.T) {
	s, r, ask := rotationStand(t)
	other := strings.Replace(fixtureOld, "IOo8", "IAo8", 1)
	data := fixtureOld + other + fixtureNew
	s.file(t, rotationPath, data, 0o600)
	ask.Operation = "undo"
	ask.Request = &v1.PlanSshKeyRotationRequest{Account: "deploy", Remove: parseSSHKeys([]byte(fixtureNew))[0].key.Fingerprint}
	ask.Reviewed = &v1.HostSshKeys{BeforeHash: keysHash([]byte(data))}
	q := rotationPlan(t, r, ask)
	second := parseSSHKeys([]byte(other))[0].key.Fingerprint
	if keys := proofFingerprints(q.Reviewed); len(keys) != 2 || keys[1] != second {
		t.Fatalf("missing second key: %v", keys)
	}
	advanceKeys(t, r, q, "waiting")
	proof := &v1.SshKeyProof{Fingerprint: second, Peer: "192.0.2.5:42000", Listener: "10.0.0.5:2222"}
	if _, err := r.advanceLocked(t.Context(), q, "waiting", proof, nil); err != nil {
		t.Fatal(err)
	}
	advanceKeys(t, r, q, "removed")
	q.Operation = "ack"
	advanceKeys(t, r, q, "removed")
	if keyFile(t, s) != fixtureOld+other {
		t.Fatal("undo removed another key")
	}
}

func TestSSHRotationListenerAtReview(t *testing.T) {
	s, r, ask := rotationStand(t)
	ask.Request.Replace = ""
	s.tool(t, "usr/sbin/sshd", "cat <<END\n"+strings.ReplaceAll(ubuntuSSHD, "0.0.0.0:2222", "192.0.2.7:2222")+"authenticationmethods any\nEND")
	if _, err := r.previewRotation(t.Context(), ask); err == nil || !strings.Contains(err.Error(), "ListenAddress") {
		t.Fatalf("non-loopback listener: %v", err)
	}
	r.precheck = nil
	s.tool(t, "usr/sbin/sshd", "cat <<END\n"+strings.ReplaceAll(ubuntuSSHD, "2222", "0")+"authenticationmethods any\nEND")
	if _, err := r.previewRotation(t.Context(), ask); err == nil || !strings.Contains(err.Error(), "IPv4 loopback") || strings.Contains(err.Error(), "dial tcp") {
		t.Fatalf("listener refusal: %v", err)
	}
	if keyFile(t, s) != fixtureOld {
		t.Fatal("review wrote to the file")
	}
}

func TestSSHRotationAbortPending(t *testing.T) {
	for _, edit := range []bool{false, true} {
		s, r, ask := rotationStand(t)
		q := rotationPlan(t, r, ask)
		advanceKeys(t, r, q, "waiting")
		expected := fixtureOld
		if edit {
			expected = keyFile(t, s) + "# edited outside Dockwell\n"
			s.file(t, rotationPath, expected, 0o600)
		}
		q.Operation = "abort"
		p := advanceKeys(t, r, q, "cancelled")
		if (p.Problem != "") != edit || keyFile(t, s) != expected || r.settingsReservation() != nil {
			t.Fatalf("unsafe failed-step cleanup: %v", p)
		}
	}
}

func TestSSHExpiryTime(t *testing.T) {
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	for _, month := range []time.Month{time.January, time.July} {
		expiry := time.Date(2026, month, 12, 13, 14, 15, 0, time.UTC)
		for _, version := range []string{"OpenSSH_8.2p1", "OpenSSH_8.6", "OpenSSH_8.7", "OpenSSH_10.0"} {
			want := expiry.Format("20060102150405Z")
			if version == "OpenSSH_8.2p1" || version == "OpenSSH_8.6" {
				want = expiry.Format("20060102") + "051415"
			}
			if got := sshExpiryTime(version, expiry.In(zone)); got != want {
				t.Errorf("%s in %s: got %s, want %s", version, month, got, want)
			}
		}
	}
}

func TestSSHRotationExpiredRetryAndRelease(t *testing.T) {
	s, r, ask := rotationStand(t)
	q := rotationPlan(t, r, ask)
	advanceKeys(t, r, q, "waiting")
	proof := &v1.SshKeyProof{Fingerprint: q.Reviewed.Kept.Fingerprint, Peer: "192.0.2.5:42000", Listener: "10.0.0.5:2222"}
	for _, phase := range []string{"waiting", "proven"} {
		if _, err := r.advanceLocked(t.Context(), q, phase, proof, nil); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := r.readRotation(r.receiptPath(q.Change))
	if err != nil {
		t.Fatal(err)
	}
	rec.Held = true
	rec.Progress.Expiry = timestamppb.New(time.Now().Add(-time.Minute))
	if err := r.saveRotation(rec); err != nil {
		t.Fatal(err)
	}
	pending := keyFile(t, s)
	q.Operation = "retry"
	if _, err := r.advanceRotation(t.Context(), q); err == nil || !strings.Contains(err.Error(), "fresh login") || r.settingsReservation() == nil || keyFile(t, s) != pending {
		t.Fatalf("stale proof advanced replacement: %v", err)
	}
	q.Operation = "release"
	p := advanceKeys(t, r, q, "released")
	list, err := r.listSSHKeys(t.Context(), &v1.ListServerSshKeysRequest{Account: "deploy"})
	if err != nil || p.RecoveryPhase != "committed" || list.HeldChange != "" || !strings.Contains(list.ExpiredKey, "original expiry") || keyFile(t, s) != pending {
		t.Fatalf("release hid or edited the temporary key: %v, %v, %v", p, list, err)
	}
}

func TestSSHRotationReleaseAfterInterruptedWrite(t *testing.T) {
	for _, intent := range []string{"permanent", "removed"} {
		t.Run(intent, func(t *testing.T) {
			s, r, ask := rotationStand(t)
			q := rotationPlan(t, r, ask)
			advanceKeys(t, r, q, "waiting")
			rec, err := r.readRotation(r.receiptPath(q.Change))
			if err != nil {
				t.Fatal(err)
			}
			// The rename completed but the process crashed before it could
			// advance the receipt. A decision must describe the actual file.
			rec.Progress.Phase = "committed"
			after := fixtureOld + fixtureNew
			if intent == "removed" {
				rec.Progress.Phase, rec.Progress.Hash = "permanent", keysHash([]byte(after))
				after = fixtureNew
			}
			rec.Progress.Expiry = timestamppb.New(time.Now().Add(-time.Hour))
			rec.Held, rec.Intent, rec.After = true, intent, keysHash([]byte(after))
			s.file(t, rotationPath, after, 0o600)
			if err := r.saveRotation(rec); err != nil {
				t.Fatal(err)
			}
			q.Operation = "release"
			if intent == "removed" {
				advanceKeys(t, r, q, "removed")
				if r.settingsReservation() == nil {
					t.Fatal("late removal released before acknowledgement")
				}
				q.Operation = "ack"
				advanceKeys(t, r, q, "removed")
			} else {
				q.Operation = "retry"
				if _, err := r.advanceRotation(t.Context(), q); err == nil || !strings.Contains(err.Error(), "fresh login") {
					t.Fatalf("reused expired proof after promotion: %v", err)
				}
				q.Operation = "release"
				if p := advanceKeys(t, r, q, "released"); p.RecoveryPhase != "permanent" {
					t.Fatalf("lost permanent key: %v", p)
				}
			}
			if r.settingsReservation() != nil || keyFile(t, s) != after {
				t.Fatal("release changed keys or kept the hold")
			}
		})
	}
}
