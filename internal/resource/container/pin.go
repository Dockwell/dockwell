// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"context"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

// A database's pinned address (ADR 0134): recording the address it has now on
// its environment's bridge, or taking the pin off, makes it again for nothing.
// A container whose endpoint there holds the pinned address reads as pinned
// already, whether it was made with the pin or not; one that came back at
// another address, where another container holds the pinned one, keeps running,
// and its port paths admit nothing until a redeploy pins a free address. Only
// where the pinned address is free is it made again there.

// pinHolder is a Runtime that can say what address the container at t holds on
// its environment's bridge now, and whether another container holds addr there.
type pinHolder interface {
	MeshAddress(ctx context.Context, t Target, addr string) (held string, takenByOther bool, err error)
}

// pinOnly says every change is of the pinned address.
func pinOnly(changes []resource.Change) bool {
	for _, c := range changes {
		if c.Path != "postgres_primary_address" {
			return false
		}
	}
	return len(changes) > 0
}

// keepsPin says a step that changes only the pinned address takes none: the pin
// goes, or the container holds it already, or another container does.
func keepsPin(ctx context.Context, rt Runtime, t Target, want string) bool {
	h, ok := rt.(pinHolder)
	if !ok {
		return false
	}
	if want == "" {
		return true
	}
	held, taken, err := h.MeshAddress(ctx, t, want)
	return err == nil && (held == want || taken)
}

// MeshAddress is what the container at t holds on its environment's bridge, and
// whether another container there holds addr.
func (d *Docker) MeshAddress(ctx context.Context, t Target, addr string) (string, bool, error) {
	c, err := d.current(ctx, t)
	if err != nil || c == nil {
		return "", false, err
	}
	return d.meshAddressOf(ctx, c, addr)
}

// heldPin reads back the pin a container's spec asks for where the pin changes
// nothing that runs, as its judgement does: the spec takes the pin off, or the
// container holds the pinned address on its environment's bridge, or another
// container there does. A rollout then keeps it, as the step took nothing.
func (d *Docker) heldPin(ctx context.Context, c *docker.Container, got, spec *resourcev1.Container) error {
	want := spec.GetPostgresPrimaryAddress()
	switch {
	case got.GetPostgresPrimaryAddress() == want:
		return nil
	case want == "":
		got.PostgresPrimaryAddress = ""
		return nil
	}
	held, taken, err := d.meshAddressOf(ctx, c, want)
	if err == nil && (held == want || taken) {
		got.PostgresPrimaryAddress = want
	}
	return err
}

// meshAddressOf is MeshAddress for a container read already.
func (d *Docker) meshAddressOf(ctx context.Context, c *docker.Container, addr string) (string, bool, error) {
	bridge := c.Config.Labels[docker.LabelMeshDefault]
	ep := c.NetworkSettings.Networks[bridge]
	if ep == nil {
		return "", false, nil
	}
	if ep.IPAddress == addr || addr == "" || ep.NetworkID == "" {
		return ep.IPAddress, false, nil
	}
	n, err := d.Client.InspectNetwork(ctx, ep.NetworkID)
	if err != nil {
		return ep.IPAddress, false, err
	}
	for id, other := range n.Containers {
		if id != c.ID && strings.Split(other.IPv4Address, "/")[0] == addr {
			return ep.IPAddress, true, nil
		}
	}
	return ep.IPAddress, false, nil
}
