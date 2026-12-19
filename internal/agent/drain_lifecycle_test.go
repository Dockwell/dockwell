// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/container"
)

type drainServiceFixture struct {
	d       *drainManager
	runtime *container.Docker
	target  container.Target
	g       drain.Grant
}

func newDrainService(t *testing.T) *drainServiceFixture {
	t.Helper()
	d, eng, g := exportFixture(t)
	for _, image := range []string{"api:1", "api:2"} {
		eng.AddLocalImage(image, dockertest.Image{Config: docker.Config{Cmd: []string{"serve"}}})
	}
	d.docker.Adopted = &docker.Adopted{}
	rt := &container.Docker{Client: d.docker, Bind: d.bindContainer, Unbind: d.unbind, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1}
	project := docker.Project("env_shop")
	return &drainServiceFixture{d, rt, container.Target{Name: project + "-api-1", Project: project, Scope: "env_shop", Service: "api", Scoped: true}, g}
}

func (f *drainServiceFixture) sources(t *testing.T, want int) []drainSource {
	t.Helper()
	got, code, err := f.d.sources(t.Context(), f.g.Spec, &drainInventory{})
	if err != nil || len(got) != want || code != "" {
		t.Fatalf("want %d, got %v, %s, %v", want, got, code, err)
	}
	return got
}

func (f *drainServiceFixture) run(t *testing.T, revision int, preview bool) drainSource {
	t.Helper()
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: revision, Change: "chg_test"})
	app := &r.Container{Image: "api:" + strconv.Itoa(revision)}
	if preview {
		app.Labels = map[string]string{binding.PreviewLabelKey: "true"}
	}
	if err := f.runtime.Run(ctx, f.target, app, resource.Decision{}); err != nil {
		t.Fatal(err)
	}
	src := f.sources(t, 1)[0]
	if src.Revision != revision || src.Change != "chg_test" || src.Server != f.d.server || src.Service != "svc_api" || src.Container == "" {
		t.Fatal(src)
	}
	return src
}

func TestDrainBindingCreate(t *testing.T) {
	f := newDrainService(t)
	src := f.run(t, 1, false)
	if _, err := f.d.matcher(src.drainBinding); err != nil {
		t.Fatal(err)
	}
}

func TestDrainBindingReplace(t *testing.T) {
	f := newDrainService(t)
	old := f.run(t, 1, false)
	next := f.run(t, 2, false)
	if old.Container == next.Container {
		t.Fatal("replacement reused identity")
	}
	if _, err := os.Stat(filepath.Join(f.d.dir, "bindings", old.Container)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old binding retained", err)
	}
}

func TestDrainBindingRollout(t *testing.T) {
	f := newDrainService(t)
	old := f.run(t, 1, false)
	checked := false
	f.runtime.Bind = func(ctx context.Context, target container.Target, id, image string, env map[string]string, created bool) error {
		if err := f.d.bindContainer(ctx, target, id, image, env, created); err != nil {
			return err
		}
		both := f.sources(t, 2)
		versions := map[string]int{}
		for _, src := range both {
			versions[src.Container] = src.Revision
		}
		if versions[old.Container] != 1 || versions[id] != 2 || both[0].Replica == both[1].Replica {
			t.Fatal(both)
		}
		checked = true
		return nil
	}
	f.run(t, 2, false)
	if !checked {
		t.Fatal("no concurrent binding")
	}
}

func TestDrainBindingPreview(t *testing.T) {
	f := newDrainService(t)
	f.target.Scope = "env_preview"
	f.target.Project = docker.Project(f.target.Scope)
	f.target.Name = f.target.Project + "-api-1"
	f.g.Spec.Allow[0].Environment = f.target.Scope
	f.run(t, 1, true)
	f.g.Spec.Allow[0].Environment = "env_shop"
	f.sources(t, 0)
}

func TestDrainBindingAdoptionOnlyAtApply(t *testing.T) {
	f := newDrainService(t)
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	id, err := f.d.docker.CreateContainer(ctx, "legacy_api", &docker.CreateRequest{Config: docker.Config{Image: "api:1"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.d.docker.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	adoption, err := f.runtime.ReadAdoption(ctx, f.target, id)
	if err != nil {
		t.Fatal(err)
	}
	spec := adoption.Spec.(*r.Container)
	decision, err := f.runtime.Adoption(ctx, f.target, id, spec)
	if err != nil {
		t.Fatal(err)
	}
	f.sources(t, 0)
	if err = f.runtime.Adopt(ctx, f.target, id, spec, decision); err != nil {
		t.Fatal(err)
	}
	if f.sources(t, 1)[0].Container != id {
		t.Fatal("wrong adopted container")
	}
	if err = f.runtime.Remove(ctx, f.target); err != nil {
		t.Fatal(err)
	}
	f.sources(t, 0)
	if _, err = f.d.docker.InspectContainer(ctx, id); err != nil {
		t.Fatal("released container removed", err)
	}
}

func TestDrainBindingMove(t *testing.T) {
	before, after := newDrainService(t), newDrainService(t)
	before.run(t, 1, false)
	after.d.server = "srv_two"
	after.g.Spec.Allow[0].Servers = []string{"srv_two"}
	after.run(t, 2, false)
	before.g.Spec.Allow[0].Servers = []string{"srv_two"}
	before.sources(t, 0)
	if err := before.runtime.Remove(t.Context(), before.target); err != nil {
		t.Fatal(err)
	}
	after.sources(t, 1)
}

func TestDrainBindingRemoval(t *testing.T) {
	f := newDrainService(t)
	src := f.run(t, 1, false)
	if err := f.runtime.Remove(t.Context(), f.target); err != nil {
		t.Fatal(err)
	}
	f.sources(t, 0)
	if _, err := os.Stat(filepath.Join(f.d.dir, "bindings", src.Container)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestDrainBindingReusedName(t *testing.T) {
	f := newDrainService(t)
	old := f.run(t, 1, false)
	if err := f.d.docker.RemoveContainer(t.Context(), old.Container, true); err != nil {
		t.Fatal(err)
	}
	_, err := f.d.docker.CreateContainer(t.Context(), f.target.Name, &docker.CreateRequest{Config: docker.Config{Image: "api:1", Labels: map[string]string{docker.LabelProject: f.target.Project, docker.LabelService: f.target.Service}}})
	if err != nil {
		t.Fatal(err)
	}
	got, code, err := f.d.sources(t.Context(), f.g.Spec, &drainInventory{})
	if len(got) != 0 || code != "unbound" || err != nil {
		t.Fatal(got, code, err)
	}
}
