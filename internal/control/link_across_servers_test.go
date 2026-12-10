// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	agentlogs "github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	hostkind "github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestCatalogCacheLinksAcrossServers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cache, image string
		engine       dockwellv1.DatabaseEngine
	}{
		{"redis", "redis:7.4", dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS},
		{"redis-floating", "redis:latest", dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS},
		{"valkey", "valkey/valkey:9.2", dockwellv1.DatabaseEngine_DATABASE_ENGINE_VALKEY},
	} {
		t.Run(tc.cache, func(t *testing.T) {
			storetest.Each(t, func(t *testing.T, backend store.Backend) {
				dir := t.TempDir()
				useCatalogDir(t, dir)
				entry := boardWithUser
				if tc.cache == "valkey" {
					entry = strings.Replace(entry, "ENGINE_REDIS", "ENGINE_VALKEY", 1)
				}
				if err := os.WriteFile(filepath.Join(dir, "board-user.yaml"), []byte(entry), 0o600); err != nil {
					t.Fatal(err)
				}
				x := newAcrossServers(t, backend)
				ch, cat := changeClient(x.b, x.b.origin), catalogClient(x.b)
				var mu sync.Mutex
				acl := map[string]string{}
				const cache = "shared-cache"
				const cacheAddress = "10.112.16.11"
				cacheImage := fakeRedisImage(&mu, acl)
				cacheImage.Address = cacheAddress
				x.vpsEngine.AddLocalImage(tc.image, cacheImage)
				x.webEngine.AddLocalImage("ghcr.io/acme/board@sha256:"+digest1, dockertest.Image{})
				service := serviceSpec(cache, nil, x.vpsID)
				app := service.GetSpec().GetService()
				app.GetApp().Image = tc.image
				app.GetApp().Command = []string{"--requirepass", "${CACHE_ADMIN}", "--port", "6380"}
				app.Secrets = map[string]string{"CACHE_ADMIN": "CACHE_ADMIN"}
				running := apply(t, ch, propose(t, ch, "Run the standalone cache",
					inEnv(x.dbEnv, secretSpec("CACHE_ADMIN", "the-administrators")),
					inEnv(x.dbEnv, service),
				))
				if running.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("starting the standalone cache ended %v: %s", running.GetState(), running.GetError())
				}
				if _, err := x.vpsEngine.Client().ContainerOf(t.Context(), docker.Project(x.dbEnv), cache, 1); err != nil {
					t.Fatalf("the cache isn't running before sharing: %v", err)
				}
				x.vps.tell(func(r *agentv1.MeshReport) {
					r.DnsObservations = append(r.DnsObservations, &agentv1.MeshDNSObservation{
						Scope: x.dbEnv, Service: cache, Address: cacheAddress, Serving: true,
					})
				})
				options, err := cat.GetCatalogEntry(t.Context(), connect.NewRequest(&dockwellv1.GetCatalogEntryRequest{Id: "board-user"}))
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(options.Msg.GetNeeds(), func(o *dockwellv1.CatalogNeedOption) bool { return o.GetService() == cache })
				if i < 0 {
					t.Fatalf("the cache is missing from the catalog picker: %v", options.Msg.GetNeeds())
				}
				option := options.Msg.GetNeeds()[i]
				if option.GetWhy() != "" || !slices.Equal(option.GetDatabasePorts(), []uint32{6380}) ||
					!slices.ContainsFunc(option.GetReach(), func(r *dockwellv1.CatalogNeedReach) bool {
						return r.GetFromServerId() == x.webID && r.GetBlock() == 0 && r.GetRttMicros() == 800
					}) {
					t.Fatalf("the picker didn't offer the cache from web-1: %v", option)
				}
				planned := installApp(t, cat, &dockwellv1.InstallCatalogEntryRequest{
					Id: "board-user", Servers: []string{x.webID}, Needs: map[string]string{"cache": option.GetChoice()},
				})
				if got := notesOf(planned, "cache_link_password"); len(got) != 1 || !strings.Contains(got[0], "clear text on each server's bridge") {
					t.Fatalf("the cache plan disclosure: %v", got)
				}
				var readerEnv string
				for _, p := range planned.GetPlan().GetResources() {
					ref := p.GetResource()
					if ref.GetKind() == "link" && ref.GetName() == "cache" {
						readerEnv = ref.GetScope()
					}
				}
				if readerEnv == "" {
					t.Fatal("the install didn't plan a cache link")
				}
				x.web.tell(func(r *agentv1.MeshReport) {
					r.Networks = append(r.Networks, &agentv1.MeshNetwork{Scope: readerEnv, Subnet: "10.112.0.64/26"})
				})
				if done := applyWithin(t, ch, planned, time.Minute); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("the cross-server install ended %v: %s", done.GetState(), done.GetError())
				}
				reader := x.webEngine.Newest(docker.Project(readerEnv), "app")
				if reader == nil {
					t.Fatal("the app isn't on its selected server")
				}
				env := strings.Join(reader.Config.Env, "\n")
				if !strings.Contains(env, "REDIS_HOST="+fleet.LinkedDNSName(cache, "production", "data")) ||
					!strings.Contains(env, "REDIS_PREFIX=cache:") || !strings.Contains(env, "REDIS_USER=cache") {
					t.Errorf("the reader's values don't match its scoped cache link: %s", env)
				}
				mu.Lock()
				rules := acl["cache"]
				mu.Unlock()
				if !strings.Contains(rules, "~cache:* resetchannels &cache:* -@all ") {
					t.Errorf("the cache's agent didn't make a scoped ACL user: %q", rules)
				}
				path := pathOf(x.web.desired(), readerEnv+"/cache")
				if path.GetPort() != 6380 || path.GetDatabaseAddress() != cacheAddress || !slices.Equal(path.GetReaders(), []string{"app"}) {
					t.Errorf("the port path for %s: %v", tc.engine, path)
				}
			})
		})
	}
}

