// SPDX-License-Identifier: AGPL-3.0-only

package container_test

import (
	"path/filepath"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// An image declaring VOLUME gets no anonymous volume in a preview:
// - when the planner mounts a named preview volume at that path, it starts cleanly with no anonymous volume;
// - when an image VOLUME is uncovered, the agent refuses to start the container and cleans it up.
func TestPreviewImageVolumeGetsNoAnonymousVolume(t *testing.T) {
	ctx := t.Context()
	const img = "postgres:17"

	t.Run("covered by named preview volume starts cleanly with zero anonymous volumes", func(t *testing.T) {
		e := dockertest.New(t)
		e.Registry[img] = dockertest.Image{
			Config:  docker.Config{Cmd: []string{"postgres"}},
			Volumes: []string{"/var/lib/postgresql/data"},
		}
		e.AddVolume(docker.Volume{Name: "env_prv1_img-db-1", Driver: "local"})
		d := &container.Driver{Runtime: &container.Docker{Client: e.Client()}}
		ref := resource.Ref{Kind: container.Kind, Scope: "env_prv1", Name: "db"}
		spec := &resourcev1.Container{
			Image:  img,
			Labels: map[string]string{binding.PreviewLabelKey: "true"},
			Mounts: []*resourcev1.Mount{{
				Source: &resourcev1.Mount_Volume{Volume: "img-db-1"},
				Target: "/var/lib/postgresql/data",
			}},
		}
		target := container.Target{Name: "env_prv1-db", Project: "env_prv1", Service: "db", Scoped: true}
		if err := d.ApplyAt(ctx, target, resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionCreate}}, spec); err != nil {
			t.Fatalf("preview container with named preview volume failed: %v", err)
		}
		c := e.Container("env_prv1-db-1")
		if c == nil || !c.State.Running {
			t.Fatalf("container not running: %+v", c)
		}
		if len(c.Mounts) != 1 || c.Mounts[0].Name != "env_prv1_img-db-1" || c.Mounts[0].Destination != "/var/lib/postgresql/data" {
			t.Fatalf("mounts = %+v, want only named preview volume env_prv1_img-db-1", c.Mounts)
		}
	})

	t.Run("uncovered image VOLUME refused before start and removed", func(t *testing.T) {
		e := dockertest.New(t)
		e.Registry[img] = dockertest.Image{
			Config:  docker.Config{Cmd: []string{"postgres"}},
			Volumes: []string{"/var/lib/postgresql/data"},
		}
		d := &container.Driver{Runtime: &container.Docker{Client: e.Client()}}
		ref := resource.Ref{Kind: container.Kind, Scope: "env_prv1", Name: "db"}
		spec := &resourcev1.Container{
			Image:  img,
			Labels: map[string]string{binding.PreviewLabelKey: "true"},
		}
		target := container.Target{Name: "env_prv1-db", Project: "env_prv1", Service: "db", Scoped: true}
		err := d.ApplyAt(ctx, target, resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionCreate}}, spec)
		if err == nil || !strings.Contains(err.Error(), "unexpected mount") {
			t.Fatalf("preview container with uncovered image VOLUME = %v, want unexpected mount refusal", err)
		}
		if c := e.Container("env_prv1-db-1"); c != nil {
			t.Fatalf("refused preview container was left behind: %+v", c)
		}
	})
}

// Replacing a preview container builds from the planned mount list alone: it never
// carries over anonymous volumes from the old container or restores kept volumes,
// and removing or replacing a preview container never records image volumes in Kept.
func TestPreviewReplacedContainerKeepsNoOldMounts(t *testing.T) {
	ctx := t.Context()
	e := dockertest.New(t)
	e.Registry["app:v2"] = dockertest.Image{Config: docker.Config{Cmd: []string{"app"}}}
	kept := &volume.Kept{Path: filepath.Join(t.TempDir(), "kept.json")}
	anonVol := strings.Repeat("b", 64)
	e.AddVolume(docker.Volume{Name: anonVol, Driver: "local"})
	e.AddVolume(docker.Volume{Name: "env_prv1_data", Driver: "local"})

	// Existing preview container with a stray anonymous mount.
	e.AddContainer(docker.Container{
		Name:  "/env_prv1-web-1",
		Image: "app:v1",
		State: docker.State{Status: "running", Running: true},
		Config: docker.Config{
			Image: "app:v1",
			Labels: map[string]string{
				docker.LabelProject:     "env_prv1",
				docker.LabelService:     "web",
				docker.LabelNumber:      "1",
				binding.PreviewLabelKey: "true",
			},
		},
		Mounts: []docker.MountPoint{
			{Type: "volume", Name: anonVol, Destination: "/old-anon"},
			{Type: "volume", Name: "env_prv1_data", Destination: "/data"},
		},
	})

	drv := &container.Docker{Client: e.Client(), Deleted: kept}
	d := &container.Driver{Runtime: drv}
	ref := resource.Ref{Kind: container.Kind, Scope: "env_prv1", Name: "web"}
	spec := &resourcev1.Container{
		Image:  "app:v2",
		Labels: map[string]string{binding.PreviewLabelKey: "true"},
		Mounts: []*resourcev1.Mount{{
			Source: &resourcev1.Mount_Volume{Volume: "data"},
			Target: "/data",
		}},
	}
	target := container.Target{Name: "env_prv1-web", Project: "env_prv1", Service: "web", Scoped: true}
	if err := d.ApplyAt(ctx, target, resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionReplace}}, spec); err != nil {
		t.Fatalf("replace preview container failed: %v", err)
	}

	c := e.Container("env_prv1-web-1")
	if c == nil || !c.State.Running {
		t.Fatalf("replaced preview container not running: %+v", c)
	}
	if len(c.Mounts) != 1 || c.Mounts[0].Name != "env_prv1_data" || c.Mounts[0].Destination != "/data" {
		t.Fatalf("replaced preview container mounts = %+v, want only planned /data mount", c.Mounts)
	}
	if has, err := kept.Has(anonVol); err != nil || has {
		t.Fatalf("preview container replace persisted old anonymous volume in kept ledger: has=%t err=%v", has, err)
	}
}

// L6: PreviewLabelKey and PreviewImageVolumesLabelKey sit under docker.OwnPrefix
// so standalone container specs cannot spoof them.
func TestStandaloneContainerCannotSpoofPreviewLabels(t *testing.T) {
	if !strings.HasPrefix(binding.PreviewLabelKey, docker.OwnPrefix) {
		t.Fatalf("PreviewLabelKey = %q, want prefix %q", binding.PreviewLabelKey, docker.OwnPrefix)
	}
	if !strings.HasPrefix(binding.PreviewImageVolumesLabelKey, docker.OwnPrefix) {
		t.Fatalf("PreviewImageVolumesLabelKey = %q, want prefix %q", binding.PreviewImageVolumesLabelKey, docker.OwnPrefix)
	}
	d := &container.Driver{}
	for _, key := range []string{binding.PreviewLabelKey, binding.PreviewImageVolumesLabelKey} {
		err := d.Validate(&resourcev1.Container{
			Image:  "nginx:1.27",
			Labels: map[string]string{key: "true"},
		})
		if err == nil {
			t.Errorf("Validate allowed standalone container with spoofed label %s", key)
		}
	}
}
