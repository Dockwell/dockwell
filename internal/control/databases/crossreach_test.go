// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/revision"
)

// crossFixture is two servers on the private network, web-1 and vps-2, with
// shared-db on vps-2, and blog on web-1 that would read it.
type crossFixture struct {
	mesh     *dockwellv1.GetServerMeshResponse
	rtt      uint32
	observed *agentv1.MeshDNSObservation
	keeps    map[string]bool
}

func newCrossFixture() *crossFixture {
	return &crossFixture{
		mesh: &dockwellv1.GetServerMeshResponse{Servers: []*dockwellv1.ServerMesh{
			{ServerId: "s1", Name: "web-1", Address: "10.111.255.1", Peers: []*dockwellv1.ServerMeshPeer{{ServerId: "s2", Name: "vps-2", Running: true}}},
			{ServerId: "s2", Name: "vps-2", Address: "10.111.255.2", Peers: []*dockwellv1.ServerMeshPeer{{ServerId: "s1", Name: "web-1", Running: true}}},
		}},
		rtt:      800,
		observed: &agentv1.MeshDNSObservation{Scope: "env_DATA", Service: "shared-db", Address: "10.112.16.10", Serving: true},
		keeps:    map[string]bool{"s1": true, "s2": true},
	}
}

func (f *crossFixture) handler() *Handler {
	h := &Handler{replicaMesh: func(context.Context) (*dockwellv1.GetServerMeshResponse, error) { return f.mesh, nil }}
	h.PortPathsWith(PortPathMesh{
		RTT:      func(string, string) (uint32, bool) { return f.rtt, f.rtt > 0 },
		Observed: func(string, string, string) *agentv1.MeshDNSObservation { return f.observed },
		Keeps:    func(s string) bool { return f.keeps[s] },
	})
	return h
}

var sharedDB = catalog.Candidate{
	ServiceID: "svc_db", Service: "shared-db", Project: "data", Environment: "production", EnvironmentID: "env_DATA",
	Engine: catalogv1.Engine_ENGINE_POSTGRESQL, Servers: []string{"s2"}, ServerNames: []string{"vps-2"},
}

func TestCrossReachNamesTheAgentThatNeedsAnUpdate(t *testing.T) {
	db := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}
	for _, target := range []string{"s1", "s2"} {
		t.Run(target, func(t *testing.T) {
			f := newCrossFixture()
			f.keeps[target] = false
			got := f.handler().crossReach(t.Context(), f.mesh, sharedDB, db, "blog", []string{"s1"}, nil, "", false)
			if len(got.reach) != 1 || got.reach[0].GetBlockingServerId() != target {
				t.Fatalf("expected the update action to target %s: %+v", target, got.reach)
			}
		})
	}
}

