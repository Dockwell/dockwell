// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/updates"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource/container"
)

func TestDockerUpgradeOnRealDocker(t *testing.T) {
	realUpgrade(t, "DOCKWELL_TEST_DOCKER_REPO", []string{"restore", "restart", "failed"})
}

func TestDNFDockerUpgradeOnRealDocker(t *testing.T) {
	realUpgrade(t, "DOCKWELL_TEST_DOCKER_DNF_REPO", []string{"dnf"})
}

func TestDNF5DockerUpgradeOnRealDocker(t *testing.T) {
	realUpgrade(t, "DOCKWELL_TEST_DOCKER_FEDORA_REPO", []string{"fedora41", "fedora43"})
}

func rpmFixture(mode string) bool { return mode == "dnf" || strings.HasPrefix(mode, "fedora") }

// Only the nested, network-isolated host has a repository and a socket
// the test may modify.
func realUpgrade(t *testing.T, fixture string, modes []string) {
	const inside = "DOCKWELL_IN_UPGRADE_FIXTURE"
	if mode := os.Getenv(inside); mode != "" {
		exerciseUpgrade(t, mode)
		return
	}
	repo := os.Getenv(fixture)
	if repo == "" {
		t.Skip("set " + fixture + " to the local Docker repository")
	}
	dockertest.Real(t)
	dir := t.TempDir()
	name := "dockwell-upgrade-" + strings.ToLower(dockertest.Scope(t))
	outer := func(t *testing.T, args ...string) string {
		t.Helper()
		if socket := os.Getenv(dockertest.EnvReal); socket != "1" {
			args = append([]string{"--host", "unix://" + socket}, args...)
		}
		out, err := exec.CommandContext(t.Context(), "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", filepath.Join(dir, "upgrade.test"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("compile fixture: %v\n%s", err, out)
	}
	image := filepath.Join(dir, "busybox.tar")
	outer(t, "save", "-o", image, "busybox:1.37")
	var built string
	defer func() {
		if built != "" {
			outer(t, "image", "rm", name)
		}
	}()
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			fixtureDir := repo
			if release, fedora := strings.CutPrefix(mode, "fedora"); fedora {
				fixtureDir = filepath.Join(repo, release)
			}
			base := dockerUpgradeBase(mode)
			if built != base {
				if built != "" {
					outer(t, "image", "rm", name)
					built = ""
				}
				file := base + `COPY upgrade.test /upgrade.test
CMD ["/bin/sh","-ec","test -w /sys/fs/cgroup/cgroup.controllers || mount -o remount,rw /sys/fs/cgroup; exec /usr/lib/systemd/systemd --unit=multi-user.target"]
`
				if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(file), 0o600); err != nil {
					t.Fatal(err)
				}
				outer(t, "build", "-t", name, dir)
				built = base
			}
			id := outer(t, "run", "-d", "--privileged", "--cgroupns=private", "--network=none", "--tmpfs", "/run", "--tmpfs", "/run/lock", "-v", fixtureDir+":/repo:ro", "-v", image+":/busybox.tar:ro", name)
			defer outer(t, "rm", "-fv", id)
			outer(t, "exec", id, "sh", "-ec", dockerUpgradeFixtureScript(mode))
			if release, ok := strings.CutPrefix(mode, "fedora"); ok {
				t.Log(outer(t, "exec", id, "sh", "-ec", `
export LC_ALL=C COLUMNS=4096
capture() {
  name=$1
  shift
  code=0
  dnf "$@" >/tmp/stdout 2>/tmp/stderr || code=$?
  echo "record $name $code $(base64 -w0 /tmp/stdout) :$(base64 -w0 /tmp/stderr)"
  cat /tmp/stdout /tmp/stderr
}
v=1.fc`+release+`.x86_64
fmt='%{name}|%{arch}|%{evr}|%{repoid}|%{from_repo}\n'
capture list -q repoquery --installed --available --queryformat "$fmt" docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin docker-ce-rootless-extras
capture updates -q --cacheonly repoquery --upgrades --latest-limit=1 --queryformat "$fmt"
capture advisories -q --cacheonly advisory list --security --json
capture rpmversion --version
rpm -q --qf '%{NAME}.%{ARCH}\t%|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\t%{SUMMARY}\n' -- docker-ce.x86_64 docker-ce-cli.x86_64 | base64 -w0; echo
simulate() { capture "$1" --assumeno --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade "docker-ce-3:$2-$v" "docker-ce-cli-1:$2-$v"; }
simulate transaction 28.5.2
simulate nothing 28.5.1
simulate missing 28.5.3
dnf -q versionlock add docker-ce
simulate held 28.5.2
dnf -q versionlock clear
`))
				defer func() {
					t.Log(outer(t, "exec", id, "sh", "-ec", `export LC_ALL=C; dnf history info last >/tmp/info; echo "record history 0 $(base64 -w0 /tmp/info) :"; cat /tmp/info`))
				}()
			}
			out := outer(t, "exec", "-e", inside+"="+mode, id, "/upgrade.test", "-test.run", "^"+strings.Split(t.Name(), "/")[0]+"$", "-test.v", "-test.timeout=8m")
			if !strings.Contains(out, "--- PASS: "+strings.Split(t.Name(), "/")[0]+" ") {
				t.Fatal(out)
			}
		})
	}
}

