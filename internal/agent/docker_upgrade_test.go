// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/updates"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

type upgradeRefs struct {
	Desired
	names []string
}

func (r upgradeRefs) Refs() []resource.Ref {
	var out []resource.Ref
	for _, name := range r.names {
		out = append(out, resource.Ref{Kind: "service", Scope: "env_demo", Name: name})
	}
	return out
}

func TestDockerUpgradeReconcile(t *testing.T) {
	e := dockertest.New(t)
	cfg := &Config{Docker: e.Client(), Desired: upgradeRefs{names: []string{"running", "paused", "stopped", "primary"}}}
	add := func(name string, running, paused bool) string {
		state := docker.State{Status: "exited", Running: running, Paused: paused}
		if running {
			state.Status = "running"
		}
		return e.AddContainer(docker.Container{Name: "/" + name, Config: docker.Config{Image: "nginx", Labels: map[string]string{docker.LabelProject: "env_demo", docker.LabelService: name}}, State: state}).ID
	}
	running := add("running", true, false)
	paused := add("paused", true, true)
	stopped := add("stopped", false, false)
	outside := add("external", true, false)
	primary := add("primary", true, false)
	rows, err := cfg.inventoryForUpgrade(t.Context())
	if err != nil || len(rows) != 5 {
		t.Fatal(rows, err)
	}
	for _, r := range rows {
		r.ProtectedPrimary = r.Id == primary
	}
	plan := &v1.HostDockerUpgrade{Containers: rows, Transaction: &v1.PackageInstall{}}
	for _, id := range []string{running, paused, outside, primary} {
		e.Stop(id)
	}
	if err := cfg.Docker.StartContainer(t.Context(), stopped); err != nil {
		t.Fatal(err)
	}
	_, err = cfg.restoreEngine(t.Context(), plan, true)
	if !errors.Is(err, errEngineWaiting) || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("lease: %v", err)
	}
	check := func(id string, running, paused bool) {
		t.Helper()
		c, err := cfg.Docker.InspectContainer(t.Context(), id)
		if err != nil || c.State.Running != running || c.State.Paused != paused {
			t.Fatalf("container %s: %+v, %v", id, c, err)
		}
	}
	check(primary, false, false)
	check(running, true, false)
	check(paused, true, true)
	check(stopped, false, false)
	check(outside, false, false)
	if err := cfg.Docker.StartContainer(t.Context(), primary); err != nil {
		t.Fatal(err)
	}
	notes, err := cfg.restoreEngine(t.Context(), plan, false)
	if err != nil || !strings.Contains(strings.Join(notes, " "), "external") {
		t.Fatal(notes, err)
	}
	replacement := add("running", false, false)
	if _, err := cfg.restoreEngine(t.Context(), plan, true); err == nil || !strings.Contains(err.Error(), replacement) {
		t.Fatal(err)
	}
	check(replacement, false, false)
	e.Remove(replacement)
	e.Remove(running)
	if _, err := cfg.restoreEngine(t.Context(), plan, true); err == nil || !strings.Contains(err.Error(), "disappeared") {
		t.Fatal(err)
	}
}

func manualEngineRelease(change string) *agentv1.UpgradeDocker {
	return &agentv1.UpgradeDocker{Operation: "release", Change: change, Reviewed: &v1.HostDockerUpgrade{}}
}