func TestADatabaseOnAnotherServerIsCheckedBeforeThePlan(t *testing.T) {
	db := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}
	blog := []reader{{name: "blog", spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "blog:1"}}}}}

	f := newCrossFixture()
	got := f.handler().crossReach(t.Context(), f.mesh, sharedDB, db, "blog", []string{"s1"}, blog, "", false)
	if got.block != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_UNSPECIFIED || got.address != "10.112.16.10" ||
		len(got.reach) != 1 || got.reach[0].GetFromServer() != "web-1" || got.reach[0].GetRttMicros() != 800 || got.reach[0].GetFar() {
		t.Fatalf("a database a working path reaches: %+v", got)
	}
	notes := reachWords(reachNotes(sharedDB, "blog", got, true))
	if len(notes) != 1 || notes[0] != "Opens shared-db's port 5432 on vps-2 to blog on web-1" {
		t.Fatalf("the plan's lines: %q", notes)
	}
	f.rtt = 41_000
	f.mesh.Servers[0].Peers[0].RelayServer = "vps-3"
	got = f.handler().crossReach(t.Context(), f.mesh, sharedDB, db, "blog", []string{"s1"}, blog, "", false)
	notes = reachWords(reachNotes(sharedDB, "blog", got, true))
	if !got.reach[0].GetFar() || len(notes) != 3 || !strings.HasPrefix(notes[1], "shared-db is 41 ms from web-1, so each query waits that long, and a page that makes 30 queries one after another takes over a second more") ||
		notes[2] != "web-1 reaches vps-2 through vps-3, which carries it encrypted" {
		t.Fatalf("a far database through a relay is warned of, never refused: %+v %q", got, notes)
	}

	for _, tc := range []struct {
		name   string
		change func(*crossFixture, *resourcev1.Service, *[]reader, *string)
		block  dockwellv1.CatalogDatabaseBlock
		says   string
	}{
		{
			"no private network", func(f *crossFixture, _ *resourcev1.Service, _ *[]reader, _ *string) { f.mesh.Servers[0].Address = "" },
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PRIVATE_NETWORK, "web-1 and vps-2 aren't on a private network, so blog can't reach shared-db",
		},
		{"no working path", func(f *crossFixture, _ *resourcev1.Service, _ *[]reader, _ *string) {
			f.mesh.Servers[0].Peers[0].Running = false
			f.mesh.Servers[0].Peers[0].LastHandshake = timestamppb.New(timestamppb.Now().AsTime().Truncate(24 * 3600e9).Add(10*3600e9 + 2*60e9))
		}, dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PRIVATE_PATH, "web-1 has no working path to vps-2 since 10:02 UTC, so blog can't reach shared-db"},
		{
			"deployed before the private network", func(f *crossFixture, _ *resourcev1.Service, _ *[]reader, _ *string) { f.observed.NeedsRedeploy = true },
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NETWORK_PREDATES_MESH, "shared-db was deployed before the private network, so other servers can't reach it",
		},
		{
			"networks of its own", func(_ *crossFixture, db *resourcev1.Service, _ *[]reader, _ *string) {
				db.GetApp().Networks = []string{"backend"}
			},
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_OWN_NETWORKS, "shared-db runs on networks of its own, so its address can't be kept",
		},
		{
			"the app's own network", func(_ *crossFixture, _ *resourcev1.Service, r *[]reader, _ *string) {
				(*r)[0].spec.GetApp().Networks = []string{"internal"}
			},
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_OWN_NETWORKS, "blog runs on a network of its own, which the private network doesn't carry",
		},
		{
			"the entry's own network", func(_ *crossFixture, _ *resourcev1.Service, _ *[]reader, n *string) { *n = "wordpress_net" },
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_OWN_NETWORKS, "blog runs on its own network, wordpress_net, which the private network doesn't carry",
		},
		{
			"not serving", func(f *crossFixture, _ *resourcev1.Service, _ *[]reader, _ *string) { f.observed.Serving = false },
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NOT_SERVING, "shared-db isn't running, so its name has no address",
		},
		{
			"the server's own network", func(_ *crossFixture, _ *resourcev1.Service, r *[]reader, _ *string) {
				(*r)[0].spec.GetApp().HostNetwork = true
			},
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_HOST_NETWORK, "blog runs on the server's own network, so it can't use a private network path",
		},
		{
			"an agent that can't keep paths", func(f *crossFixture, _ *resourcev1.Service, _ *[]reader, _ *string) { f.keeps["s1"] = false },
			dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_AGENT_UPDATE_REQUIRED, "web-1's agent can't keep this link's path",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrossFixture()
			db := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}
			readers := []reader{{name: "blog", spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "blog:1"}}}}}
			network := ""
			tc.change(f, db, &readers, &network)
			got := f.handler().crossReach(t.Context(), f.mesh, sharedDB, db, "blog", []string{"s1"}, readers, network, false)
			if got.block != tc.block || got.why != tc.says {
				t.Fatalf("got %v %q, want %v %q", got.block, got.why, tc.block, tc.says)
			}
		})
	}
}

func TestThePrivateNameFollowsTheEnvironment(t *testing.T) {
	if got := privateName(sharedDB, "env_APP"); got != "shared-db.production.data.dockwell.internal" {
		t.Fatalf("from another environment: %s", got)
	}
	if got := privateName(sharedDB, "env_DATA"); got != "shared-db.production.dockwell.internal" {
		t.Fatalf("from its own: %s", got)
	}
}

