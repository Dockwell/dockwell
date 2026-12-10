// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/linkpaths"
	meshcontrol "github.com/dockwell/dockwell/internal/control/mesh"
)

// Fleet ingress reads each link's checks as failures of the replicas that read it
// there, and only what a check measured (ADR 0134).
func TestALinksChecksAreItsReadersFailures(t *testing.T) {
	since := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	link := linkpaths.Link{
		Key: "env_app/db", Name: "db", AppEnvironment: "env_app", Readers: []string{"web", "worker"},
		AppServers: []string{"srv_1", "srv_2", "srv_db"}, DatabaseService: "shared-db", DatabaseID: "svc_db",
		DatabaseServers: []string{"srv_db"}, Port: 5432,
	}
	reach := func(server string, p dockwellv1.LinkReachProblem) meshcontrol.Reach {
		return meshcontrol.Reach{Link: link, AppServer: server, DBServer: "srv_db", Problem: p, Since: since, Checked: true}
	}
	replica := func(server, service string) fleetingress.Replica {
		return fleetingress.Replica{Server: server, Environment: "env_app", Service: service}
	}
	got := failuresOf([]meshcontrol.Reach{
		reach("srv_1", dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH),
		reach("srv_2", dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_UNSPECIFIED),
	})
	if len(got) != 2 || got[0].Replica != replica("srv_1", "web") || got[1].Replica != replica("srv_1", "worker") ||
		got[0].Database != "shared-db" || got[0].DatabaseID != "svc_db" || got[0].DatabaseServer != "srv_db" || got[0].Port != 5432 || !got[0].Since.Equal(since) {
		t.Fatalf("a path that fails from web-1: %+v", got)
	}
	// An agent too old to keep the path, or a link Dockwell can't read, says
	// nothing of whether the link works.
	for _, p := range []dockwellv1.LinkReachProblem{dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_AGENT_OUTDATED, dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_UNREADABLE} {
		if got := failuresOf([]meshcontrol.Reach{reach("srv_1", p)}); len(got) != 0 {
			t.Errorf("%v counts as a failure: %+v", p, got)
		}
	}
	// A database that doesn't serve fails its readers on its own server too, which
	// have no check of their own: ingress then keeps every replica.
	got = failuresOf([]meshcontrol.Reach{reach("srv_1", dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED)})
	if len(got) != 4 || got[2].Replica != replica("srv_db", "web") || got[3].Replica != replica("srv_db", "worker") {
		t.Fatalf("a database that isn't running: %+v", got)
	}
	routes := []fleetingress.Route{{Environment: "env_app", Service: "web", Replicas: []string{"srv_1", "srv_db"}}}
	for r, h := range fleetingress.HoldsFor(routes, got, since.Add(fleetingress.LinkFailsAfter)) {
		if h.PassedOver {
			t.Errorf("%v is passed over though its database doesn't run", r)
		}
	}
	// A path that fails says nothing of the reader beside the database.
	got = failuresOf([]meshcontrol.Reach{reach("srv_1", dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT)})
	holds := fleetingress.HoldsFor(routes, got, since.Add(fleetingress.LinkFailsAfter))
	if h := holds[replica("srv_1", "web")]; len(holds) != 1 || !h.PassedOver {
		t.Fatalf("web-1's replica, whose path times out: %+v", holds)
	}
}
