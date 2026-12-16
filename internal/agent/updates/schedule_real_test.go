// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

const nativeScheduleFixture = "DOCKWELL_TEST_NATIVE_UPDATE_SCHEDULE"

func TestAptAutomaticUpdateScheduleOnRealDocker(t *testing.T) {
	realScheduleContainer(t, aptScheduleTimer, "ubuntu:24.04",
		// Ubuntu's mirrors can list a security update before they serve it, so a
		// 404 tries again with fresh lists.
		"for try in 1 2 3; do apt-get -o Acquire::Retries=3 update && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=3 install -y --no-install-recommends systemd systemd-sysv dbus unattended-upgrades tzdata && exit 0; sleep 20; done; exit 1")
}

func TestDNFAutomaticUpdateScheduleOnRealDocker(t *testing.T) {
	realScheduleContainer(t, dnfInstallTimer, "almalinux:10",
		"dnf install -y --setopt=install_weak_deps=False systemd dbus-broker dnf-automatic tzdata")
}

func realScheduleContainer(t *testing.T, timer, image, install string) {
	t.Helper()
	if os.Getenv(nativeScheduleFixture) == timer {
		testNativeSchedule(t, timer)
		return
	}
	dockertest.Real(t)
	args := []string{}
	if socket := os.Getenv(dockertest.EnvReal); socket != "1" {
		args = []string{"--host", "unix://" + socket}
	}
	dir := t.TempDir()
	name := "dockwell-update-test-" + strings.ToLower(strings.TrimPrefix(dockertest.Scope(t), "env_"))
	docker := func(ctx context.Context, command ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", append(append([]string{}, args...), command...)...).CombinedOutput()
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = docker(ctx, "rm", "-f", "-v", name)
		_, _ = docker(ctx, "image", "rm", name)
	})
	exe := filepath.Join(dir, "schedule.test")
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", exe, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the container's test binary: %v\n%s", err, out)
	}
	// The timer and manager are real. The updater service only exits so starting
	// a timer in the fixture cannot install packages or ask the machine to reboot.
	service := strings.TrimSuffix(timer, ".timer") + ".service"
	configure := "ln -sf /usr/share/zoneinfo/Etc/UTC /etc/localtime && " +
		"mkdir -p /etc/systemd/system/" + service + ".d && " +
		"printf '[Service]\\nExecStart=\\nExecStart=/usr/bin/true\\n' > /etc/systemd/system/" + service + ".d/test.conf"
	if timer == aptScheduleTimer {
		configure += " && printf 'APT::Periodic::Unattended-Upgrade \"1\";\\n' > /etc/apt/apt.conf.d/20auto-upgrades"
	}
	dockerfile := fmt.Sprintf("FROM %s\nRUN %s\nRUN %s\nCOPY schedule.test /schedule.test\nENV container=docker\n", image, install, configure)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := docker(t.Context(), "build", "-t", name, dir); err != nil {
		t.Fatalf("build the updater fixture: %v\n%s", err, out)
	}
	// Give the fixture its own writable cgroup namespace. No system or agent
	// configuration is mounted from the test runner.
	if out, err := docker(t.Context(), "run", "-d", "--name", name, "--privileged", "--cgroupns=private", "--network=none",
		"--tmpfs", "/run", "--tmpfs", "/run/lock", name, "/usr/lib/systemd/systemd", "--unit=multi-user.target"); err != nil {
		t.Fatalf("start the updater fixture: %v\n%s", err, out)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for {
		if _, err := docker(ctx, "exec", name, "systemctl", "enable", "--now", timer); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			out, _ := docker(t.Context(), "logs", name)
			t.Fatalf("systemd did not start the timer: %v\n%s", ctx.Err(), out)
		case <-time.After(time.Second):
		}
	}
	if out, err := docker(t.Context(), "exec", "-e", nativeScheduleFixture+"="+timer, name, "/schedule.test", "-test.run", "^"+t.Name()+"$", "-test.v"); err != nil {
		t.Fatalf("exercise the native updater: %v\n%s", err, out)
	}
}

func testNativeSchedule(t *testing.T, timer string) {
	t.Helper()
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal("the native updater test must run inside the Docker fixture")
	}
	r := New(Options{Root: "/", StateDir: t.TempDir()})
	ref := resource.Ref{Kind: ScheduleKind, Scope: "srv_test", Name: "default"}
	local := resource.Local{Drivers: resource.NewRegistry(&ScheduleDriver{Reader: r})}
	before, err := r.inspectSchedule(t.Context(), timer)
	if err != nil || dailySlot(before.Calendar) == "" {
		t.Fatalf("the native timer did not report its daily slot: %v, %v", before, err)
	}
	next := &spec.AutomaticUpdateSchedule{UpdateTime: "03:45", RebootTime: "05:30"}
	if err := local.Apply(t.Context(), planSchedule(t, local, ref, next), next); err != nil {
		t.Fatal(err)
	}
	now, err := r.inspectSchedule(t.Context(), timer)
	if err != nil || dailySlot(now.Calendar) != "03:45" || now.Reboot.Value != "05:30" || now.Delay != before.Delay || now.Active != "active" {
		t.Fatalf("effective settings after apply: %v, %v", now, err)
	}
	if timer == dnfInstallTimer {
		cmd := exec.CommandContext(t.Context(), "python3", "-c", "from dnf.automatic.main import AutomaticConfig; c = AutomaticConfig('/etc/dnf/automatic.conf'); assert c.commands.reboot == 'when-needed'; assert '05:30' in c.commands.reboot_command")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dnf-automatic did not load its reboot settings: %v\n%s", err, out)
		}
	}
	if err := local.Apply(t.Context(), planSchedule(t, local, ref, nil), nil); err != nil {
		t.Fatal(err)
	}
	after, err := r.inspectSchedule(t.Context(), timer)
	if err != nil || !equalScheduleFiles(before.Files, after.Files) || before.Calendar != after.Calendar || after.Active != "active" {
		t.Fatalf("undo did not restore the native settings: %v, %v", after, err)
	}
	if timer == aptScheduleTimer {
		// A later fragment can override the reviewed apt settings between review
		// and activation. The native readback must detect it and roll back.
		path := "/etc/apt/apt.conf.d/zz-dockwell-test-shadow"
		// Match the current effective setting so the reviewed evidence still
		// agrees before activation. The fragment then masks the new setting.
		if err := os.WriteFile(path, []byte("Unattended-Upgrade::Automatic-Reboot \"false\";\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove(path) }()
		step := planSchedule(t, local, ref, next)
		if err := local.Apply(t.Context(), step, next); err == nil || !strings.Contains(err.Error(), "another apt setting") {
			t.Fatalf("native interrupted application = %v", err)
		}
		assertTimer(t, r, timer, "active")
	}
}