func reachWords(notes []revision.Note) []string {
	out := make([]string, len(notes))
	for i := range notes {
		out[i] = notes[i].Message
	}
	return out
}

func TestMongoDBDiscoveryStaysBesideTheDatabase(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		cmd                      []string
		live, unguarded, unknown bool
		want                     dockwellv1.CatalogDatabaseBlock
	}{
		{name: "standalone"},
		{name: "replica flag", cmd: []string{"mongod", "--replSet=rs"}, want: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MONGODB_TOPOLOGY},
		{name: "config file", cmd: []string{"mongod", "-f", "/etc/mongod.conf"}, want: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MONGODB_TOPOLOGY},
		{name: "live replica", live: true, want: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MONGODB_TOPOLOGY},
		{name: "wrapper without a reading", cmd: []string{"bash", "-c", "mongod"}, unknown: true, want: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MONGODB_TOPOLOGY},
		{name: "no access control", unguarded: true, want: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_ACCESS_CONTROL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrossFixture()
			c := sharedDB
			c.Engine, c.MongoReplicaSet, c.Unguarded = catalogv1.Engine_ENGINE_MONGODB, tc.live, tc.unguarded
			c.MongoTopologyUnknown = tc.unknown
			db := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "mongo:8.0", Command: tc.cmd}}}
			got := f.handler().crossReach(t.Context(), f.mesh, c, db, "blog", []string{"s1"}, nil, "", false)
			if got.block != tc.want {
				t.Fatalf("got %v, want %v: %s", got.block, tc.want, got.why)
			}
			if tc.unknown && !strings.Contains(got.why, "hasn't confirmed") {
				t.Fatalf("unverified topology: %s", got.why)
			}
		})
	}
}

func TestClickHousePlansNameBothPorts(t *testing.T) {
	f := newCrossFixture()
	c := sharedDB
	c.Engine, c.Port, c.NativePort = catalogv1.Engine_ENGINE_CLICKHOUSE, 8124, 9001
	db := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "clickhouse:25.8"}}}
	got := f.handler().crossReach(t.Context(), f.mesh, c, db, "blog", []string{"s1"}, nil, "", false)
	if notes := reachWords(reachNotes(c, "blog", got, true)); len(notes) != 2 ||
		!strings.Contains(notes[0], "port 8124") || !strings.Contains(notes[1], "port 9001") {
		t.Fatalf("plan notes: %q", notes)
	}
	if notes := reachNotes(c, "blog", got, false); len(notes) != 0 {
		t.Fatalf("own environment opens no path: %v", notes)
	}
}

func TestAnEnvironmentLinkChecksTheReaderAgent(t *testing.T) {
	f := newCrossFixture()
	h := f.handler()
	h.portMesh.Keeps = func(string) bool { return false }
	h.portMesh.ChecksInEnvironment = func(string) bool { return false }
	h.portMesh.Connected = func(string) bool { return false }
	app := &appEnv{servers: []string{"s1"}}
	if err := h.sameEnvironmentPortCheck(sharedDB, app, f.mesh); err == nil || !strings.Contains(err.Error(), "web-1 isn't connected") {
		t.Fatalf("offline reader: %v", err)
	}
	h.portMesh.Connected = func(string) bool { return true }
	if err := h.sameEnvironmentPortCheck(sharedDB, app, f.mesh); err == nil || !strings.Contains(err.Error(), "the agent on web-1 can't check") {
		t.Fatalf("outdated reader: %v", err)
	}
	h.portMesh.ChecksInEnvironment = func(server string) bool { return server == "s1" }
	if err := h.sameEnvironmentPortCheck(sharedDB, app, f.mesh); err != nil {
		t.Fatal(err)
	}
	db := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "mysql:8.4"}}}
	if check := h.crossReach(t.Context(), f.mesh, sharedDB, db, "blog", app.servers, nil, "", true); check.why != "" {
		t.Fatalf("only the reader's check is needed: %+v", check)
	}
}