// The private network's addresses the two servers' Docker gives the link's two
// environments, inside each server's container block, and the database's.
const (
	acrossAppSubnet = "10.112.0.0/26"
	acrossDBSubnet  = "10.112.16.0/26"
	acrossDBAddress = "10.112.16.10"
)

// meshAgent stands in for a server's agent on the private network: it holds the
// policy the control plane sends, says it applied it, and reports its bridges,
// its peers' handshakes and what it observes.
type meshAgent struct {
	mu      sync.Mutex
	server  string
	key     []byte
	report  *agentv1.MeshReport
	held    *agentv1.MeshDesired
	publish func(*agentv1.MeshReport)
}

func (a *meshAgent) desired() *agentv1.MeshDesired {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held
}

// tell reports what the agent holds now, with change applied to its report.
func (a *meshAgent) tell(change func(*agentv1.MeshReport)) {
	a.mu.Lock()
	if change != nil {
		change(a.report)
	}
	r := proto.CloneOf(a.report)
	if a.held != nil {
		r.Applied, r.Generation = fleet.PolicyDigest(a.held), a.held.GetGeneration()
	}
	a.mu.Unlock()
	for _, p := range r.GetPeers() {
		p.LastHandshakeUnix = time.Now().Unix()
	}
	a.publish(r)
}

// acrossServers is two servers on the private network, web-1 and vps-2, each with a
// Docker of its own: PostgreSQL runs on vps-2 in the data project, and the blog in
// the tools project on web-1, its environment's bridge on each server in the
// server's container block.
type acrossServers struct {
	f            *fullServer
	b            *browser
	web, vps     *meshAgent
	webID, vpsID string
	appEnv       string
	dbEnv        string
	pg           *pgState
	vpsEngine    *dockertest.Engine
	webEngine    *dockertest.Engine
	// waited are the paths web-1's steps waited for.
	mu     sync.Mutex
	waited []string
}

func newAcrossServers(t *testing.T, backend store.Backend) *acrossServers {
	return newAcrossServersWith(t, backend, false)
}

// newAcrossServersWith is newAcrossServers with the blog and the wiki beside
// shared-db, on vps-2, where beside says.
func newAcrossServersWith(t *testing.T, backend store.Backend, beside bool) *acrossServers {
	return newAcrossServersHello(t, backend, beside, nil)
}

