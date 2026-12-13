// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

func TestRestoreWebStartTimeAfterClockJump(t *testing.T) {
	ctx := t.Context()
	engine := dockertest.New(t)
	s := &stand{docker: engine.Client(), project: "chaos"}
	engine.AddLocalImage("nginx:clock-test", dockertest.Image{})
	engine.SetClockAhead(2 * time.Hour)
	id, err := s.docker.CreateContainer(ctx, "web", &docker.CreateRequest{Config: docker.Config{
		Image:  "nginx:clock-test",
		Labels: map[string]string{docker.LabelProject: s.project, docker.LabelService: "web"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.docker.StartContainer(ctx, id); err != nil {
		t.Fatal(err)
	}
	engine.SetClockAhead(0)
	before, err := s.one(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if !before.Started.After(time.Now()) {
		t.Fatalf("expected a start in the future, got %s", before.Started)
	}
	if err := restoreWebStartTime(ctx, s); err != nil {
		t.Fatal(err)
	}
	after, err := s.one(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != id || !after.Running || after.Started.IsZero() || after.Started.After(time.Now()) {
		t.Fatalf("web must run in the same container with a valid start time, got %+v", after)
	}
	if err := restoreWebStartTime(ctx, s); err != nil {
		t.Fatal(err)
	}
	unchanged, err := s.one(ctx, "web")
	if err != nil {
		t.Fatal(err)
	}
	if !unchanged.Started.Equal(after.Started) {
		t.Fatalf("web already had a valid start time, but it changed from %s to %s", after.Started, unchanged.Started)
	}
}