func dockerUpgradeBase(mode string) string {
	base := `FROM debian:12
ENV container=docker
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends systemd systemd-sysv dbus iptables python3 libseccomp2 procps && rm -f /usr/sbin/policy-rc.d /etc/apt/sources.list.d/debian.sources && rm -rf /var/lib/apt/lists/*
`
	if mode == "dnf" {
		base = `FROM almalinux:9
ENV container=docker
RUN dnf install -y --setopt=install_weak_deps=False systemd dbus-broker iptables-nft container-selinux libseccomp shadow-utils tar xz procps-ng && dnf clean all && rm -f /etc/yum.repos.d/*.repo
`
	}
	if release, fedora := strings.CutPrefix(mode, "fedora"); fedora {
		// Both releases are archived. Use the signed release repository
		// for systemd and Docker's dependencies before isolating the host.
		base = fmt.Sprintf(`FROM fedora:%s
ENV container=docker
RUN dnf -y --repo=fedora --setopt=fedora.metalink= --setopt=fedora.baseurl=https://archives.fedoraproject.org/pub/archive/fedora/linux/releases/%s/Everything/x86_64/os/ --setopt=install_weak_deps=False install systemd dbus-broker iptables-nft nftables container-selinux libcgroup libseccomp shadow-utils tar xz procps-ng && dnf clean all && rm -f /etc/yum.repos.d/*.repo
`, release, release)
	}
	return base
}

func dockerUpgradeFixtureScript(mode string) string {
	source := `systemd-run --unit=fixture --service-type=exec python3 -m http.server 8123 --bind 127.0.0.1 --directory /repo
index=http://127.0.0.1:8123/dists/bookworm/stable/binary-amd64/Packages
wait_for "apt fixture at $index" python3 -c 'import sys, urllib.request; urllib.request.urlopen(sys.argv[1], timeout=1).read()' "$index"
echo "deb [trusted=yes] http://127.0.0.1:8123 bookworm stable" >/etc/apt/sources.list
apt-get -o Acquire::Retries=5 -o APT::Update::Error-Mode=any update`
	install := `v=5:27.5.0-1~debian.12~bookworm
DEBIAN_FRONTEND=noninteractive apt-get install --no-install-recommends -y docker-ce="$v" docker-ce-cli="$v" containerd.io`
	if rpmFixture(mode) {
		source = `cat >/etc/yum.repos.d/fixture.repo <<'REPO'
[docker-ce-stable]
name=Docker CE fixture
baseurl=file:///repo
enabled=1
gpgcheck=0
REPO`
		install = `dnf -y --setopt=install_weak_deps=False install docker-ce-3:27.5.0-1.el9.x86_64 docker-ce-cli-1:27.5.0-1.el9.x86_64 containerd.io`
		if release, fedora := strings.CutPrefix(mode, "fedora"); fedora {
			install = fmt.Sprintf(`dnf -y --setopt=install_weak_deps=False install docker-ce-3:28.5.1-1.fc%[1]s.x86_64 docker-ce-cli-1:28.5.1-1.fc%[1]s.x86_64 containerd.io`, release)
		}
	}
	return fmt.Sprintf(`
test -w /sys/fs/cgroup/cgroup.controllers
wait_for() {
    description=$1
    shift
    for i in $(seq 60); do
        if "$@" 2>/dev/null; then return 0; fi
        sleep 1
    done
    echo "Timed out waiting for $description" >&2
    exit 1
}
systemd_ready() {
    test -S /run/systemd/private || return 1
    case "$(systemctl is-system-running || true)" in
        running|degraded) systemctl is-active --quiet systemd-journald ;;
        *) return 1 ;;
    esac
}
wait_for "systemd and journald" systemd_ready
%s
mkdir -p /etc/docker
cat >/etc/docker/daemon.json <<'JSON'
{"storage-driver":"vfs","live-restore":%t}
JSON
%s
systemctl start docker
docker load -i /busybox.tar
`, source, mode == "restore", install)
}