// newAcrossServersHello is newAcrossServersWith with each agent's Hello as hello
// leaves it, as one that checks its readers within an environment.
func newAcrossServersHello(t *testing.T, backend store.Backend, beside bool, hello func(*agentv1.Hello)) *acrossServers {
	t.Helper()
	ctx := t.Context()
	x := &acrossServers{f: startFull(t, backend, nil)}
	f := x.f
	x.b = signedIn(t, f)
	x.pg = &pgState{roles: map[string]string{"postgres": ""}, databases: map[string]string{"postgres": "postgres"}}
	// The test stands in for each agent's private network, which keeps port paths.
	f.agentHello = func(h *agentv1.Hello) {
		h.PortPaths = true
		if hello != nil {
			hello(h)
		}
	}
	// Each environment's services run on its private network bridge, in the
	// server's container block, as the agent's mesh makes it.
	f.agentRuntime = func(e *dockertest.Engine, r *container.Docker) {
		// As the agent's mesh waits: until this server is sent each path, which the
		// control plane does once the database's end holds it (ADR 0134).
		r.MeshPortPaths = func(ctx context.Context, keys []string) error {
			x.mu.Lock()
			x.waited = append(x.waited, keys...)
			x.mu.Unlock()
			for until := time.Now().Add(50 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				held := x.web != nil && x.web.desired() != nil
				for _, key := range keys {
					held = held && pathOf(x.web.desired(), key) != nil
				}
				if held {
					return nil
				}
				if time.Now().After(until) {
					return fmt.Errorf("no path %v", keys)
				}
			}
		}
		// The server's first bridge takes its first /26, as the test's agents
		// report it, and each after the next.
		var bridges int
		r.MeshBridge = func(ctx context.Context, scope string) (string, error) {
			name := fleet.DefaultBridgePrefix + scope
			if _, err := r.Client.NetworkNamed(ctx, name); !docker.IsNotFound(err) {
				return name, err
			}
			first := netip.MustParsePrefix(e.PickSubnet)
			subnet := netip.PrefixFrom(first.Addr(), first.Bits())
			for range bridges {
				next := subnet.Addr().As4()
				next[3] += 64
				subnet = netip.PrefixFrom(netip.AddrFrom4(next), first.Bits())
			}
			bridges++
			_, err := r.Client.CreateNetwork(ctx, &docker.NetworkCreate{
				Name: name, Driver: "bridge",
				Labels: map[string]string{docker.LabelMeshScope: scope, docker.LabelMeshSubnet: subnet.String()},
				IPAM:   &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: subnet.String()}}},
			})
			return name, err
		}
	}
	// Each with its host, as a drain cordons its server.
	hosts := func() []resource.Type { return []resource.Type{&hostkind.Driver{}} }
	x.webEngine = f.addServerNamed(t, "web-1", hosts, func(e *dockertest.Engine, _ *agentlogs.Archive) { e.PickSubnet = acrossAppSubnet })
	x.vpsEngine = f.addServerNamed(t, "vps-2", hosts, func(e *dockertest.Engine, _ *agentlogs.Archive) {
		e.PickSubnet = acrossDBSubnet
		img := x.pg.image()
		img.Address = acrossDBAddress
		e.Registry["postgres:17"] = img
	})
	var org string
	if err := f.store.View(ctx, func(tx *store.Tx) error {
		o, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		org = o.ID
		servers, err := tx.ListServers(ctx)
		for i := range servers {
			switch servers[i].Name {
			case "web-1":
				x.webID = servers[i].ID
			case "vps-2":
				x.vpsID = servers[i].ID
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if x.webID == "" || x.vpsID == "" {
		t.Fatal("the two servers didn't join")
	}

	// The private network, with web-1 in slot 1 and vps-2 in slot 2.
	keys := [][]byte{bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)}
	cfg := &resourcev1.FleetMesh{Overlay: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool, Members: []*resourcev1.FleetMeshMember{
		{ServerId: x.webID, Slot: 1, PublicKey: keys[0], TransitPublicKey: bytes.Repeat([]byte{3}, 32), Endpoint: "198.51.100.1:51820", OuterAddress: "198.51.100.1"},
		{ServerId: x.vpsID, Slot: 2, PublicKey: keys[1], TransitPublicKey: bytes.Repeat([]byte{4}, 32), Endpoint: "198.51.100.2:51820", OuterAddress: "198.51.100.2"},
	}}
	legacy := revision.New(f.store, f.kinds, nil, f.keeper, slog.New(slog.DiscardHandler))
	p, err := legacy.Propose(ctx, revision.Proposal{
		Summary: "Set up the private network", Actor: revision.SystemActor,
		Edits: []revision.Edit{{Ref: resource.Ref{Kind: fleetmesh.Kind, Scope: org, Name: fleetmesh.Name}, Spec: cfg}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Apply(ctx, p.Change); err != nil {
		t.Fatal(err)
	}

	// The two projects and their environments.
	ch := changeClient(x.b, x.b.origin)
	apply(t, ch, propose(t, ch, "Add the projects",
		&dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Name: "data"}, Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: "Data"}}}},
		&dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Name: "tools"}, Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{DisplayName: "Tools"}}}},
	))
	envOf := func(project string) string {
		var id string
		if err := f.store.View(ctx, func(tx *store.Tx) error {
			p, err := tx.GetResource(ctx, "project", org, project)
			if err != nil {
				return err
			}
			e, err := tx.GetResource(ctx, "environment", p.ID, "production")
			id = e.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	x.dbEnv, x.appEnv = envOf("data"), envOf("tools")
	for _, env := range []string{x.dbEnv, x.appEnv} {
		protectEnv(t, ch, f, env, resourcev1.Protection_PROTECTION_OPEN)
	}

	agent := func(id string, key []byte, report *agentv1.MeshReport) *meshAgent {
		a := &meshAgent{server: id, key: key, report: report}
		report.PublicKey, report.Running = key, true
		a.publish = f.server.mesh.Connect(ctx, id, func(d *agentv1.MeshDesired) error {
			a.mu.Lock()
			a.held = d
			a.mu.Unlock()
			go a.tell(nil)
			return nil
		})
		a.tell(nil)
		return a
	}
	x.web = agent(x.webID, keys[0], &agentv1.MeshReport{
		Networks: []*agentv1.MeshNetwork{{Scope: x.appEnv, Subnet: acrossAppSubnet}},
		Peers:    []*agentv1.MeshHandshake{{ServerId: x.vpsID, ProbePassed: true, RttMicros: 800}},
	})
	x.vps = agent(x.vpsID, keys[1], &agentv1.MeshReport{
		Networks:        []*agentv1.MeshNetwork{{Scope: x.dbEnv, Subnet: acrossDBSubnet}},
		Peers:           []*agentv1.MeshHandshake{{ServerId: x.webID, ProbePassed: true, RttMicros: 800}},
		DnsObservations: []*agentv1.MeshDNSObservation{{Scope: x.dbEnv, Service: "shared-db", Address: acrossDBAddress, Serving: true}},
	})
	x.waitFor(t, "each server to hold its peer", func() bool {
		return f.server.mesh.HasPeerPath(x.webID, x.vpsID)
	})

	// PostgreSQL on vps-2, and the blog on web-1 with the names it reads.
	appServer := x.webID
	if beside {
		appServer = x.vpsID
	}
	apply(t, ch, propose(t, ch, "Run the shared database",
		inEnv(x.dbEnv, secretSpec("ADMIN_PASSWORD", "the-administrators")),
		inEnv(x.dbEnv, postgres(serviceSpec("shared-db", map[string]string{"POSTGRES_PASSWORD": "ADMIN_PASSWORD"}, x.vpsID))),
	))
	apply(t, ch, propose(t, ch, "Run the blog",
		inEnv(x.appEnv, secretSpec("DB_PASSWORD", "unset")),
		inEnv(x.appEnv, variableSpec("DB_HOST", "unset")),
		inEnv(x.appEnv, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Name: "blog"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
				Runs:      &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
				Variables: map[string]string{"DB_HOST": "DB_HOST"},
				Secrets:   map[string]string{"DB_PASSWORD": "DB_PASSWORD"},
			}}},
			Servers: []string{appServer},
		}),
		inEnv(x.appEnv, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Name: "wiki"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/shop:1.4"}},
			}}},
			Servers: []string{appServer},
		}),
	))
	return x
}