func TestDockerUpgradeAgentResumesAndHolds(t *testing.T) {
	root := t.TempDir()
	e := dockertest.New(t)
	cfg := &Config{Dir: root, Docker: e.Client(), Updates: updates.New(updates.Options{Root: root}), unfinished: newUnfinished(), Logger: slog.Default()}
	if err := cfg.resumeEngine(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := cfg.engineWorker
	const change = "chg_1"
	if err := os.MkdirAll(w.folder(change), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &engineReceipt{Started: time.Now().Add(-time.Minute), Plan: &v1.HostDockerUpgrade{ChangeId: change, Driver: "overlay2", To: "27.3.1", Transaction: &v1.PackageInstall{Packages: []*v1.PackageUpdate{{Name: "docker-ce", Installed: "5:27.3.0-1", Available: "5:27.3.1-1"}}}}, Progress: &v1.DockerUpgradeProgress{Active: true, Held: true, Phase: "installing"}}
	if err := w.save(r); err != nil {
		t.Fatal(err)
	}
	if err := writeDockerCleanupFile(w.active(), []byte(change)); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change)); err == nil {
		t.Fatal("released during apt")
	}
	if err := os.WriteFile(filepath.Join(w.folder(change), "exit"), []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.resumeEngine(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.unfinished.claim(resource.Ref{}); ok {
		t.Fatal("agent reconciled while held")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		r, err := w.read(change)
		if err != nil {
			t.Fatal(err)
		}
		if r.Progress.Phase == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("recovery stalled: %v", r.Progress)
		}
	}
	e.RawInfo = `{"Driver":"overlayfs","DriverStatus":[["driver-type","io.containerd.snapshotter.v1"]]}`
	if _, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change)); err == nil {
		t.Fatal("released changed storage")
	}
	if _, err := os.Stat(w.active()); err != nil {
		t.Fatal(err)
	}
	e.RawInfo = ""
	release := &agentv1.UpgradeDocker{Operation: "release", Change: change, HealthProblem: "web failed its check"}
	if _, err := cfg.verifyEngine(t.Context(), release); err != nil {
		t.Fatal(err)
	}
	saved, err := w.read(change)
	if err != nil || saved.Progress.Phase != "released" || saved.Progress.Problem != release.HealthProblem || !saved.Progress.Fatal {
		t.Fatal(saved, err)
	}
	if err := cfg.startEngine(t.Context(), r.Plan); err != nil {
		t.Fatalf("replayed start: %v", err)
	}
	if got := recoveryCommand(r.Plan); got != "apt-get install --allow-downgrades docker-ce=5:27.3.0-1" {
		t.Fatal(got)
	}
}

func TestDockerUpgradeStore(t *testing.T) {
	e := dockertest.New(t)
	cfg := &Config{Docker: e.Client()}
	e.AddNetwork(docker.Network{Name: "data", IPAM: docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "172.30.0.0/16"}}}})
	for _, dsn := range []string{"sqlite", "postgres://192.0.2.1/db", "postgres://127.0.0.1:45678/db", "postgres://172.30.0.3/db", "postgres://no-such-store.invalid/db", "postgres://localhost/db?hostaddr=172.30.0.3", "postgres:///db?host=/not/a/socket", ""} {
		cfg.ControlStore = dsn
		if err := cfg.checkControlStore(t.Context()); (err == nil) != slices.Contains([]string{"sqlite", "postgres://192.0.2.1/db"}, dsn) {
			t.Errorf("%s: %v", dsn, err)
		}
	}
}

func TestUpgradeVolumeInventoryRefusesPlugin(t *testing.T) {
	e := dockertest.New(t)
	e.AddVolume(docker.Volume{Name: "ledger", Driver: "remote"})
	cfg := &Config{Docker: e.Client()}
	if err := cfg.upgradeVolumes(t.Context(), &v1.HostDockerUpgrade{}); err == nil || !strings.Contains(err.Error(), "ledger") {
		t.Fatalf("plugin volume: %v", err)
	}
}

