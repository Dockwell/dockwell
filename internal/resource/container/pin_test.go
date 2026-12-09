// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"context"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

// pinRuntime holds one address on its bridge, and says whether another container
// holds the pinned one.
type pinRuntime struct {
	held  string
	taken bool
}

func (pinRuntime) Inspect(context.Context, Target) (*resourcev1.Container, error) { return nil, nil }

func (pinRuntime) Run(context.Context, Target, *resourcev1.Container, resource.Decision) error {
	return nil
}

func (pinRuntime) Update(context.Context, Target, *resourcev1.Container, resource.Decision) error {
	return nil
}
func (pinRuntime) Remove(context.Context, Target) error  { return nil }
func (pinRuntime) Healthy(context.Context, Target) error { return nil }
func (r pinRuntime) MeshAddress(context.Context, Target, string) (string, bool, error) {
	return r.held, r.taken, nil
}

func TestPinningTheAddressItHoldsRestartsNothing(t *testing.T) {
	actual := &resourcev1.Container{Image: "postgres:17"}
	pinned := proto.CloneOf(actual)
	pinned.PostgresPrimaryAddress = "10.112.16.10"
	judge := func(rt Runtime, from, to *resourcev1.Container) resource.Action {
		t.Helper()
		d := &Driver{Runtime: rt}
		dec, err := d.JudgeAt(t.Context(), Target{}, from, to, resource.Diff(from, to))
		if err != nil {
			t.Fatal(err)
		}
		return dec.Action
	}
	if got := judge(pinRuntime{held: "10.112.16.10"}, actual, pinned); got != resource.ActionNone {
		t.Fatalf("pinning the address the database holds took %v", got)
	}
	if got := judge(pinRuntime{held: "10.112.16.10"}, pinned, actual); got != resource.ActionNone {
		t.Fatalf("taking the pin off took %v", got)
	}
	if got := judge(pinRuntime{held: "10.112.16.12", taken: true}, actual, pinned); got != resource.ActionNone {
		t.Fatalf("a database at another address, with its pinned one taken, was made again: %v", got)
	}
	if got := judge(pinRuntime{held: "10.112.16.12"}, actual, pinned); got != resource.ActionReplace {
		t.Fatalf("a database at another address, with its pinned one free, wasn't made again there: %v", got)
	}
	other := proto.CloneOf(pinned)
	other.Image = "postgres:18"
	if got := judge(pinRuntime{held: "10.112.16.10"}, actual, other); got != resource.ActionReplace {
		t.Fatalf("a new image beside the pin took %v", got)
	}
}

// A rollout reads a container back as its judgement does: one that holds the
// pinned address on its environment's bridge meets a spec that pins it, label or
// not, and taking the pin off changes nothing it reads back, so the settle after
// a step that took nothing keeps it.
func TestARolloutKeepsADatabaseThatHoldsItsPin(t *testing.T) {
	c := &docker.Container{
		Config:          docker.Config{Labels: map[string]string{docker.LabelMeshDefault: "dockwell-mesh-env_data"}},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{"dockwell-mesh-env_data": {IPAddress: "10.112.16.10"}}},
	}
	read := func(had, want string) string {
		t.Helper()
		got := &resourcev1.Container{PostgresPrimaryAddress: had}
		if err := (&Docker{}).heldPin(t.Context(), c, got, &resourcev1.Container{PostgresPrimaryAddress: want}); err != nil {
			t.Fatal(err)
		}
		return got.GetPostgresPrimaryAddress()
	}
	if got := read("", "10.112.16.10"); got != "10.112.16.10" {
		t.Fatalf("a database at its pinned address reads back pinned at %q", got)
	}
	if got := read("10.112.16.10", ""); got != "" {
		t.Fatalf("with the pin taken off, it reads back pinned at %q", got)
	}
	if got := read("", "10.112.16.11"); got != "" {
		t.Fatalf("a database at another address reads back pinned at %q", got)
	}
}
