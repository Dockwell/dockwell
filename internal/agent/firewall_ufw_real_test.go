// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestUFWTakeoverOnRealDocker(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_UFW_INNER") == "1" {
		if _, err := os.Stat("/.dockerenv"); err != nil {
			t.Fatal("the inner ufw test needs its own Docker container")
		}
		testUFWTakeoverInContainer(t)
		return
	}
	dockertest.Real(t)
	dir := t.TempDir()
	name := "dockwell-ufw-" + strings.ToLower(strings.TrimPrefix(dockertest.Scope(t), "env_"))
	var args []string
	if socket := os.Getenv(dockertest.EnvReal); socket != "1" {
		args = []string{"--host", "unix://" + socket}
	}
	docker := func(ctx context.Context, cmd ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", append(append([]string{}, args...), cmd...)...).CombinedOutput()
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = docker(ctx, "rm", "-fv", name)
		_, _ = docker(ctx, "image", "rm", name)
	})
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", filepath.Join(dir, "ufw.test"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build container test: %v\n%s", err, out)
	}
	dockerfile := `FROM debian:13-slim
RUN apt-get update && apt-get install -y --no-install-recommends ufw iptables nftables iproute2 netcat-openbsd && rm -rf /var/lib/apt/lists/*
COPY ufw.test /ufw.test
`
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := docker(t.Context(), "build", "-t", name, dir); err != nil {
		t.Fatalf("build ufw fixture: %v\n%s", err, out)
	}
	if out, err := docker(t.Context(), "run", "--rm", "--name", name, "--privileged", "--network", "none",
		"-e", "DOCKWELL_TEST_UFW_INNER=1", name, "/ufw.test", "-test.v", "-test.timeout=4m", "-test.run=^TestUFWTakeoverOnRealDocker$"); err != nil {
		t.Fatalf("ufw fixture: %v\n%s", err, out)
	} else {
		t.Logf("%s", out)
	}
}

type ufwCheckedTable struct {
	*nftables.Firewall
	check func()
}

func (f ufwCheckedTable) Load(ctx context.Context, table nftables.Table) (nftables.Loaded, error) {
	loaded, err := f.Firewall.Load(ctx, table)
	if err == nil {
		f.check()
	}
	return loaded, err
}

type ufwCheckedSwitch struct {
	*ufwHost
	fail  bool
	check func()
}

func (h *ufwCheckedSwitch) SetUFW(ctx context.Context, base *nftables.UFW, enable bool) error {
	if err := h.ufwHost.SetUFW(ctx, base, enable); err != nil {
		return err
	}
	h.check()
	if h.fail && !enable {
		return errors.New("injected failure after ufw stopped")
	}
	return nil
}

