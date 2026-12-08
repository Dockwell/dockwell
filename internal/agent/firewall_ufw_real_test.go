// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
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
	dockerCLI := func(ctx context.Context, cmd ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "docker", append(append([]string{}, args...), cmd...)...).CombinedOutput()
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, _ = dockerCLI(ctx, "rm", "-fv", name+"-dual", name+"-v4")
		_, _ = dockerCLI(ctx, "image", "rm", name)
	})
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", filepath.Join(dir, "ufw.test"), ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build container test: %v\n%s", err, out)
	}
	dockerfile := `FROM debian:13-slim
RUN apt-get update && apt-get install -y --no-install-recommends ufw iptables nftables iproute2 netcat-openbsd systemd docker.io docker-cli busybox-static && rm -rf /var/lib/apt/lists/*
RUN systemctl disable docker.service docker.socket containerd.service && mkdir -p /ufw-root/bin && cp /bin/busybox /ufw-root/bin/busybox && echo ufw-docker > /ufw-root/index.html
COPY ufw.test /ufw.test
`
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := dockerCLI(t.Context(), "build", "-t", name, dir); err != nil {
		t.Fatalf("build ufw fixture: %v\n%s", err, out)
	}
	for _, variant := range []string{"dual", "v4"} {
		container := name + "-" + variant
		if out, err := dockerCLI(t.Context(), "run", "-d", "--rm", "--name", container, "--privileged", "--network", "none",
			"--cgroupns=private", "--tmpfs", "/run", "--tmpfs", "/run/lock", name,
			"/usr/lib/systemd/systemd", "--unit=multi-user.target"); err != nil {
			t.Fatalf("start ufw fixture: %v\n%s", err, out)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		for {
			if _, err := dockerCLI(ctx, "exec", container, "systemctl", "show", "sysinit.target", "--property=ActiveState", "--value"); err == nil {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("systemd did not become ready in the ufw fixture")
			case <-time.After(250 * time.Millisecond):
			}
		}
		cancel()
		out, err := dockerCLI(t.Context(), "exec", "-e", "DOCKWELL_TEST_UFW_INNER=1", "-e", "DOCKWELL_TEST_UFW_FAMILY="+variant,
			container, "/ufw.test", "-test.v", "-test.timeout=7m", "-test.run=^TestUFWTakeoverOnRealDocker$")
		if err != nil || !strings.Contains(string(out), "--- PASS: TestUFWTakeoverOnRealDocker ") {
			t.Fatalf("ufw fixture %s: %v\n%s", variant, err, out)
		}
		t.Logf("ufw fixture %s passed\n%s", variant, out)
		if out, err := dockerCLI(t.Context(), "rm", "-f", container); err != nil {
			t.Fatalf("remove the ufw fixture: %v\n%s", err, out)
		}
	}
}

type ufwCheckedTable struct {
	*nftables.Firewall
	check func() error
	last  nftables.Table
}

func (f *ufwCheckedTable) Load(ctx context.Context, table nftables.Table) (nftables.Loaded, error) {
	loaded, err := f.Firewall.Load(ctx, table)
	if err == nil {
		if table.UFW != nil {
			f.last = table
		}
		err = f.check()
	}
	return loaded, err
}

type ufwCheckedSwitch struct {
	*ufwHost
	fail  bool
	check func() error
}

func (h *ufwCheckedSwitch) SetUFW(ctx context.Context, base *nftables.UFW, enable bool) error {
	if err := h.ufwHost.SetUFW(ctx, base, enable); err != nil {
		return err
	}
	if err := h.check(); err != nil {
		return err
	}
	if h.fail && !enable {
		return errors.New("injected failure after ufw stopped")
	}
	return nil
}

func (f *ufwCheckedTable) Delete(ctx context.Context) error {
	err := f.Firewall.Delete(ctx)
	if err == nil {
		err = f.check()
	}
	return err
}

type ufwRevisionHost struct {
	resource.Local
	manager *access.Manager
}

func (h ufwRevisionHost) ConfirmAccess(ctx context.Context, change string) (resource.AccessVerdict, error) {
	return h.manager.Confirm(ctx, change), nil
}

type ufwRevisionFleet struct {
	server string
	agent  resource.Agent
}

func (f ufwRevisionFleet) Agent(id string) (resource.Agent, bool) {
	return f.agent, id == f.server
}

