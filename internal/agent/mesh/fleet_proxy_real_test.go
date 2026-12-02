// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/resource"
)

type fleetFixture struct {
	Docker, Caddy string
	Route         resource.Ref
}

// fleetInNamespace keeps one agent running as fleet lists change. At the end,
// closing stdin lets it stop its listeners and its own Caddy.
func fleetInNamespace(t *testing.T, argv []string, f fleetFixture) func(ingress.Fleet) {
	t.Helper()
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(argv[0], append(argv[1:], "-test.run=^TestFleetProxyNamespaceHelper$")...)
	cmd.Env = append(os.Environ(), "DOCKWELL_FLEET_FIXTURE="+string(b))
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_, _ = io.Copy(io.Discard, out)
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	send, receive := json.NewEncoder(in), json.NewDecoder(out)
	return func(f ingress.Fleet) {
		t.Helper()
		if err := send.Encode(f); err != nil {
			t.Fatal(err)
		}
		var message string
		if err := receive.Decode(&message); err != nil {
			b, _ := io.ReadAll(out)
			t.Fatalf("the fleet fixture stopped answering: %v %s", err, b)
		}
		if message != "" {
			t.Fatal(message)
		}
	}
}

func TestFleetProxyNamespaceHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_FLEET_FIXTURE")
	if raw == "" {
		t.Skip("the real Docker test starts this helper")
	}
	var f fleetFixture
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "dw-fi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	m := &ingress.Manager{Dir: dir, SecureFleet: true, PathsReady: func() bool { return true }, Proxy: fleetTargetProxy{}}
	if f.Docker != "" {
		m.Client = docker.New(f.Docker)
	}
	if f.Caddy != "" {
		r := &fleetFixtureRuntime{dir: dir, bin: f.Caddy}
		proxy := &caddy.Caddy{Dir: dir, Runtime: r, FleetDNSPort: caddy.FleetResolverPort, HTTPPort: 18080}
		m.Proxy = proxy
		t.Cleanup(proxy.CloseFleet)
		t.Cleanup(r.stop)
		if err := proxy.Start(t.Context(), nil, true); err != nil {
			t.Fatal(err)
		}
		route := ingress.Route{ID: ingress.RouteID(f.Route), Domain: "fleet.example.com", Plain: true, PlainForAnyone: true, Balance: &ingress.Balance{}}
		if err := proxy.PutRoute(t.Context(), route); err != nil {
			t.Fatal(err)
		}
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var fleet ingress.Fleet
		if err := in.Decode(&fleet); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatal(err)
		}
		var message string
		if err := m.PutFleet(t.Context(), fleet); err != nil {
			message = err.Error()
		}
		if err := out.Encode(message); err != nil {
			t.Fatal(err)
		}
	}
}

type fleetTargetProxy struct{ ingress.Proxy }

func (fleetTargetProxy) Routes(context.Context) ([]ingress.Route, error) { return nil, nil }

type fleetFixtureRuntime struct {
	caddy.Runtime
	dir, bin string
	cmd      *exec.Cmd
}

func (r *fleetFixtureRuntime) Paths() caddy.Paths {
	return caddy.Paths{
		Data: filepath.Join(r.dir, "data"), Config: filepath.Join(r.dir, "config"),
		Run: filepath.Join(r.dir, "run"), Boot: filepath.Join(r.dir, "boot"),
	}
}

func (r *fleetFixtureRuntime) Status(context.Context) (ingress.Status, error) {
	return ingress.Status{Exists: r.cmd != nil, Running: r.cmd != nil}, nil
}

func (r *fleetFixtureRuntime) Run(_ context.Context, config string) error {
	if err := os.Chmod(r.dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(r.dir, "caddy")
	raw, err := os.ReadFile(r.bin)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, 0o755); err != nil {
		return err
	}
	p := r.Paths()
	cmd := exec.Command(path, "run", "--config", config)
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+p.Data, "XDG_CONFIG_HOME="+p.Config, caddy.AdminEnv(p))
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: caddy.ProxyUID, Gid: caddy.ProxyUID}, Pdeathsig: syscall.SIGTERM}
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	r.cmd = cmd
	return nil
}

func (r *fleetFixtureRuntime) stop() {
	if r.cmd != nil {
		_ = r.cmd.Process.Signal(syscall.SIGTERM)
		_ = r.cmd.Wait()
		r.cmd = nil
	}
}

func (r *fleetFixtureRuntime) Abandon(context.Context) error {
	r.stop()
	return nil
}

func (*fleetFixtureRuntime) Pull(context.Context) error { return nil }