func TestDockerUpgradeFixtureScript(t *testing.T) {
	for _, mode := range []string{"restore", "restart", "failed", "dnf", "fedora41", "fedora43"} {
		t.Run(mode, func(t *testing.T) {
			script := dockerUpgradeFixtureScript(mode)
			cmd := exec.CommandContext(t.Context(), "sh", "-n")
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("fixture syntax: %v\n%s", err, out)
			}
			_, body, ok := strings.Cut(script, "<<'JSON'\n")
			config, _, closed := strings.Cut(body, "\nJSON\n")
			if !ok || !closed {
				t.Fatal("missing daemon.json heredoc")
			}
			var daemon struct {
				Driver  string `json:"storage-driver"`
				Restore *bool  `json:"live-restore"`
			}
			if err := json.Unmarshal([]byte(config), &daemon); err != nil {
				t.Fatal(err)
			}
			if daemon.Driver != "vfs" || daemon.Restore == nil || *daemon.Restore != (mode == "restore") {
				t.Fatalf("unexpected daemon.json: %s", config)
			}
		})
	}
}

func exerciseUpgrade(t *testing.T, mode string) {
	ctx := t.Context()
	run := func(script string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "/bin/sh", "-ec", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// A nested test must never touch the runner's daemon or package manager.
	if run("cat /proc/1/comm") != "systemd" || rpmFixture(mode) && run("grep ^baseurl= /etc/yum.repos.d/fixture.repo") != "baseurl=file:///repo" || !rpmFixture(mode) && run("cat /etc/apt/sources.list") != "deb [trusted=yes] http://127.0.0.1:8123 bookworm stable" {
		t.Fatal("not the isolated upgrade host")
	}
	d := docker.New("/var/run/docker.sock")
	cfg := &Config{
		Dir: t.TempDir(), Docker: d, Updates: updates.New(updates.Options{}), Logger: slog.Default(), unfinished: newUnfinished(),
		Desired: upgradeRefs{names: []string{"active", "paused", "stopped", "primary"}},
		RunControl: &container.Docker{Client: d, FailoverRestartPolicy: func(_, name string) (spec.RestartPolicy, uint32, bool) {
			return spec.RestartPolicy_RESTART_POLICY_NO, 0, name == "primary"
		}},
	}
	if err := cfg.resumeEngine(ctx); err != nil {
		t.Fatal(err)
	}
	run(`for app in active paused stopped primary external; do
  docker run -d --restart=no --name "$app" --label com.docker.compose.project=env_demo --label com.docker.compose.service="$app" busybox:1.37 sleep 3600
 done
 docker pause paused
 docker stop -t 1 stopped`)
	primary := run("docker inspect -f '{{.Id}}' primary")
	var guard atomic.Int32
	d.GuardStart = func(_ context.Context, id string) (func(), error) {
		if id == primary {
			guard.Add(1)
		}
		return func() {}, nil
	}
	from, to := "27.5.0", "27.5.1"
	if strings.HasPrefix(mode, "fedora") {
		from, to = "28.5.1", "28.5.2"
		read, err := cfg.Updates.Read(ctx, true, true)
		if err != nil || len(read.GetPackages()) != 2 || !read.GetMarksSecurity() {
			t.Fatalf("reading pending Docker updates: %v, %v", read, err)
		}
	}
	plan, err := cfg.planEngine(ctx, &agentv1.UpgradeDocker{Change: "chg_test"})
	if err != nil {
		t.Fatal(err)
	}
	live := mode == "restore"
	if plan.From != from || plan.To != to || plan.Transaction.KeepsRunning != live || len(plan.Containers) != 5 {
		t.Fatal(plan)
	}
	if mode == "failed" {
		run("mkdir -p /etc/systemd/system/docker.service.d; printf '[Service]\\nExecStartPre=/bin/false\\n' >/etc/systemd/system/docker.service.d/blocked.conf; systemctl daemon-reload")
	}
	if err := cfg.startEngine(ctx, plan); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(6 * time.Minute); ; time.Sleep(250 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("engine receipt did not finish")
		}
		receipt, err := cfg.engineWorker.read(plan.ChangeId)
		if err != nil {
			t.Fatal(err)
		}
		p := receipt.Progress
		if p.Phase == "failed" {
			if mode != "failed" || !p.Held || !strings.Contains(p.Recovery, "docker-ce=5:27.5.0-1~debian.12~bookworm") {
				t.Fatal(p)
			}
			if _, err := cfg.verifyEngine(ctx, manualEngineRelease(plan.ChangeId)); err == nil {
				t.Fatal("released failed engine")
			}
			return
		}
		if !live && mode != "failed" && p.EngineReady != 0 && guard.Load() == 0 {
			// Only the supervisor may ask GuardStart. Wait until another managed
			// container is restored before exercising the supervisor's start path.
			if run("docker inspect -f '{{.State.Running}}' active") == "true" {
				if run("docker inspect -f '{{.State.Running}}' primary") != "false" {
					t.Fatal("upgrade started primary")
				}
				if err := d.StartContainer(ctx, primary); err != nil {
					t.Fatal(err)
				}
			}
		}
		if p.Phase != "ready" {
			continue
		}
		if mode == "failed" {
			t.Fatal("broken engine passed")
		}
		if rpmFixture(mode) {
			if err := cfg.Updates.CheckDockerPins(ctx, plan.Transaction.Packages); err != nil {
				t.Fatal(err)
			}
			if cmd := cfg.Updates.DockerRecovery(ctx, engineKey(plan.ChangeId)); !strings.HasPrefix(cmd, "dnf history undo ") {
				t.Fatal(cmd)
			}
		}
		if !live && (guard.Load() != 1 || !strings.Contains(strings.Join(p.Notes, " "), "external")) {
			t.Fatal(p)
		}
		for _, was := range plan.Containers {
			now, err := d.InspectContainer(ctx, was.Id)
			if err != nil {
				t.Fatal(err)
			}
			if was.Name == "active" && (now.State.StartedAt.UTC().Format(time.RFC3339Nano) == was.StartedAt) != live {
				t.Fatalf("unexpected StartedAt for %s", was.Name)
			}
			if was.Name == "paused" && !now.State.Paused || was.Name == "stopped" && now.State.Running || was.Name == "external" && now.State.Running != live {
				t.Fatalf("%s: %+v", was.Name, now.State)
			}
		}
		if !live {
			run("docker rm -f active; docker create --name active --label com.docker.compose.project=env_demo --label com.docker.compose.service=active busybox:1.37 sleep 3600")
			if _, err := cfg.restoreEngine(ctx, plan, true); err == nil || !strings.Contains(err.Error(), "replacement") || run("docker inspect -f '{{.State.Running}}' active") != "false" {
				t.Fatal("replacement accepted", err)
			}
		}
		return
	}
}