// inEnv puts an edit in an environment.
func inEnv(scope string, e *dockwellv1.Edit) *dockwellv1.Edit {
	e.Resource.Scope = scope
	return e
}

func (x *acrossServers) waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("waited for %s", what)
		}
	}
}

// pathOf is the port path a server's policy holds for key.
func pathOf(d *agentv1.MeshDesired, key string) *agentv1.MeshPortPath {
	for _, p := range d.GetPortPaths() {
		if p.GetKey() == key {
			return p
		}
	}
	return nil
}

// connectAcross connects the blog to shared-db and applies the plan, and returns
// the plan as it was shown.
func (x *acrossServers) connectAcross(t *testing.T) *dockwellv1.Change {
	t.Helper()
	dc := databaseClient(x.b, x.b.origin)
	res, err := dc.ConnectDatabase(t.Context(), connect.NewRequest(&dockwellv1.ConnectDatabaseRequest{
		Id: "shared-db", Project: "data", App: "blog", AppProject: "tools",
		Sets: map[string]resourcev1.LinkPart{"DB_HOST": resourcev1.LinkPart_LINK_PART_HOST, "DB_PASSWORD": resourcev1.LinkPart_LINK_PART_PASSWORD},
	}))
	if err != nil {
		t.Fatal(err)
	}
	change := res.Msg.GetChange()
	// Its app's step waits for the path's round trip through both agents.
	if done := applyWithin(t, changeClient(x.b, x.b.origin), change, time.Minute); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("connecting ended %v: %v", done.GetState(), done.GetError())
	}
	return change
}

