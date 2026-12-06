// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// leasedStand is a server on the private network whose environment bridge holds
// its fleet range from an older lease, with what a move does to the firewall
// counted rather than done.
type leasedStand struct {
	engine  *dockertest.Engine
	m       *Manager
	name    string
	held    netip.Prefix
	changed []*docker.NetworkCreate
}

func newLeasedStand(t *testing.T, name string) *leasedStand {
	t.Helper()
	_, block := fleet.Server(netip.MustParsePrefix(fleet.DefaultOverlay), netip.MustParsePrefix(fleet.DefaultPool), 1)
	s := &leasedStand{engine: dockertest.New(t), name: name, held: fleet.FleetRange(block)}
	s.m = &Manager{
		Dir: t.TempDir(), Docker: s.engine.Client(), running: true,
		desired: &agentv1.MeshDesired{ContainerBlock: block.String()},
	}
	s.m.bridgesChanged = func(_ context.Context, req *docker.NetworkCreate) error {
		s.changed = append(s.changed, req)
		return nil
	}
	t.Cleanup(s.m.Docker.Close)
	s.engine.AddNetwork(docker.Network{
		Name: name, Driver: "bridge", Scope: "local",
		Labels: map[string]string{
			docker.LabelMeshScope: "env_01JSHOP", docker.LabelMeshSubnet: s.held.String(),
			docker.LabelProject: "env_01jshop",
		},
		Options: map[string]string{"com.docker.network.driver.mtu": "1380"},
		IPAM:    docker.IPAM{Config: []docker.IPAMConfig{{Subnet: s.held.String()}}},
	})
	s.m.mu.Lock()
	if err := s.m.setLease(name, s.held.String()); err != nil {
		t.Fatal(err)
	}
	s.m.mu.Unlock()
	return s
}

// on puts a running container on the stand's bridge, answering to aliases there.
func (s *leasedStand) on(name string, ep docker.EndpointSettings) *docker.Container {
	return s.engine.AddContainer(docker.Container{
		Name: "/" + name, Config: docker.Config{Labels: map[string]string{docker.LabelProject: "env_01jshop"}},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{s.name: &ep}},
	})
}

// move is the plan's move of the stand's bridge as it is now.
func (s *leasedStand) move(remove bool, containers ...*docker.Container) *dockwellv1.DockerNetworkMove {
	n := s.engine.Network(s.name)
	out := &dockwellv1.DockerNetworkMove{EngineId: n.ID, Name: s.name, Subnet: s.held.String(), Remove: remove}
	for _, c := range containers {
		out.Containers = append(out.Containers, &dockwellv1.DockerNetworkMoveContainer{
			ContainerId: c.ID, Name: strings.TrimPrefix(c.Name, "/"), Restarts: c.State.Running && !c.State.Paused,
		})
	}
	return out
}

func (s *leasedStand) lease(t *testing.T) string {
	t.Helper()
	raw, err := s.m.readFile(allocationFile)
	if err != nil {
		t.Fatal(err)
	}
	var leases map[string]string
	if err := json.Unmarshal(raw, &leases); err != nil {
		t.Fatal(err)
	}
	return leases[s.name]
}

// A bridge the private network leased in the fleet range moves to a free subnet
// outside it with its name, labels and options, and what was on it goes back on
// with the names it answered to, still running (#1060).
func TestABridgeInTheFleetRangeMovesOutWithWhatsOnIt(t *testing.T) {
	s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
	web := s.on("env_01jshop-web-1", docker.EndpointSettings{Aliases: []string{"web", "env_01jshop-web-1"}})
	// A stopped one names the network in its settings, and has to start on it later.
	jobs := s.engine.AddContainer(docker.Container{
		Name: "/env_01jshop-jobs-1", State: docker.State{Status: "exited"},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{s.name: {Aliases: []string{"jobs"}}}},
	})
	before := s.engine.Network(s.name)
	if err := s.m.CheckFleetRangeMove(t.Context(), s.move(false, web)); err == nil || !strings.Contains(err.Error(), "changed since") {
		t.Errorf("a plan that left out the stopped container passed: %v", err)
	}
	move := s.move(false, web, jobs)
	if err := s.m.CheckFleetRangeMove(t.Context(), move); err != nil {
		t.Fatalf("a plan's check refused the move: %v", err)
	}
	next, err := s.m.MoveOutOfFleetRange(t.Context(), move)
	if err != nil {
		t.Fatal(err)
	}
	if !next.IsValid() || next.Overlaps(s.held) || next.Bits() != fleet.NetworkBits {
		t.Fatalf("it moved to %v, in or beside the fleet range %v", next, s.held)
	}
	after := s.engine.Network(s.name)
	if after == nil || after.ID == before.ID || len(after.IPAM.Config) != 1 || after.IPAM.Config[0].Subnet != next.String() {
		t.Fatalf("the bridge is now %+v", after)
	}
	if after.Labels[docker.LabelMeshSubnet] != next.String() || after.Labels[docker.LabelMeshScope] != "env_01JSHOP" ||
		after.Labels[docker.LabelProject] != "env_01jshop" || after.Options["com.docker.network.bridge.trusted_host_interfaces"] != fleet.Interface {
		t.Errorf("it lost its labels or options: %v %v", after.Labels, after.Options)
	}
	if s.lease(t) != next.String() {
		t.Errorf("its lease is %q, want %v", s.lease(t), next)
	}
	ctr, err := s.m.Docker.InspectContainer(t.Context(), web.ID)
	if err != nil {
		t.Fatal(err)
	}
	ep := ctr.NetworkSettings.Networks[s.name]
	if !ctr.State.Running || ep == nil || ep.NetworkID != after.ID || !slices.Equal(ep.Aliases, []string{"web"}) {
		t.Errorf("web came back as %+v on %+v", ctr.State, ep)
	}
	stopped, err := s.m.Docker.InspectContainer(t.Context(), jobs.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ep := stopped.NetworkSettings.Networks[s.name]; stopped.State.Running || ep == nil || !slices.Equal(ep.Aliases, []string{"jobs"}) {
		t.Errorf("the stopped container came back as %+v on %+v", stopped.State, ep)
	}
	if len(s.changed) != 1 || s.changed[0].Name != s.name {
		t.Errorf("the firewall heard of %v", s.changed)
	}
	// The move it was is done: its network is gone, so it can't run again.
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err == nil || !strings.Contains(err.Error(), "is gone") {
		t.Errorf("the same move ran again: %v", err)
	}
}

