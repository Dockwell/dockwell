// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"slices"
	"strings"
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
	got := meshcontrol.Failures([]meshcontrol.Reach{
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
		if got := meshcontrol.Failures([]meshcontrol.Reach{reach("srv_1", p)}); len(got) != 0 {
			t.Errorf("%v counts as a failure: %+v", p, got)
		}
	}
	// A database that doesn't serve fails every reader, wherever it runs: on its
	// own server, which has no check of its own, and where a check hasn't run
	// since (the review's L2). Ingress then keeps every replica.
	got = meshcontrol.Failures([]meshcontrol.Reach{reach("srv_1", dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED)})
	var servers []string
	for _, f := range got {
		servers = append(servers, f.Server+"/"+f.Service)
	}
	if !slices.Equal(servers, []string{"srv_1/web", "srv_1/worker", "srv_2/web", "srv_2/worker", "srv_db/web", "srv_db/worker"}) {
		t.Fatalf("a database that isn't running: %v", servers)
	}
	routes := []fleetingress.Route{{Environment: "env_app", Service: "web", Replicas: []string{"srv_1", "srv_db"}}}
	for r, h := range fleetingress.HoldsFor(routes, got, since.Add(fleetingress.LinkFailsAfter)) {
		if h.PassedOver {
			t.Errorf("%v is passed over though its database doesn't run", r)
		}
	}
	// A path that fails says nothing of the reader beside the database.
	got = meshcontrol.Failures([]meshcontrol.Reach{reach("srv_1", dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT)})
	holds := fleetingress.HoldsFor(routes, got, since.Add(fleetingress.LinkFailsAfter))
	if h := holds[replica("srv_1", "web")]; len(holds) != 1 || !h.PassedOver {
		t.Fatalf("web-1's replica, whose path times out: %+v", holds)
	}
}

// The built-in alert is fed each link's reach as the mesh reads it, names its
// servers, and says fleet ingress's rule where the app is on a fleet route (the
// review's L3 and L6).
func TestTheLinkAlertSaysWhereFleetIngressPassesOver(t *testing.T) {
	link := linkpaths.Link{
		Key: "env_app/db", Name: "db", AppEnvironment: "env_app", Readers: []string{"blog"}, ReaderIDs: []string{"svc_blog"},
		AppServers: []string{"srv_1"}, DatabaseService: "shared-db", DatabaseServers: []string{"srv_db"}, Port: 5432,
	}
	reach := func() []meshcontrol.Reach {
		return []meshcontrol.Reach{{Link: link, AppServer: "srv_1", DBServer: "srv_db", Problem: dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH, Checked: true}}
	}
	servers := func() []*dockwellv1.Server {
		return []*dockwellv1.Server{{Id: "srv_1", Name: "web-1"}, {Id: "srv_db", Name: "vps-2"}}
	}
	var asked []string
	routed := func(environment, service string) bool {
		asked = append(asked, environment+"/"+service)
		return service == "blog"
	}
	rows := unreachedLinks(reach, servers, routed)()
	if len(rows) != 1 || !rows[0].Fleet || rows[0].ServerName != "web-1" || rows[0].DatabaseServer != "vps-2" ||
		!strings.Contains(rows[0].Problem, "web-1 has no working path to vps-2") || !slices.Equal(asked, []string{"env_app/blog"}) {
		t.Fatalf("the alert's rows: %+v, asked %v", rows, asked)
	}
	if rows := unreachedLinks(reach, servers, func(string, string) bool { return false })(); rows[0].Fleet {
		t.Fatalf("an app on no fleet route: %+v", rows)
	}
}