// A link across servers (ADR 0134): Connect a database plans the link by the
// database's private name, pins its address with no restart, and names the path
// it opens; once applied, each server's policy carries the port path, with the
// app's bridge, the database's address and the link's readers, and the database's
// page lists the app with its reach. On SQLite and Postgres.
func TestALinkAcrossServersOpensItsPortPath(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testALinkAcrossServersOpensItsPortPath)
}

func testALinkAcrossServersOpensItsPortPath(t *testing.T, backend store.Backend) {
	x := newAcrossServers(t, backend)
	ctx := t.Context()
	before, err := x.vpsEngine.Client().ContainerOf(ctx, docker.Project(x.dbEnv), "shared-db", 1)
	if err != nil {
		t.Fatal(err)
	}
	change := x.connectAcross(t)
	name := fleet.LinkedDNSName("shared-db", "production", "data")

	// blog's step on web-1 waited for its path, held at both ends, before blog
	// started, and the plan says it would (ADR 0134).
	key := x.appEnv + "/db"
	x.mu.Lock()
	waited := slices.Clone(x.waited)
	x.mu.Unlock()
	if !slices.Contains(waited, key) {
		t.Errorf("blog started without waiting for its path: %v", waited)
	}
	if !slices.ContainsFunc(change.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
		return n.GetReason() == "port_path_wait" && n.GetMessage() == "blog starts on web-1 once the private network holds the path of its link db at both ends. One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back"
	}) {
		t.Errorf("the plan doesn't say blog waits for its path: %v", change.GetPlan().GetNotes())
	}

	// The plan says what it opens, and nothing in it restarts the database.
	var notes []string
	for _, n := range change.GetPlan().GetNotes() {
		notes = append(notes, n.GetReason()+": "+n.GetMessage())
	}
	if !slices.ContainsFunc(notes, func(n string) bool {
		return strings.HasPrefix(n, "port_path: Opens shared-db's port 5432 on vps-2 to blog on web-1")
	}) {
		t.Errorf("the plan's notes: %q", notes)
	}
	after, err := x.vpsEngine.Client().ContainerOf(ctx, docker.Project(x.dbEnv), "shared-db", 1)
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != before.ID {
		for _, r := range change.GetPlan().GetResources() {
			t.Logf("planned %s %s %s: %v", r.GetResource().GetKind(), r.GetResource().GetName(), r.GetAction(), r.GetChanges())
		}
	}
	if after.ID != before.ID || !after.State.Running {
		t.Errorf("pinning shared-db's address made it again: %s became %s", before.ID[:12], after.ID[:12])
	}

	// The link holds the private name, and so does what the blog reads.
	var link *resourcev1.Link
	var db *resourcev1.Service
	var host *resourcev1.Variable
	var dbID string
	if err := x.f.store.View(ctx, func(tx *store.Tx) error {
		read := func(kind, scope, name string) (proto.Message, string, error) {
			row, err := tx.GetResource(ctx, kind, scope, name)
			if err != nil {
				return nil, "", err
			}
			msg, err := x.f.keeper.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			return msg, row.ID, err
		}
		msg, _, err := read("link", x.appEnv, "db")
		if err != nil {
			return err
		}
		link, _ = msg.(*resourcev1.Link)
		if msg, dbID, err = read("service", x.dbEnv, "shared-db"); err != nil {
			return err
		}
		db, _ = msg.(*resourcev1.Service)
		msg, _, err = read("variable", x.appEnv, "DB_HOST")
		host, _ = msg.(*resourcev1.Variable)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if link.GetPrivateName() != name || link.GetMeetsEnvironment() != x.dbEnv {
		t.Errorf("the link: %v", link)
	}
	if db.GetApp().GetPostgresPrimaryAddress() != acrossDBAddress {
		t.Errorf("shared-db is pinned at %q", db.GetApp().GetPostgresPrimaryAddress())
	}
	if host.GetValue() != name {
		t.Errorf("DB_HOST holds %q", host.GetValue())
	}

	// Each server's policy carries the path: from the blog's bridge on web-1 to
	// shared-db's port on vps-2, for the blog alone.
	x.waitFor(t, "both servers' policies to carry the path", func() bool {
		return pathOf(x.web.desired(), key) != nil && pathOf(x.vps.desired(), key) != nil
	})
	// Each server's block holds its bridge, as the agents' real-kernel test lays
	// them out (TestDerivedPortPathsOnRealKernel).
	if a, b := x.web.desired().GetContainerBlock(), x.vps.desired().GetContainerBlock(); a != "10.112.0.0/20" || b != "10.112.16.0/20" {
		t.Errorf("the servers' container blocks: %s and %s", a, b)
	}
	for _, d := range []*agentv1.MeshDesired{x.web.desired(), x.vps.desired()} {
		p := pathOf(d, key)
		if p.GetAppServer() != x.webID || p.GetAppSubnet() != acrossAppSubnet || p.GetAppScope() != x.appEnv || !slices.Equal(p.GetReaders(), []string{"blog"}) ||
			p.GetDatabaseServer() != x.vpsID || p.GetDatabaseAddress() != acrossDBAddress || p.GetPort() != 5432 || p.GetDatabaseScope() != x.dbEnv ||
			p.GetDatabaseService() != "shared-db" || p.GetPrivateName() != name {
			t.Errorf("the path: %v", p)
		}
	}

	// Once the agents check it, the database's page lists the blog with its reach.
	x.web.tell(func(r *agentv1.MeshReport) {
		r.PortPaths = []*agentv1.MeshPortPathState{{Key: key, Ok: true, RttMicros: 900, Readers: 1}}
	})
	x.vps.tell(func(r *agentv1.MeshReport) {
		r.PortPaths = []*agentv1.MeshPortPathState{{Key: key, Ok: true, Bound: true}}
	})
	dc := databaseClient(x.b, x.b.origin)
	var links []*dockwellv1.DatabaseLinkedApp
	x.waitFor(t, "the reach of the link", func() bool {
		res, err := dc.ListLinkReach(ctx, connect.NewRequest(&dockwellv1.ListLinkReachRequest{ServiceId: dbID}))
		if err != nil {
			t.Fatal(err)
		}
		links = res.Msg.GetLinks()
		return len(links) == 1 && len(links[0].GetReach()) == 1 && links[0].GetReach()[0].GetRttMicros() == 900
	})
	if l, r := links[0], links[0].GetReach()[0]; l.GetApp() != "blog" || l.GetProject() != "Tools" || l.GetLink() != "db" ||
		r.GetServer() != "web-1" || r.GetDatabaseServer() != "vps-2" || r.GetProblem() != dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_UNSPECIFIED {
		t.Errorf("the reach: %v", l)
	}
}

// linkState is what the link, its values, the link network and the database's pin
// hold now.
func (x *acrossServers) linkState(t *testing.T) (privateName, host, alias, pin string) {
	t.Helper()
	ctx := t.Context()
	if err := x.f.store.View(ctx, func(tx *store.Tx) error {
		read := func(kind, scope, name string) proto.Message {
			row, err := tx.GetResource(ctx, kind, scope, name)
			if err != nil {
				t.Fatalf("%s %s: %v", kind, name, err)
			}
			msg, err := x.f.keeper.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				t.Fatal(err)
			}
			return msg
		}
		privateName = read("link", x.appEnv, "db").(*resourcev1.Link).GetPrivateName()
		host = read("variable", x.appEnv, "DB_HOST").(*resourcev1.Variable).GetValue()
		for _, m := range read("network", x.appEnv, "db-link").(*resourcev1.Network).GetMembers() {
			alias = m.GetAlias()
		}
		pin = read("service", x.dbEnv, "shared-db").(*resourcev1.Service).GetApp().GetPostgresPrimaryAddress()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return privateName, host, alias, pin
}

// Ends that come apart (ADR 0134): the blog connected to shared-db while both ran on
// vps-2, so its link holds shared-db's own name, which the link network there
// answers to. A drain of vps-2 moves the blog to web-1, and the drain's own plan
// pins shared-db where it serves, gives the link its private name, has the link
// network answer to that name too, and starts the blog on web-1 only once its path
// is held at both ends: the blog keeps reaching its database. Undoing the drain
// brings the blog back beside shared-db, with the link as it was. On SQLite and
// Postgres.
func TestADrainThatPartsALinkKeepsTheAppsDatabase(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testADrainThatPartsALinkKeepsTheAppsDatabase)
}

func testADrainThatPartsALinkKeepsTheAppsDatabase(t *testing.T, backend store.Backend) {
	x := newAcrossServersWith(t, backend, true)
	ctx := t.Context()
	ch := changeClient(x.b, x.b.origin)
	before := x.connectBeside(t)
	drain := x.planDrain(t)
	name := fleet.LinkedDNSName("shared-db", "production", "data")
	var reasons []string
	for _, n := range drain.GetPlan().GetNotes() {
		reasons = append(reasons, n.GetReason()+": "+n.GetMessage())
	}
	for _, want := range []string{
		"link_apart: blog runs on web-1, where shared-db doesn't, so its link db takes shared-db's private name, " + name + ", and blog restarts with it",
		"port_path_wait: blog starts on web-1 once the private network holds the path of its link db at both ends. One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back",
	} {
		if !slices.Contains(reasons, want) {
			t.Errorf("the drain doesn't say %q: %q", want, reasons)
		}
	}
	if done := applyWithin(t, ch, drain, time.Minute); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the drain ended %v: %v", done.GetState(), done.GetError())
	}
	if got, host, alias, pin := x.linkState(t); got != name || host != name || alias != name || pin != acrossDBAddress {
		t.Errorf("after the drain the link holds %q, %q, %q, pinned at %q", got, host, alias, pin)
	}
	after, err := x.vpsEngine.Client().ContainerOf(ctx, docker.Project(x.dbEnv), "shared-db", 1)
	if err != nil || after.ID != before.ID {
		t.Errorf("pinning shared-db made it again: %v", err)
	}
	key := x.appEnv + "/db"
	x.mu.Lock()
	waited := slices.Contains(x.waited, key)
	x.mu.Unlock()
	if !waited {
		t.Error("the blog started on web-1 without waiting for its path")
	}
	if p := pathOf(x.web.desired(), key); p == nil || p.GetDatabaseAddress() != acrossDBAddress || !slices.Equal(p.GetReaders(), []string{"blog"}) {
		t.Errorf("web-1's path: %v", p)
	}

	// Back: the undo puts the blog beside shared-db and the link as it was; nothing
	// is left open from web-1.
	undone, err := ch.UndoChange(ctx, connect.NewRequest(&dockwellv1.UndoChangeRequest{Id: drain.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if done := applyWithin(t, ch, undone.Msg.GetChange(), time.Minute); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the undo ended %v: %v", done.GetState(), done.GetError())
	}
	if got, host, alias, _ := x.linkState(t); got != "" || host != "shared-db" || alias != "shared-db" {
		t.Errorf("after the undo the link holds %q, %q, %q", got, host, alias)
	}
	x.waitFor(t, "web-1's path to close", func() bool { return pathOf(x.web.desired(), key) == nil })
}

// connectBeside connects the blog to shared-db while both run on vps-2, which
// links them by shared-db's own name through a link network there, and returns
// shared-db's container as it is.
func (x *acrossServers) connectBeside(t *testing.T) *docker.Container {
	t.Helper()
	ctx := t.Context()
	// The test's images keep no data in volumes, so a drain may move the apps; the
	// database stays for its engine.
	x.f.engine.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) { return nil, true })
	res, err := databaseClient(x.b, x.b.origin).ConnectDatabase(ctx, connect.NewRequest(&dockwellv1.ConnectDatabaseRequest{
		Id: "shared-db", Project: "data", App: "blog", AppProject: "tools",
		Sets: map[string]resourcev1.LinkPart{"DB_HOST": resourcev1.LinkPart_LINK_PART_HOST, "DB_PASSWORD": resourcev1.LinkPart_LINK_PART_PASSWORD},
	}))
	if err != nil {
		t.Fatal(err)
	}
	apply(t, changeClient(x.b, x.b.origin), res.Msg.GetChange())
	if name, host, alias, pin := x.linkState(t); name != "" || host != "shared-db" || alias != "shared-db" || pin != "" {
		t.Fatalf("beside shared-db the link holds %q, %q, %q, pinned at %q", name, host, alias, pin)
	}
	c, err := x.vpsEngine.Client().ContainerOf(ctx, docker.Project(x.dbEnv), "shared-db", 1)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// planDrain plans draining vps-2, which moves the blog to web-1.
func (x *acrossServers) planDrain(t *testing.T) *dockwellv1.Change {
	t.Helper()
	return x.planDrainOf(t, x.vpsID)
}

// planDrainOf plans draining a server.
func (x *acrossServers) planDrainOf(t *testing.T, server string) *dockwellv1.Change {
	t.Helper()
	planned, err := changeClient(x.b, x.b.origin).PlanDrainServer(t.Context(), connect.NewRequest(&dockwellv1.PlanDrainServerRequest{ServerIds: []string{server}}))
	if err != nil {
		t.Fatal(err)
	}
	return planned.Msg.GetChange()
}

// Ends that come together (ADR 0134, the review's H2): the blog connected to
// shared-db across servers, so its link holds the private name and has no link
// network. A drain of web-1 puts the blog on vps-2, beside shared-db, and the
// drain's own plan makes the link network there, with shared-db answering to the
// private name, and has the blog join it, so it reaches shared-db by the same name
// with no port path. Undoing the drain puts the blog back on web-1, through its
// path, and the network goes with it. On SQLite and Postgres.
func TestADrainThatBringsAnAppBesideItsDatabaseKeepsItsDatabase(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testADrainThatBringsAnAppBesideItsDatabaseKeepsItsDatabase)
}