// An environment bridge nothing uses goes, with its lease; DefaultBridge makes it
// again outside the range when an app needs it.
func TestAnUnusedEnvironmentBridgeInTheFleetRangeGoes(t *testing.T) {
	s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
	next, err := s.m.MoveOutOfFleetRange(t.Context(), s.move(true))
	if err != nil || next.IsValid() {
		t.Fatalf("the removal gave %v, %v", next, err)
	}
	if s.engine.Network(s.name) != nil || s.lease(t) != "" || len(s.changed) != 1 || s.changed[0] != nil {
		t.Errorf("the bridge or its lease stayed, or the firewall heard %v", s.changed)
	}
}

// A move refuses, before it changes anything, what isn't as the plan saw it or
// can't move: other containers since, one with a fixed address there, a service
// move holding an address there, an app's own network asked to go, and a bridge
// outside the range.
func TestAFleetRangeMoveRefusesWhatChanged(t *testing.T) {
	t.Run("a container joined since", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		web := s.on("env_01jshop-web-1", docker.EndpointSettings{})
		move := s.move(false, web)
		s.on("env_01jshop-api-1", docker.EndpointSettings{})
		refused(t, s, move, "changed since the plan was made")
	})
	t.Run("a fixed address", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		ip := s.held.Addr().Next().Next().String()
		db := s.on("env_01jshop-db-1", docker.EndpointSettings{IPAMConfig: &docker.EndpointIPAM{IPv4Address: ip}})
		refused(t, s, s.move(false, db), "keeps a fixed address on network dockwell-mesh-env_01jshop")
	})
	t.Run("a service move's address", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		s.m.endpoints = map[string]endpointReservation{s.held.Addr().Next().String(): {service: "env_01jshop/db", until: time.Now().Add(time.Hour)}}
		refused(t, s, s.move(false), "a service move holds an address")
	})
	t.Run("an app's own network asked to go", func(t *testing.T) {
		s := newLeasedStand(t, "env_01jshop_backend")
		refused(t, s, s.move(true), "moves rather than goes")
	})
	t.Run("a bridge outside the range", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		move := s.move(false)
		move.Subnet = "10.112.0.0/26"
		refused(t, s, move, "no longer holds this server's fleet range")
	})
	t.Run("a server off the private network", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		s.m.running = false
		refused(t, s, s.move(false), "isn't on the private network")
	})
}

// refused checks that move is refused with words that say so, and that nothing
// changed: the bridge, its lease, and the firewall.
func refused(t *testing.T, s *leasedStand, move *dockwellv1.DockerNetworkMove, says string) {
	t.Helper()
	before := s.engine.Network(s.name)
	if err := s.m.CheckFleetRangeMove(t.Context(), move); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("the check said %v, want %q", err, says)
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err == nil || !strings.Contains(err.Error(), says) {
		t.Errorf("the move said %v, want %q", err, says)
	}
	after := s.engine.Network(s.name)
	if after == nil || after.ID != before.ID || s.lease(t) != s.held.String() || len(s.changed) != 0 {
		t.Errorf("a refused move changed something: %+v, lease %q, firewall %v", after, s.lease(t), s.changed)
	}
}