func TestUpgradeStorePublishedPort(t *testing.T) {
	proc := t.TempDir()
	for _, path := range []string{"net", "1/ns", "2/ns", "2/fd", "3/fd"} {
		if err := os.MkdirAll(filepath.Join(proc, path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"net/tcp":  "0: 00000000:3C48 0 0A 0 0 0 0 0 101\n",
		"net/tcp6": "0: 00000000000000000000000000000000:3C48 0 0A 0 0 0 0 0 102\n",
		"2/cgroup": "0::/system.slice/postgresql.service\n",
	} {
		if err := os.WriteFile(filepath.Join(proc, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for path, dest := range map[string]string{"1/ns/mnt": "mnt:[1]", "2/ns/mnt": "mnt:[1]", "2/exe": "/usr/bin/postgres", "2/fd/5": "socket:[101]", "2/fd/6": "socket:[102]"} {
		if err := os.Symlink(dest, filepath.Join(proc, path)); err != nil {
			t.Fatal(err)
		}
	}
	e := dockertest.New(t)
	cfg := &Config{Docker: e.Client(), ControlStore: "postgres://127.0.0.1:15432/db"}
	check := func(allowed bool) {
		t.Helper()
		if err := cfg.checkControlStoreAt(t.Context(), proc); (err == nil) != allowed {
			t.Fatalf("allowed %v: %v", allowed, err)
		}
	}
	check(true)
	pg := e.AddContainer(docker.Container{Name: "/pg", State: docker.State{Running: true, Status: "running"}, HostConfig: docker.HostConfig{PortBindings: map[string][]docker.PortBinding{"5432/tcp": {{HostPort: "15432"}}}}})
	check(false)
	e.Remove(pg.ID)
	check(true)
	if err := os.Rename(filepath.Join(proc, "2", "fd", "6"), filepath.Join(proc, "3", "fd", "6")); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestDockerUpgradeLateDispatch(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"run/systemd/system", "usr/bin"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "usr", "bin", "systemctl"), []byte("#!/bin/sh\necho inactive\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Dir: root, Docker: dockertest.New(t).Client(), Updates: updates.New(updates.Options{Root: root}), unfinished: newUnfinished()}
	if err := cfg.resumeEngine(t.Context()); err != nil {
		t.Fatal(err)
	}
	const change = "chg_late"
	u := &v1.HostDockerUpgrade{ChangeId: change, Driver: "overlay2", From: "27.3.1", To: "27.5.1", Transaction: &v1.PackageInstall{}}
	ask := &agentv1.UpgradeDocker{Operation: "seal", Change: change, Reviewed: u}
	if err := cfg.closeUndispatched(t.Context(), ask); err != nil {
		t.Fatal(err)
	}
	if err := cfg.startEngine(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	r, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change))
	if err != nil || r.GetProgress().GetPhase() != "refused" {
		t.Fatal(r, err)
	}
}

func TestDockerUpgradeReviewFacts(t *testing.T) {
	u := &v1.HostDockerUpgrade{Driver: "overlay2", Install: &v1.DockerInstall{Versions: []string{"27.5.1"}}, Transaction: &v1.PackageInstall{Packages: []*v1.PackageUpdate{{Name: "docker-ce", Available: "27.5.1"}}}, Containers: []*v1.DockerUpgradeContainer{{Id: "original", State: "running", Effective: "always", StartedAt: "earlier"}}}
	now := proto.CloneOf(u)
	pkg := now.Transaction.Packages[0]
	pkg.Summary, pkg.Advisory, pkg.Severity = "Docker Engine", "ALSA-2026:100", "Important"
	now.Containers[0].StartedAt = "restored at the gate"
	now.Install.Versions = []string{"27.5.2", "27.5.1"}
	if !sameEnginePlan(u, now) {
		t.Fatal("a newer listing or restart invalidated unchanged pins and identity")
	}
	for name, change := range map[string]func(*v1.HostDockerUpgrade){
		"pin":         func(v *v1.HostDockerUpgrade) { v.Transaction.Packages[0].Available = "27.5.2" },
		"driver":      func(v *v1.HostDockerUpgrade) { v.Driver = "overlayfs" },
		"snapshotter": func(v *v1.HostDockerUpgrade) { v.Snapshotter = "new" },
		"id":          func(v *v1.HostDockerUpgrade) { v.Containers[0].Id = "new" },
		"state":       func(v *v1.HostDockerUpgrade) { v.Containers[0].State = "stopped" },
		"policy":      func(v *v1.HostDockerUpgrade) { v.Containers[0].Effective = "no" },
	} {
		changed := proto.CloneOf(now)
		change(changed)
		if sameEnginePlan(u, changed) {
			t.Errorf("%s change accepted", name)
		}
	}
}

func TestDockerUpgradeInterruptedBeforeMarker(t *testing.T) {
	for _, installed := range []bool{true, false} {
		t.Run(map[bool]string{true: "configured", false: "incomplete"}[installed], func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o700); err != nil {
				t.Fatal(err)
			}
			state := "iU"
			if installed {
				state = "ii"
			}
			if err := os.WriteFile(filepath.Join(root, "usr", "bin", "dpkg-query"), []byte("#!/bin/sh\nprintf 'docker-ce\tamd64\t27.3.1\t"+state+" \n'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			e := dockertest.New(t)
			cfg := &Config{Dir: root, Docker: e.Client(), Updates: updates.New(updates.Options{Root: root}), unfinished: newUnfinished(), Logger: slog.Default()}
			const change = "chg_crash"
			w := &engineWorker{dir: filepath.Join(root, "engine-upgrades")}
			if err := os.MkdirAll(w.folder(change), 0o700); err != nil {
				t.Fatal(err)
			}
			r := &engineReceipt{Started: time.Now(), Plan: &v1.HostDockerUpgrade{ChangeId: change, To: "27.3.1", Driver: "overlay2", Transaction: &v1.PackageInstall{Packages: []*v1.PackageUpdate{{Name: "docker-ce", Available: "27.3.1"}}}}, Progress: &v1.DockerUpgradeProgress{Phase: "installing", Active: true, Held: true}}
			if err := w.save(r); err != nil {
				t.Fatal(err)
			}
			if err := cfg.resumeEngine(t.Context()); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				got, err := w.read(change)
				if err != nil {
					t.Fatal(err)
				}
				d := got.Progress
				if d.Phase == "ready" || d.Phase == "failed" {
					if d.Active || !d.Held || (d.Phase == "ready") != installed || !installed && !strings.Contains(d.Problem, "dpkg") {
						t.Fatal(d)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal(d)
				}
			}
			if _, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDockerReleaseIgnoresAppStateButChecksEngineAndIDs(t *testing.T) {
	root := t.TempDir()
	e := dockertest.New(t)
	c := e.AddContainer(docker.Container{Name: "/app", State: docker.State{Status: "exited"}})
	cfg := &Config{Dir: root, Docker: e.Client(), Updates: updates.New(updates.Options{Root: root}), unfinished: newUnfinished()}
	if err := cfg.resumeEngine(t.Context()); err != nil {
		t.Fatal(err)
	}
	const change = "chg_app"
	w := cfg.engineWorker
	if err := os.MkdirAll(w.folder(change), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &engineReceipt{Plan: &v1.HostDockerUpgrade{ChangeId: change, Driver: "overlay2", From: "27.2.1", To: "27.3.1", Transaction: &v1.PackageInstall{}, Containers: []*v1.DockerUpgradeContainer{{Id: c.ID, Managed: true, State: "running"}}}, Progress: &v1.DockerUpgradeProgress{Phase: "failed", Held: true}}
	if err := w.save(r); err != nil {
		t.Fatal(err)
	}
	if err := writeDockerCleanupFile(w.active(), []byte(change)); err != nil {
		t.Fatal(err)
	}
	if err := cfg.resumeEngine(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.EngineVersion = "26.0.0"
	if _, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change)); err == nil {
		t.Fatal("released the wrong engine")
	}
	e.EngineVersion = "27.3.1"
	r.Plan.Containers[0].Id = "missing"
	if err := w.save(r); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change)); err == nil {
		t.Fatal("released a missing container")
	}
	r.Plan.Containers[0].Id = c.ID
	if err := w.save(r); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.verifyEngine(t.Context(), manualEngineRelease(change)); err != nil {
		t.Fatal(err)
	}
	if _, refused := cfg.unfinished.begin(t.Context(), &agentv1.Call{Call: &agentv1.Call_Apply{Apply: &agentv1.ApplyCall{Desired: &agentv1.DesiredResource{Resource: &v1.ResourceRef{Kind: "service", Name: "app"}}}}}); refused != nil {
		t.Fatalf("fixing deploy refused: %v", refused)
	}
}

func TestDockerOverviewVersionsOnDemand(t *testing.T) {
	c := &calls{inventoryReads: make(chan struct{}, 1), cfg: Config{Docker: dockertest.New(t).Client(), Updates: updates.New(updates.Options{Root: t.TempDir()}), engineWorker: &engineWorker{}}}
	for _, requested := range []bool{false, true} {
		got := c.run(t.Context(), &agentv1.Call{Call: &agentv1.Call_DockerInventoryList{DockerInventoryList: &agentv1.DockerInventoryListCall{Overview: true, UpgradeVersions: requested}}})
		if summary := got.GetDockerInventoryList().GetOverview(); summary == nil || (summary.Install != nil) != requested {
			t.Fatalf("versions requested=%v: %v", requested, got)
		}
	}
}

func TestDockerUpgradeTransientRecovery(t *testing.T) {
	ctx := t.Context()
	e := dockertest.New(t)
	root := t.TempDir()
	cfg := &Config{Docker: e.Client(), Desired: upgradeRefs{names: []string{"web", "worker"}}, Dir: root, Updates: updates.New(updates.Options{Root: root}), unfinished: newUnfinished(), Logger: slog.Default()}
	if err := cfg.resumeEngine(ctx); err != nil {
		t.Fatal(err)
	}
	add := func(name string) string {
		return e.AddContainer(docker.Container{Name: "/" + name + "-1", Config: docker.Config{Image: "nginx", Labels: map[string]string{docker.LabelProject: "env_demo", docker.LabelService: name}}}).ID
	}
	web, worker, other := add("web"), add("worker"), add("external")
	rows, err := cfg.inventoryForUpgrade(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan := &v1.HostDockerUpgrade{ChangeId: "chg_wait", Driver: "overlay2", To: "27.3.1", Containers: rows, Transaction: &v1.PackageInstall{}}
	loop := func(c *docker.Container) {
		c.State = docker.State{Status: "restarting", Restarting: true, Running: true}
	}
	e.Edit(other, loop)
	e.Stop(web)
	if _, err := cfg.restoreEngine(ctx, plan, true); err != nil || !e.Container(web).State.Running || !e.Container(other).State.Restarting {
		t.Fatalf("external restart blocked restoring web with restart=no: %v", err)
	}
	for _, state := range []string{"removing", "restarting"} {
		e.Stop(web)
		e.Edit(worker, func(c *docker.Container) {
			c.State = docker.State{Status: state, Restarting: state == "restarting", Running: state == "restarting"}
		})
		if _, err := cfg.restoreEngine(ctx, plan, true); !errors.Is(err, errEngineWaiting) || !e.Container(web).State.Running {
			t.Fatalf("worker %s: %v", state, err)
		}
	}
	w := cfg.engineWorker
	if err := os.MkdirAll(w.folder(plan.ChangeId), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.followEngine(&engineReceipt{Plan: plan, Progress: &v1.DockerUpgradeProgress{Held: true, Phase: "recovering", EngineReady: time.Now().Add(-6 * time.Minute).Unix()}})
	r, err := w.read(plan.ChangeId)
	if err != nil {
		t.Fatal(err)
	}
	p := r.Progress
	if p.Phase != "ready" || !p.Fatal || !strings.Contains(p.Problem, "worker-1") || strings.Contains(p.Problem, "plan again") || p.FailedService.GetName() != "worker" || p.FailedService.GetScope() != "env_demo" {
		t.Fatal(p)
	}
}
