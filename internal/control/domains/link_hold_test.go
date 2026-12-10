// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"net/netip"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
)

// A replica's traffic path says why fleet ingress holds it for its link to a
// database on another server, and whether it passes over it (ADR 0134).
func TestAReplicaHeldForItsLinkSaysWhy(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	since := now.Add(-3 * time.Minute)
	held := fleetingress.Replica{Server: "srv_1", Environment: "env_a", Service: "web"}
	keeper := &fleetingress.Keeper{
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{ID: "rte_1", Environment: "env_a", Name: "www", Service: "web", Port: 8080, Ingress: []string{"srv_1", "srv_2"}, Replicas: []string{"srv_1", "srv_2"}}}, nil
		},
		Links: func() []fleetingress.LinkFailure {
			return []fleetingress.LinkFailure{{
				Replica: held, Link: "db", Database: "shared-db", DatabaseID: "svc_db", DatabaseServer: "srv_3",
				Problem: dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT, Port: 5432, Since: since,
			}}
		},
		Now:    func() time.Time { return now },
		Mesh:   twoOnTheMesh{},
		Health: replicasServe{},
		Agents: answering{},
	}
	// The first read gives each ingress its lists; from the second each says
	// which of the others it reaches.
	for range 2 {
		if err := keeper.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	view := &fleetingress.View{Keeper: keeper}
	servers := map[string]*dockwellv1.Server{"srv_3": {Id: "srv_3", Name: "vps-2"}}
	got := trafficLinkHold(view, held, servers)
	if got == nil || !got.GetPassedOver() || got.GetDatabase() != "shared-db" || got.GetDatabaseId() != "svc_db" || got.GetDatabaseServer() != "vps-2" ||
		got.GetDatabaseServerId() != "srv_3" || got.GetProblem() != dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT ||
		got.GetProblemPort() != 5432 || got.GetLink() != "db" || !got.GetSince().AsTime().Equal(since) {
		t.Fatalf("the held replica's traffic path: %v", got)
	}
	if other := trafficLinkHold(view, fleetingress.Replica{Server: "srv_2", Environment: "env_a", Service: "web"}, servers); other != nil {
		t.Fatalf("a replica whose link answers: %v", other)
	}
}

// twoOnTheMesh is a private network that runs on srv_1 and srv_2.
type twoOnTheMesh struct{}

func (twoOnTheMesh) Members() map[string]fleetingress.Member {
	return map[string]fleetingress.Member{
		"srv_1": {Address: netip.MustParseAddr("10.111.255.1"), Running: true},
		"srv_2": {Address: netip.MustParseAddr("10.111.255.2"), Running: true},
	}
}
func (twoOnTheMesh) SetIngress(func(string) []*agentv1.MeshIngress) {}
func (twoOnTheMesh) Wake()                                          {}

// replicasServe has web serve on each server, at an address in its block.
type replicasServe struct{}

func (replicasServe) Addresses(ref resource.Ref, server string) []fleetingress.Address {
	if server == "srv_1" {
		return []fleetingress.Address{{Address: "10.112.0.5", Container: "c1"}}
	}
	return []fleetingress.Address{{Address: "10.112.16.5", Container: "c2"}}
}

func (replicasServe) Replica(resource.Ref, string) dockwellv1.HealthState {
	return dockwellv1.HealthState_HEALTH_STATE_HEALTHY
}

// answering is two ingress agents, each of which reaches the other's replica.
type answering struct{}

func (answering) Connected() []string { return []string{"srv_1", "srv_2"} }
func (answering) Balancer(server string) (fleetingress.Balancer, bool) {
	return answers{server}, true
}

type answers struct{ server string }

func (answers) BalancesFleet() bool { return true }
func (answers) PutFleet(_ context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	return call.GetGeneration(), nil
}

func (a answers) FleetStatus(context.Context) (*agentv1.FleetStatusResult, error) {
	other := "srv_2"
	if a.server == "srv_2" {
		other = "srv_1"
	}
	return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{{Environment: "env_a", Name: "www", ServerId: other, Healthy: true}}}, nil
}