func testUFWTakeoverInContainer(t *testing.T) {
	run := func(command string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), command, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", command, args, err, out)
		}
		return string(out)
	}
	run("ip", "netns", "add", "ufw-peer")
	t.Cleanup(func() { _ = exec.Command("ip", "netns", "delete", "ufw-peer").Run() })
	run("ip", "link", "add", "ufw-host", "type", "veth", "peer", "name", "ufw-remote", "netns", "ufw-peer")
	run("ip", "addr", "add", "192.0.2.1/24", "dev", "ufw-host")
	run("ip", "-n", "ufw-peer", "addr", "add", "192.0.2.2/24", "dev", "ufw-remote")
	run("ip", "-6", "addr", "add", "2001:db8::1/64", "dev", "ufw-host", "nodad")
	run("ip", "-n", "ufw-peer", "-6", "addr", "add", "2001:db8::2/64", "dev", "ufw-remote", "nodad")
	run("ip", "link", "set", "ufw-host", "up")
	run("ip", "-n", "ufw-peer", "link", "set", "ufw-remote", "up")
	for _, address := range []string{"0.0.0.0:2222", "[::]:2222", "0.0.0.0:2443", "[::]:2443", "0.0.0.0:2999"} {
		network := "tcp4"
		if strings.HasPrefix(address, "[") {
			network = "tcp6"
		}
		listener, err := net.Listen(network, address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		go func() {
			for {
				c, err := listener.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					_, _ = io.Copy(c, c)
				}()
			}
		}()
	}
	profile := []byte("[Dockwell test SSH]\ntitle=SSH test listener\ndescription=SSH test listener\nports=2222/tcp\n")
	if err := os.WriteFile("/etc/ufw/applications.d/dockwell-test-ssh", profile, 0o600); err != nil {
		t.Fatal(err)
	}
	run("ufw", "allow", "Dockwell test SSH")
	run("ufw", "allow", "from", "192.0.2.2", "to", "192.0.2.1", "port", "2443", "proto", "tcp")
	run("ufw", "--force", "enable")
	run("ip", "netns", "exec", "ufw-peer", "nc", "-w", "2", "-z", "192.0.2.1", "2222")

	client := exec.CommandContext(t.Context(), "ip", "netns", "exec", "ufw-peer", "nc", "192.0.2.1", "2222")
	in, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := client.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = client.Process.Kill()
		_ = client.Wait()
	})
	replies := bufio.NewReader(out)
	check := func() {
		t.Helper()
		if _, err := fmt.Fprintln(in, "ssh stays up"); err != nil {
			t.Fatal(err)
		}
		if line, err := replies.ReadString('\n'); err != nil || line != "ssh stays up\n" {
			t.Fatalf("existing SSH connection: %q, %v", line, err)
		}
		for _, endpoint := range [][2]string{{"192.0.2.1", "2222"}, {"2001:db8::1", "2222"}, {"192.0.2.1", "2443"}} {
			run("ip", "netns", "exec", "ufw-peer", "nc", "-w", "1", "-z", endpoint[0], endpoint[1])
		}
	}
	blocked := func() {
		t.Helper()
		for _, endpoint := range [][2]string{{"192.0.2.1", "2999"}, {"2001:db8::1", "2443"}} {
			cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", "ufw-peer", "nc", "-w", "1", "-z", endpoint[0], endpoint[1])
			if err := cmd.Run(); err == nil {
				t.Fatalf("unexpected access to %s port %s", endpoint[0], endpoint[1])
			}
		}
	}
	check()
	blocked()
	tools := &hosttool.Runner{}
	dir := t.TempDir()
	pins := func(context.Context) (access.Pins, error) { return access.Pins{SSHPorts: []uint16{2222}}, nil }
	backend := &ufwCheckedSwitch{ufwHost: &ufwHost{reader: newFirewallReader(Config{Tools: tools}), pins: pins, files: os.DirFS("/")}, check: check}
	m := &access.Manager{
		Dir: dir, Table: ufwCheckedTable{Firewall: &nftables.Firewall{Run: tools}, check: check},
		DeadMan: access.NewDeadMan(tools, dir), Pins: pins, UFW: backend,
	}
	if err := m.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	preview := m.UFWPreview(t.Context())
	if preview.GetEvidence() == "" || len(preview.GetRules()) != 2 {
		t.Fatalf("eligible ufw should have two managed rules: %v", preview)
	}
	change := func(id, undo string, rules []*dockwellv1.DockwellFirewallRule, fail bool) {
		t.Helper()
		ctx := resource.WithDeploy(t.Context(), resource.Deploy{Change: id, Undoes: undo})
		last := resource.WithDeploy(t.Context(), resource.Deploy{Change: id, Undoes: undo, LastAccess: true})
		backend.fail = fail
		wait := make(chan error, 1)
		if undo == "" {
			for _, rule := range rules {
				if err := m.Put(ctx, rule.GetName(), rule.GetRule()); err != nil {
					t.Fatal(err)
				}
			}
			go func() {
				wait <- m.PutPolicy(last, &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: preview.GetEvidence()})
			}()
		} else {
			if err := m.DeletePolicy(ctx); err != nil {
				t.Fatal(err)
			}
			for _, rule := range rules[:len(rules)-1] {
				if err := m.Delete(ctx, rule.GetName()); err != nil {
					t.Fatal(err)
				}
			}
			go func() { wait <- m.Delete(last, rules[len(rules)-1].GetName()) }()
		}
		deadline := time.After(25 * time.Second)
		for {
			select {
			case err := <-wait:
				t.Fatalf("change ended before Keep: %v", err)
			case <-deadline:
				t.Fatal("change did not reach Keep")
			case <-time.After(50 * time.Millisecond):
				verdict, detail := m.ConfirmDetails(t.Context(), id)
				if verdict == resource.AccessNotWaiting {
					continue
				}
				if fail && (verdict != resource.AccessRolledBack || !strings.Contains(detail, "injected failure")) ||
					!fail && verdict != resource.AccessKept {
					t.Fatalf("Keep verdict %v: %s", verdict, detail)
				}
				if err := <-wait; (err != nil) != fail {
					t.Fatalf("change result: %v", err)
				}
				return
			}
		}
	}
	change("failed", "", preview.GetRules(), true)
	active, _, err := backend.Inspect(t.Context())
	if err != nil || active.Evidence != preview.GetEvidence() || m.Applied().Live != nil {
		t.Fatalf("rollback did not restore the original ufw policy: %v, %v", active, err)
	}
	check()
	blocked()
	change("takeover", "", preview.GetRules(), false)
	if status := run("ufw", "status"); strings.TrimSpace(status) != "Status: inactive" {
		t.Fatalf("ufw still running: %s", status)
	}
	check()
	blocked()
	change("undo", "takeover", preview.GetRules(), false)
	if active, _, err := backend.Inspect(t.Context()); err != nil || active.Evidence != preview.GetEvidence() || len(m.Applied().Rules) != 0 {
		t.Fatalf("undo did not restore the original ufw policy: %v, %v", active, err)
	}
	check()
	blocked()
}
