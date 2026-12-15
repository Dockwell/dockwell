// SPDX-License-Identifier: AGPL-3.0-only

package volume_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

func TestPreviewVolumeStorageIdentityImmediateRemovalAndReopenEmpty(t *testing.T) {
	e := dockertest.New(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	kept := &volume.Kept{Path: filepath.Join(t.TempDir(), "deleted-volumes.json")}
	rt := &volume.Docker{Client: e.Client(), Kept: kept, Now: func() time.Time { return now }}
	l := resource.Local{Drivers: resource.NewRegistry(&volume.Driver{Runtime: rt})}

	ref := resource.Ref{Kind: volume.Kind, Scope: env, Name: "db-data"}
	name := "env_01kat4zr6e3v0y5xbkzb5d9q6m_db-data"
	id1 := docker.PreviewStorageIdentity(env, 1, "vol_gen1")
	spec1 := &resourcev1.Volume{StorageIdentity: id1}

	step := plan(t, l, ref, spec1)
	if step.Action != resource.ActionCreate || step.StorageIdentity != id1 {
		t.Fatalf("create step = %+v, want ActionCreate with StorageIdentity %s", step, id1)
	}
	apply(t, l, step, spec1)

	v := e.Volume(name)
	if v == nil || v.Labels[docker.LabelPreviewStorageIdentity] != id1 {
		t.Fatalf("created volume = %+v, want label %s=%s", v, docker.LabelPreviewStorageIdentity, id1)
	}
	if step := plan(t, l, ref, spec1); step.Action != resource.ActionNone {
		t.Fatalf("preview volume drifted immediately: %+v", step)
	}

	// Teardown removes the preview volume immediately (never adds to Kept).
	delSteps, err := l.Plan(t.Context(), []resource.Desired{{Ref: ref, StorageIdentity: id1}})
	if err != nil {
		t.Fatal(err)
	}
	del := delSteps[0]
	if del.Action != resource.ActionDelete || del.StorageIdentity != id1 {
		t.Fatalf("delete step = %+v, want ActionDelete with StorageIdentity %s", del, id1)
	}
	apply(t, l, del, nil)
	if e.Volume(name) != nil {
		t.Fatal("preview volume still exists after teardown; want immediate removal")
	}
	if _, isKept, _ := kept.Since(name); isKept {
		t.Fatal("preview volume was added to the 7-day kept ledger")
	}

	// Interrupted teardown run again: missing volume with storage identity is already removed.
	if err := l.Apply(t.Context(), del, nil); err != nil {
		t.Fatalf("re-running teardown on already-removed preview volume failed: %v", err)
	}

	// Reopening within 7 days (new generation) creates a brand-new empty volume and never restores a kept one.
	now = now.Add(2 * 24 * time.Hour)
	id2 := docker.PreviewStorageIdentity(env, 2, "vol_gen2")
	spec2 := &resourcev1.Volume{StorageIdentity: id2}
	step2 := plan(t, l, ref, spec2)
	if step2.Action != resource.ActionCreate || step2.StorageIdentity != id2 {
		t.Fatalf("reopen step = %+v, want ActionCreate with %s", step2, id2)
	}
	apply(t, l, step2, spec2)
	v2 := e.Volume(name)
	if v2 == nil || v2.Labels[docker.LabelPreviewStorageIdentity] != id2 {
		t.Fatalf("reopened volume = %+v, want label %s=%s", v2, docker.LabelPreviewStorageIdentity, id2)
	}
}

func TestPreviewVolumeRefusesKeptVolumeOnCreate(t *testing.T) {
	e := dockertest.New(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	kept := &volume.Kept{Path: filepath.Join(t.TempDir(), "deleted-volumes.json")}
	rt := &volume.Docker{Client: e.Client(), Kept: kept, Now: func() time.Time { return now }}
	l := resource.Local{Drivers: resource.NewRegistry(&volume.Driver{Runtime: rt})}

	ref := resource.Ref{Kind: volume.Kind, Scope: env, Name: "db-data"}
	plain := &resourcev1.Volume{}
	apply(t, l, plan(t, l, ref, plain), plain)
	apply(t, l, plan(t, l, ref, nil), nil) // regular delete -> kept for 7 days

	id1 := docker.PreviewStorageIdentity(env, 1, "vol_gen1")
	spec := &resourcev1.Volume{StorageIdentity: id1}
	step := plan(t, l, ref, spec)
	err := l.Apply(t.Context(), step, spec)
	if err == nil || !strings.Contains(err.Error(), "already kept") {
		t.Fatalf("creating preview volume over kept volume = %v, want refusal", err)
	}
}

func TestPreviewVolumeReplacedOutOfBandRefusedOnTeardown(t *testing.T) {
	e := dockertest.New(t)
	rt := &volume.Docker{Client: e.Client(), Kept: &volume.Kept{Path: filepath.Join(t.TempDir(), "kept.json")}}
	l := resource.Local{Drivers: resource.NewRegistry(&volume.Driver{Runtime: rt})}

	ref := resource.Ref{Kind: volume.Kind, Scope: env, Name: "db-data"}
	name := "env_01kat4zr6e3v0y5xbkzb5d9q6m_db-data"
	id1 := docker.PreviewStorageIdentity(env, 1, "vol_gen1")
	spec := &resourcev1.Volume{StorageIdentity: id1}
	apply(t, l, plan(t, l, ref, spec), spec)

	// Simulate out-of-band replacement with a different (or missing) storage identity label.
	if err := e.Client().RemoveVolume(t.Context(), name); err != nil {
		t.Fatal(err)
	}
	e.AddVolume(docker.Volume{
		Name:   name,
		Driver: "local",
		Labels: map[string]string{
			docker.LabelProject:                "env_01kat4zr6e3v0y5xbkzb5d9q6m",
			docker.LabelVolume:                 "db-data",
			docker.LabelPreviewStorageIdentity: "other-env:9:vol_other",
		},
	})

	delStep := resource.Step{
		Ref: ref,
		Decision: resource.Decision{
			Action:          resource.ActionDelete,
			StorageIdentity: id1,
		},
	}
	err := l.Apply(t.Context(), delStep, nil)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("teardown of out-of-band replaced volume = %v, want mismatch refusal", err)
	}
	if e.Volume(name) == nil {
		t.Fatal("mismatched volume was removed despite identity mismatch")
	}
}

func TestPreviewVolumeMountedByContainerRefusedOnTeardown(t *testing.T) {
	e := dockertest.New(t)
	rt := &volume.Docker{Client: e.Client(), Kept: &volume.Kept{Path: filepath.Join(t.TempDir(), "kept.json")}}
	l := resource.Local{Drivers: resource.NewRegistry(&volume.Driver{Runtime: rt})}

	ref := resource.Ref{Kind: volume.Kind, Scope: env, Name: "db-data"}
	name := "env_01kat4zr6e3v0y5xbkzb5d9q6m_db-data"
	id1 := docker.PreviewStorageIdentity(env, 1, "vol_gen1")
	spec := &resourcev1.Volume{StorageIdentity: id1}
	apply(t, l, plan(t, l, ref, spec), spec)

	// Attach a stopped container mounting this volume.
	e.AddContainer(docker.Container{
		Name:   "/stray-stopped-container",
		State:  docker.State{Status: "exited", Running: false},
		Mounts: []docker.MountPoint{{Type: "volume", Name: name, Destination: "/data"}},
	})

	delStep := resource.Step{
		Ref: ref,
		Decision: resource.Decision{
			Action:          resource.ActionDelete,
			StorageIdentity: id1,
		},
	}
	err := l.Apply(t.Context(), delStep, nil)
	if err == nil || !strings.Contains(err.Error(), "still mount") {
		t.Fatalf("teardown of mounted preview volume = %v, want refusal", err)
	}
	if e.Volume(name) == nil {
		t.Fatal("mounted preview volume was removed while container still mounted it")
	}
}
