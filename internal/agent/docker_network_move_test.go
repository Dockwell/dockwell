// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
)

// movingMesh is a private network that moves whatever it's asked to, and counts it.
type movingMesh struct{ checked, moved int }

func (*movingMesh) Restore(context.Context) error                     { return nil }
func (*movingMesh) Apply(context.Context, *agentv1.MeshDesired) error { return nil }
func (*movingMesh) Report(context.Context) *agentv1.MeshReport        { return nil }
func (*movingMesh) Forget(context.Context) error                      { return nil }
func (m *movingMesh) CheckFleetRangeMove(context.Context, *v1.DockerNetworkMove) error {
	m.checked++
	return nil
}

func (m *movingMesh) MoveOutOfFleetRange(context.Context, *v1.DockerNetworkMove) (netip.Prefix, error) {
	m.moved++
	return netip.MustParsePrefix("10.112.0.0/26"), nil
}

// A network move runs only as reviewed for this server, on an agent whose private
// network can move it; anything else is refused before the network is read, and an
// agent without one says to update (#1060).
func TestANetworkMoveRunsOnlyAsReviewed(t *testing.T) {
	mesh := &movingMesh{}
	c := &calls{cfg: Config{Mesh: mesh, Docker: dockertest.New(t).Client(), Identity: &enroll.Identity{ServerID: externalHost.Scope}}}
	ctr := strings.Repeat("c", 64)
	good := func() *v1.DockerMaintenance {
		return &v1.DockerMaintenance{ChangeId: id.New(id.Change), NetworkMove: &v1.DockerNetworkMove{
			EngineId: strings.Repeat("a", 64), Name: "dockwell-mesh-env_01jshop", Subnet: "10.112.15.192/26",
			Containers: []*v1.DockerNetworkMoveContainer{{ContainerId: ctr, Name: "web"}},
		}}
	}
	if !movesFleetRangeNetworks(&c.cfg) {
		t.Fatal("an agent with a private network that moves networks didn't say so")
	}
	if step, err := c.planNetworkMove(t.Context(), externalHost, good()); err != nil || step.DockerMaintenance.GetNetworkMove() == nil || step.Destroys {
		t.Fatalf("a reviewed move planned as %+v, %v", step, err)
	}
	if err := c.runNetworkMove(t.Context(), externalHost, good()); err != nil || mesh.moved != 1 || mesh.checked != 2 {
		t.Fatalf("a reviewed move ran with %v, checked %d, moved %d", err, mesh.checked, mesh.moved)
	}
	for name, change := range map[string]func(*v1.DockerMaintenance){
		"another server":     func(*v1.DockerMaintenance) {},
		"a short network ID": func(m *v1.DockerMaintenance) { m.NetworkMove.EngineId = "abc" },
		"a container twice": func(m *v1.DockerMaintenance) {
			m.NetworkMove.Containers = append(m.NetworkMove.Containers, m.NetworkMove.Containers[0])
		},
		"a removal with users": func(m *v1.DockerMaintenance) { m.NetworkMove.Remove = true },
		"cleanup beside it":    func(m *v1.DockerMaintenance) { m.Targets = []*v1.DockerCleanupTarget{{}} },
		"an old change":        func(m *v1.DockerMaintenance) { m.ChangeId = id.At(id.Change, time.Now().Add(-31*24*time.Hour), "old") },
		"a short container ID": func(m *v1.DockerMaintenance) { m.NetworkMove.Containers[0].ContainerId = "web" },
	} {
		plan := good()
		change(plan)
		ref := externalHost
		if name == "another server" {
			ref.Scope = "srv_other"
		}
		if err := c.runNetworkMove(t.Context(), ref, plan); err == nil || !strings.Contains(err.Error(), "could not verify the reviewed network move") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if mesh.moved != 1 {
		t.Errorf("a refused move moved: %d", mesh.moved)
	}
	older := &calls{cfg: Config{Docker: docker.New("/nowhere"), Identity: c.cfg.Identity}}
	if movesFleetRangeNetworks(&older.cfg) {
		t.Error("an agent without a private network said it moves networks")
	}
	if err := older.runNetworkMove(t.Context(), externalHost, good()); err == nil || !strings.Contains(err.Error(), "Update the agent") {
		t.Errorf("an agent without a private network said %v", err)
	}
}