func testUFWTakeoverInContainer(t *testing.T) {
	ipv6 := os.Getenv("DOCKWELL_TEST_UFW_FAMILY") != "v4"
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status, err := exec.CommandContext(ctx, "ufw", "status", "verbose").CombinedOutput()
		t.Logf("ufw status verbose (error: %v):\n%s", err, status)
		defaults, err := os.ReadFile("/etc/default/ufw")
		var policy []string
		for line := range strings.SplitSeq(string(defaults), "\n") {
			if strings.HasPrefix(line, "DEFAULT_") || strings.HasPrefix(line, "IPV6=") ||
				strings.HasPrefix(line, "MANAGE_BUILTINS=") || strings.HasPrefix(line, "IPT_SYSCTL=") {
				policy = append(policy, line)
			}
		}
		t.Logf("/etc/default/ufw policies (error: %v):\n%s", err, strings.Join(policy, "\n"))
	})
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
	if !ipv6 {
		run("sed", "-i", "s/^IPV6=yes$/IPV6=no/", "/etc/default/ufw")
	}
	run("ufw", "default", "reject", "incoming")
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
	checkTraffic := func() error {
		if err := out.(*os.File).SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			return err
		}
		if _, err := fmt.Fprintln(in, "ssh stays up"); err != nil {
			return err
		}
		line, err := replies.ReadString('\n')
		if err != nil {
			return fmt.Errorf("reading the established SSH connection: %w", err)
		}
		if line != "ssh stays up\n" {
			return fmt.Errorf("unexpected reply on the established SSH connection: %q", line)
		}
		endpoints := [][2]string{{"192.0.2.1", "2222"}, {"192.0.2.1", "2443"}}
		if ipv6 {
			endpoints = append(endpoints, [2]string{"2001:db8::1", "2222"})
		}
		for _, endpoint := range endpoints {
			cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", "ufw-peer", "nc", "-w", "1", "-z", endpoint[0], endpoint[1])
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("expected a connection to %s port %s: %w", endpoint[0], endpoint[1], err)
			}
		}
		endpoints = [][2]string{{"192.0.2.1", "2999"}, {"2001:db8::1", "2443"}}
		if !ipv6 {
			endpoints = append(endpoints, [2]string{"2001:db8::1", "2222"})
		}
		for _, endpoint := range endpoints {
			cmd := exec.CommandContext(t.Context(), "ip", "netns", "exec", "ufw-peer", "nc", "-w", "1", "-z", endpoint[0], endpoint[1])
			var denied *exec.ExitError
			err := cmd.Run()
			if err == nil {
				return fmt.Errorf("unexpected access to %s port %s", endpoint[0], endpoint[1])
			}
			if !errors.As(err, &denied) || denied.ExitCode() != 1 {
				return fmt.Errorf("probing blocked port %s on %s: %w", endpoint[1], endpoint[0], err)
			}
		}
		return nil
	}
	check := func() {
		t.Helper()
		if err := checkTraffic(); err != nil {
			t.Fatal(err)
		}
	}
	check()
	tools := &hosttool.Runner{}
	dir := t.TempDir()
	pins := func(context.Context) (access.Pins, error) { return access.Pins{SSHPorts: []uint16{2222}}, nil }
	backend := &ufwCheckedSwitch{ufwHost: &ufwHost{reader: newFirewallReader(Config{Tools: tools}), pins: pins, files: os.DirFS("/")}, check: checkTraffic}
	table := &ufwCheckedTable{Firewall: &nftables.Firewall{Run: tools}, check: checkTraffic}
	m := &access.Manager{
		Dir: dir, Table: table, Docker: access.DockerReader(docker.New(docker.DefaultSocket), docker.DefaultSocket),
		DeadMan: access.NewDeadMan(tools, dir), Pins: pins, UFW: backend,
	}
	if err := m.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, preview := m.AppliedWithUFW(t.Context())
	if preview.GetEvidence() == "" || len(preview.GetRules()) != 2 {
		_, _, diagnostic := backend.Inspect(t.Context())
		t.Fatalf("eligible ufw should have two managed rules: %v\nufw inspection: %v", preview, diagnostic)
	}
	db, _ := storetest.Open(t, store.SQLite)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	const serverID = "srv_ufw"
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.CreateServer(t.Context(), store.Server{ID: serverID, Name: "ufw-test", CreatedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(&firewall.Driver{Backend: m}, &firewall.PolicyDriver{Backend: m})
	fleet := ufwRevisionFleet{server: serverID, agent: ufwRevisionHost{Local: resource.Local{Drivers: kinds, Server: serverID}, manager: m}}
	engine := revision.New(db, kinds, fleet, nil, logger)
	var edits []revision.Edit
	for _, rule := range preview.GetRules() {
		edits = append(edits, revision.Edit{
			Ref: resource.Ref{Kind: firewall.Kind, Scope: serverID, Name: rule.GetName()}, Spec: rule.GetRule(), MustCreate: true,
		})
	}
	edits = append(edits, revision.Edit{
		Ref:  resource.Ref{Kind: firewall.PolicyKind, Scope: serverID, Name: firewall.PolicyName},
		Spec: &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: preview.GetEvidence()},
	})
	propose := func() *revision.Plan {
		t.Helper()
		p, err := engine.Propose(t.Context(), revision.Proposal{Summary: "Take over ufw", Actor: "usr_test", Edits: edits})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	apply := func(p *revision.Plan, fail bool) {
		t.Helper()
		backend.fail = fail
		wait := make(chan error, 1)
		go func() { wait <- engine.Apply(t.Context(), p.Change) }()
		deadline := time.After(35 * time.Second)
		for {
			select {
			case err := <-wait:
				t.Fatalf("revision ended before Keep: %v", err)
			case <-deadline:
				t.Fatal("revision did not reach Keep")
			case <-time.After(50 * time.Millisecond):
				verdict, err := engine.ConfirmAccess(t.Context(), p.Change, serverID, time.Time{})
				if err != nil {
					t.Fatal(err)
				}
				if verdict == resource.AccessNotWaiting {
					continue
				}
				if fail && verdict != resource.AccessRolledBack || !fail && verdict != resource.AccessKept {
					t.Fatalf("Keep verdict %v", verdict)
				}
				if err := <-wait; (err != nil) != fail {
					t.Fatalf("revision result: %v", err)
				}
				return
			}
		}
	}
	apply(propose(), true)
	active, _, err := backend.Inspect(t.Context())
	if err != nil || active.Evidence != preview.GetEvidence() || m.Applied().Live != nil {
		t.Fatalf("rollback did not restore the original ufw policy: %v, %v", active, err)
	}
	check()
	// Simulate termination immediately after the live switch, leaving the
	// journal and boot rule behind for a new manager to recover.
	replacement := table.last
	if _, err := table.Load(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	script, err := replacement.Script()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := json.Marshal(struct {
		Wait   string
		Policy *nftables.UFW
	}{Wait: "terminated-at-keep", Policy: replacement.UFW})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"confirmed.nft": []byte(script), "ufw-switch.json": journal} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := backend.SetUFWBoot(t.Context(), dir, true); err != nil {
		t.Fatal(err)
	}
	backend.fail = false
	if err := backend.SetUFW(t.Context(), replacement.UFW, false); err != nil {
		t.Fatal(err)
	}
	restarted := &access.Manager{Dir: dir, Table: table, DeadMan: access.NewDeadMan(tools, dir), Pins: pins, UFW: backend}
	if err := restarted.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	if active, _, err := backend.Inspect(t.Context()); err != nil || active.Evidence != preview.GetEvidence() {
		t.Fatalf("restart did not restore the original ufw policy: %v, %v", active, err)
	}
	takeover := propose()
	apply(takeover, false)
	if status := run("ufw", "status"); strings.TrimSpace(status) != "Status: inactive" {
		t.Fatalf("ufw still running: %s", status)
	}
	check()
	// Simulate boot's loss of kernel state with no agent running, then
	// start the installed unit alone and assert live traffic again.
	run("systemctl", "is-enabled", ufwBootUnit)
	run("nft", "delete", "table", "inet", "dockwell")
	run("systemctl", "restart", ufwBootUnit)
	check()

	run("mkdir", "-p", "/etc/docker")
	if err := os.WriteFile("/etc/docker/daemon.json", []byte(`{"storage-driver":"vfs","ip6tables":false,"userland-proxy":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	run("systemctl", "start", "docker.service")
	run("tar", "-cf", "/tmp/dockwell-ufw-docker.tar", "-C", "/ufw-root", ".")
	run("docker", "import", "/tmp/dockwell-ufw-docker.tar", "dockwell-ufw-fixture")
	run("docker", "run", "--detach", "--security-opt", "apparmor=unconfined", "--name", "ufw-published", "-p", "192.0.2.1:28080:8080",
		"dockwell-ufw-fixture", "/bin/busybox", "httpd", "-f", "-p", "8080", "-h", "/")
	run("ip", "netns", "exec", "ufw-peer", "busybox", "httpd", "-p", "9080", "-h", "/ufw-root")
	checkDocker := func() {
		t.Helper()
		if response := run("ip", "netns", "exec", "ufw-peer", "busybox", "wget", "-qO-", "http://192.0.2.1:28080/"); strings.TrimSpace(response) != "ufw-docker" {
			t.Fatalf("published port replied %q", response)
		}
		if response := run("docker", "exec", "ufw-published", "/bin/busybox", "wget", "-qO-", "http://192.0.2.2:9080/"); strings.TrimSpace(response) != "ufw-docker" {
			t.Fatalf("Docker egress replied %q", response)
		}
	}
	checkDocker()
	undo, err := engine.Undo(t.Context(), takeover.Change, revision.By{Actor: "usr_test"})
	if err != nil {
		t.Fatal(err)
	}
	apply(undo, false)
	checkDocker()
	if _, err := os.Stat(ufwBootPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("boot unit survived undo: %v", err)
	}
	if active, _, err := backend.inspect(t.Context(), false); err != nil || active.Evidence != preview.GetEvidence() || len(m.Applied().Rules) != 0 {
		t.Fatalf("undo did not restore the original ufw policy: %v, %v", active, err)
	}
	check()
}
