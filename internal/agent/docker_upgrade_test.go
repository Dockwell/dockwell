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
	if _, err := cfg.verifyEngine(t.Context(), change, true, true); err == nil {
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
	if _, err := cfg.verifyEngine(t.Context(), change, true, true); err == nil {
		t.Fatal("released changed storage")
	}
	if _, err := os.Stat(w.active()); err != nil {
		t.Fatal(err)
	}
	e.RawInfo = ""
	if _, err := cfg.verifyEngine(t.Context(), change, true, true); err != nil {
		t.Fatal(err)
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
	e := dockertest.New(t)
	e.AddContainer(docker.Container{Name: "/pg", HostConfig: docker.HostConfig{PortBindings: map[string][]docker.PortBinding{"5432/tcp": {{HostPort: "15432"}}}}})
	cfg := &Config{Docker: e.Client(), ControlStore: "postgres://127.0.0.1:15432/db"}
	if err := cfg.checkControlStore(t.Context()); !errors.Is(err, errDependentStore) {
		t.Fatal(err)
	}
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
	u := &v1.HostDockerUpgrade{ChangeId: change, Driver: "overlay2", To: "27.5.1", Transaction: &v1.PackageInstall{}}
	ask := &agentv1.UpgradeDocker{Operation: "seal", Change: change, Reviewed: u}
	if err := cfg.closeUndispatched(t.Context(), ask); err != nil {
		t.Fatal(err)
	}
	if err := cfg.startEngine(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	r, err := cfg.verifyEngine(t.Context(), change, true, true)
	if err != nil || r.GetProgress().GetPhase() != "refused" {
		t.Fatal(r, err)
	}
}