func testADrainThatBringsAnAppBesideItsDatabaseKeepsItsDatabase(t *testing.T, backend store.Backend) {
	x := newAcrossServers(t, backend)
	ctx := t.Context()
	x.f.engine.SetImageVolumes(func(context.Context, resource.Ref, []string, string) ([]string, bool) { return nil, true })
	x.connectAcross(t)
	name := fleet.LinkedDNSName("shared-db", "production", "data")
	ch := changeClient(x.b, x.b.origin)
	drain := x.planDrainOf(t, x.webID)
	var reasons []string
	for _, n := range drain.GetPlan().GetNotes() {
		reasons = append(reasons, n.GetReason()+": "+n.GetMessage())
	}
	want := "link_together: blog runs on vps-2 beside shared-db, so it reaches shared-db there on the link network db-link, by the same private name"
	if !slices.Contains(reasons, want) {
		t.Errorf("the drain doesn't say %q: %q", want, reasons)
	}
	if done := applyWithin(t, ch, drain, time.Minute); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the drain ended %v: %v", done.GetState(), done.GetError())
	}
	// On vps-2 the blog is on the link network, and shared-db answers there to the
	// name the blog's values hold.
	blog, err := x.vpsEngine.Client().ContainerOf(ctx, docker.Project(x.appEnv), "blog", 1)
	if err != nil {
		t.Fatalf("the blog doesn't run on vps-2: %v", err)
	}
	var linkNet string
	for n := range blog.NetworkSettings.Networks {
		if strings.HasSuffix(n, "db-link") {
			linkNet = n
		}
	}
	if linkNet == "" {
		t.Fatalf("the blog on vps-2 joins %v, no link network", networksOf(blog))
	}
	db, err := x.vpsEngine.Client().ContainerOf(ctx, docker.Project(x.dbEnv), "shared-db", 1)
	if err != nil {
		t.Fatal(err)
	}
	if ep := db.NetworkSettings.Networks[linkNet]; ep == nil || !slices.Contains(ep.Aliases, name) {
		t.Errorf("shared-db on %s answers to %v, not %s", linkNet, ep, name)
	}
	if _, host, _, _ := x.linkState(t); host != name {
		t.Errorf("DB_HOST holds %q", host)
	}
	key := x.appEnv + "/db"
	x.waitFor(t, "web-1's path to close", func() bool { return pathOf(x.web.desired(), key) == nil })

	// Back: the undo puts the blog on web-1, through its path again.
	undone, err := ch.UndoChange(ctx, connect.NewRequest(&dockwellv1.UndoChangeRequest{Id: drain.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if done := applyWithin(t, ch, undone.Msg.GetChange(), time.Minute); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the undo ended %v: %v", done.GetState(), done.GetError())
	}
	x.waitFor(t, "web-1's path to open again", func() bool { return pathOf(x.web.desired(), key) != nil })
	if _, err := x.webEngine.Client().ContainerOf(ctx, docker.Project(x.appEnv), "blog", 1); err != nil {
		t.Errorf("the blog doesn't run on web-1 again: %v", err)
	}
}
