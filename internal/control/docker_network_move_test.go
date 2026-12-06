// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/store"
)

// leasedMesh stands in for the private network of a server whose bridge holds its
// fleet range: it says what it was asked to check and move, and moves nothing.
type leasedMesh struct {
	mu             sync.Mutex
	checked, moved []*v1.DockerNetworkMove
	refuse         error
}

func (*leasedMesh) Restore(context.Context) error                     { return nil }
func (*leasedMesh) Apply(context.Context, *agentv1.MeshDesired) error { return nil }
func (*leasedMesh) Report(context.Context) *agentv1.MeshReport        { return &agentv1.MeshReport{} }
func (*leasedMesh) Forget(context.Context) error                      { return nil }

func (l *leasedMesh) CheckFleetRangeMove(_ context.Context, move *v1.DockerNetworkMove) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.checked = append(l.checked, proto.CloneOf(move))
	return l.refuse
}

func (l *leasedMesh) MoveOutOfFleetRange(_ context.Context, move *v1.DockerNetworkMove) (netip.Prefix, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.moved = append(l.moved, proto.CloneOf(move))
	return netip.MustParsePrefix("10.112.0.0/26"), nil
}

func (l *leasedMesh) asked() (checked, moved []*v1.DockerNetworkMove) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.checked, l.moved
}

// The plan a range conflict offers moves the bridge out of the fleet range with
// what's on it, as the network's detail lists it; it's reviewed and applied with a
// passkey, and the agent checks the network again as it plans and as it moves it
// (#1060).
func TestABridgeInTheFleetRangeMovesByAReviewedPlan(t *testing.T) {
	t.Parallel()
	f := storageControl(t, store.SQLite, nil, "")
	lease := &leasedMesh{}
	f.server.stop()
	f.server.mesh = lease
	f.server.connect(t, f.full)
	const name, subnet = "dockwell-mesh-env_01jshop", "10.112.15.192/26"
	f.engine.AddNetwork(docker.Network{
		Name: name, Driver: "bridge", Scope: "local",
		Labels: map[string]string{docker.LabelMeshScope: "env_01JSHOP", docker.LabelMeshSubnet: subnet},
		IPAM:   docker.IPAM{Config: []docker.IPAMConfig{{Subnet: subnet}}},
	})
	held := f.engine.Network(name)
	web := f.engine.AddContainer(docker.Container{
		Name: "/env_01jshop-web-1", Config: docker.Config{Image: "busybox:1.37"},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{name: {Aliases: []string{"web"}}}},
	})
	plan := func() (*v1.Change, error) {
		got, err := f.api.PlanDockerMaintenance(t.Context(), connect.NewRequest(&v1.PlanDockerMaintenanceRequest{
			Operation: &v1.PlanDockerMaintenanceRequest_NetworkMove{NetworkMove: &v1.DockerNetworkMoveSelection{
				Network: &v1.DockerObjectKey{ServerId: f.server.id.ServerID, Kind: v1.DockerObjectKind_DOCKER_OBJECT_KIND_NETWORK, EngineId: held.ID},
			}},
		}))
		if err != nil {
			return nil, err
		}
		return got.Msg.GetChange(), nil
	}
	change, err := plan()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(change.GetSummary(), "Move network "+name+" out of the fleet range") {
		t.Errorf("the change says %q", change.GetSummary())
	}
	var move *v1.DockerNetworkMove
	for _, r := range change.GetPlan().GetResources() {
		if m := r.GetDockerMaintenance().GetNetworkMove(); m != nil {
			move = m
		}
	}
	if move.GetEngineId() != held.ID || move.GetName() != name || move.GetSubnet() != subnet || move.GetRemove() ||
		len(move.GetContainers()) != 1 || move.GetContainers()[0].GetContainerId() != web.ID || move.GetContainers()[0].GetName() != "env_01jshop-web-1" ||
		!move.GetContainers()[0].GetRestarts() {
		t.Fatalf("the plan moves %v", move)
	}
	if checked, _ := lease.asked(); len(checked) != 1 || checked[0].GetEngineId() != held.ID {
		t.Fatalf("the agent checked %v as it planned", checked)
	}
	f.applyLifecycleWithPasskey(t, change)
	checked, moved := lease.asked()
	if len(moved) != 1 || !proto.Equal(moved[0], move) || len(checked) < 2 {
		t.Fatalf("the agent moved %v after checking %v", moved, checked)
	}

	// A network the agent no longer finds as reviewed is refused as it plans, in
	// its words.
	lease.refuse = errors.New("what's on network " + name + " changed since the plan was made. Review the move again")
	if _, err := plan(); err == nil || !strings.Contains(err.Error(), "changed since the plan was made") {
		t.Errorf("a changed network planned: %v", err)
	}

	// A container that keeps restarting refuses the plan by name, before a passkey
	// is asked for (#1060's review, M1).
	lease.refuse = nil
	f.engine.SetRestarting("env_01jshop-web-1", 1)
	if _, err := plan(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "env_01jshop-web-1 keeps restarting") {
		t.Errorf("a restarting container planned: %v", err)
	}
}

// An agent that can't move a network out of the fleet range is told to update
// before anything is planned.
func TestAnOlderAgentIsAskedToUpdateBeforeANetworkMove(t *testing.T) {
	t.Parallel()
	f := storageControl(t, store.SQLite, nil, "")
	f.engine.AddNetwork(docker.Network{Name: "dockwell-mesh-env_01jshop", Driver: "bridge", IPAM: docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.112.15.192/26"}}}})
	_, err := f.api.PlanDockerMaintenance(t.Context(), connect.NewRequest(&v1.PlanDockerMaintenanceRequest{
		Operation: &v1.PlanDockerMaintenanceRequest_NetworkMove{NetworkMove: &v1.DockerNetworkMoveSelection{
			Network: &v1.DockerObjectKey{ServerId: f.server.id.ServerID, EngineId: f.engine.Network("dockwell-mesh-env_01jshop").ID},
		}},
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "too old to move a network out of the fleet range") {
		t.Errorf("an older agent planned a move: %v", err)
	}
}
