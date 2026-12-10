// SPDX-License-Identifier: AGPL-3.0-only

package linkpaths

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPathsFollowLinksAndPlacements(t *testing.T) {
	link := Link{
		Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"blog", "worker"}, AppServers: []string{"s1", "s3"},
		DatabaseEnvironment: "env_DATA", DatabaseService: "shared-db", DatabaseServers: []string{"s2"},
		Address: "10.112.16.10", Port: 5432, PrivateName: "shared-db.production.data.dockwell.internal",
		Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
	}
	networks := map[string][]*agentv1.MeshNetwork{
		"s1": {{Scope: "env_OTHER", Subnet: "10.112.0.0/26"}, {Scope: "env_APP", Subnet: "10.112.0.64/26"}},
		"s2": {{Scope: "env_DATA", Subnet: "10.112.16.0/26"}},
	}
	got := Paths([]Link{link}, networks)
	if len(got["s1"]) != 1 || len(got["s2"]) != 1 || len(got["s3"]) != 0 {
		t.Fatalf("paths: %v", got)
	}
	p := got["s1"][0]
	if p.GetAppServer() != "s1" || p.GetAppSubnet() != "10.112.0.64/26" || p.GetAppScope() != "env_APP" || p.GetDatabaseServer() != "s2" ||
		p.GetDatabaseAddress() != "10.112.16.10" || p.GetPort() != 5432 || p.GetDatabaseScope() != "env_DATA" || p.GetDatabaseService() != "shared-db" ||
		len(p.GetReaders()) != 2 || p.GetPrivateName() != link.PrivateName || p.GetKey() != "env_APP/db" {
		t.Fatalf("the app's end: %v", p)
	}

	// On the database's own server, the link network carries it: no path.
	beside := link
	beside.AppServers = []string{"s2"}
	if got := Paths([]Link{beside}, networks); len(got) != 0 {
		t.Fatalf("a reader beside its database: %v", got)
	}
	// An unsupported engine, an unpinned database or a cache still holding
	// its local alias can't serve a remote reader.
	for _, l := range []Link{
		func() Link { l := link; l.Engine = resourcev1.LinkEngine_LINK_ENGINE_UNSPECIFIED; return l }(),
		func() Link {
			l := link
			l.Engine = resourcev1.LinkEngine_LINK_ENGINE_REDIS
			l.PrivateName = ""
			return l
		}(),
		func() Link { l := link; l.Address = ""; return l }(),
		func() Link { l := link; l.DatabaseServers = []string{"s2", "s3"}; return l }(),
	} {
		if got := Paths([]Link{l}, networks); len(got) != 0 {
			t.Fatalf("%+v opened %v", l, got)
		}
	}
	if PortOf(resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL) != 5432 {
		t.Fatal("PostgreSQL's port")
	}
	for _, engine := range []resourcev1.LinkEngine{resourcev1.LinkEngine_LINK_ENGINE_REDIS, resourcev1.LinkEngine_LINK_ENGINE_VALKEY} {
		cache := link
		cache.Engine, cache.Port = engine, 6380
		got := Paths([]Link{cache}, networks)
		if len(got["s1"]) != 1 || len(got["s2"]) != 1 || got["s1"][0].GetPort() != 6380 {
			t.Errorf("%s custom port: %v", engine, got)
		}
		cache.Staged = true
		got = Paths([]Link{cache}, networks)
		if len(got["s1"]) != 1 || len(got["s2"]) != 1 || got["s1"][0].GetPrivateName() != "" ||
			got["s1"][0].GetDatabaseAddress() != cache.Address {
			t.Errorf("%s exposed the cache's name before cutover or never opened its check: %v", engine, got)
		}
	}
}

func TestCachePathFollowsTheSourceUntilItStopsAndHidesTheStagedName(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx, now := t.Context(), time.Now()
		const name, oldIP, newIP = "cache.production.data.dockwell.internal", "10.112.16.4", "10.112.32.4"
		move := revision.FleetMove{
			Source: "srv_from", Target: "srv_to",
			CacheUsers: []resource.Ref{{Kind: "database.user", Scope: "env_DB", Name: "reader"}},
		}
		plan, err := json.Marshal(revision.Plan{FleetMove: &move})
		if err != nil {
			t.Fatal(err)
		}
		spec := func(ip string) *resourcev1.Service {
			return &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image: "redis:8.2", PostgresPrimaryAddress: ip,
			}}}
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			for _, server := range []string{"srv_reader", move.Source, move.Target} {
				if err := tx.CreateServer(ctx, store.Server{ID: server, Name: server, CertSerial: server, CreatedAt: now, CertNotAfter: now}); err != nil {
					return err
				}
			}
			for _, c := range []store.Change{
				{ID: "chg_link", Summary: "link", Actor: "test", State: store.ChangeApplied, Fingerprint: "1", Plan: []byte("{}"), CreatedAt: now},
				{ID: "chg_move", Summary: "move", Actor: "test", State: store.ChangeApplying, Fingerprint: "2", Plan: plan, CreatedAt: now},
			} {
				if err := tx.CreateChange(ctx, c); err != nil {
					return err
				}
			}
			for _, fixture := range []struct {
				row           store.NewRevision
				spec          proto.Message
				server, state string
			}{
				{store.NewRevision{ID: "svc_cache", Name: "cache", Scope: "env_DB", Kind: "service", Change: "chg_link"}, spec(oldIP), move.Source, store.DeploymentLive},
				{store.NewRevision{ID: "svc_cache", Name: "cache", Scope: "env_DB", Kind: "service", Change: "chg_move"}, spec(newIP), move.Target, store.DeploymentPending},
				{store.NewRevision{ID: "svc_reader", Name: "reader", Scope: "env_APP", Kind: "service", Change: "chg_link"}, &resourcev1.Service{Variables: map[string]string{"CACHE": "HOST"}}, "srv_reader", store.DeploymentLive},
				{store.NewRevision{ID: "lnk_cache", Name: "cache", Scope: "env_APP", Kind: "link", Change: "chg_link"}, &resourcev1.Link{
					Service: "cache", MeetsEnvironment: "env_DB", Engine: resourcev1.LinkEngine_LINK_ENGINE_REDIS, PrivateName: name,
					Sets: []*resourcev1.LinkSet{{Name: "HOST"}},
				}, "", ""},
			} {
				row := fixture.row
				row.At = now
				var err error
				if row.Spec, err = proto.Marshal(fixture.spec); err != nil {
					return err
				}
				rev, err := tx.AddRevision(ctx, row)
				if err != nil {
					return err
				}
				if fixture.server == "" {
					continue
				}
				if err := tx.PlaceRevision(ctx, row.ID, rev.Revision, []string{fixture.server}, now); err != nil {
					return err
				}
				if err := tx.SetDeploymentState(ctx, store.Deployment{ResourceID: row.ID, Revision: rev.Revision, Server: fixture.server, State: fixture.state, UpdatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		want := func(address string, staged bool) {
			t.Helper()
			if err := db.View(ctx, func(tx *store.Tx) error {
				got, skipped, err := Links(ctx, tx, rawDecoder{})
				if err != nil {
					return err
				}
				if len(skipped) != 0 || len(got) != 1 || got[0].Address != address || got[0].Staged != staged {
					t.Fatalf("cache path = %+v, skipped %v, want address %q (staged %t)", got, skipped, address, staged)
				}
				paths := Paths(got, map[string][]*agentv1.MeshNetwork{"srv_reader": {{Scope: "env_APP", Subnet: "10.112.0.0/26"}}})
				if address == "" {
					if len(paths) != 0 {
						t.Fatalf("the failed destination still has paths: %v", paths)
					}
					return nil
				}
				dns := name
				if staged {
					dns = ""
				}
				rendered := paths["srv_reader"]
				if len(rendered) != 1 || rendered[0].GetDatabaseAddress() != address || rendered[0].GetPrivateName() != dns {
					t.Fatalf("reader path = %v, want address %s and name %q", rendered, address, dns)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		want(oldIP, false)
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.Supersede(ctx, "svc_cache", move.Source, 2, now)
		}); err != nil {
			t.Fatal(err)
		}
		want(newIP, true)
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, "chg_move", store.ChangeFailed, "reader check refused", time.Time{})
		}); err != nil {
			t.Fatal(err)
		}
		want("", true)
	})
}

// rawDecoder reads a stored spec as its kind's message, as the control plane's
// decoder does with nothing sealed.
type rawDecoder struct{}

func (rawDecoder) Decode(_ context.Context, _ *store.Tx, at store.SpecAt, stored []byte) (proto.Message, error) {
	var msg proto.Message = &resourcev1.Service{}
	if at.Kind == "link" {
		msg = &resourcev1.Link{}
	}
	return msg, proto.Unmarshal(stored, msg)
}

// A link that can't be read is skipped, and named, and the others are read, so one
// bad row never holds every server's paths back (the review's L2).
func TestALinkThatCantBeReadIsSkipped(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		now := time.Now()
		good, err := proto.Marshal(&resourcev1.Link{Service: "shared-db", MeetsEnvironment: "env_DATA", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "links", Actor: "tests", State: store.ChangeApplied, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			for _, r := range []store.NewRevision{
				{Kind: "link", Scope: "env_APP", Name: "db", ID: "lnk_good", Spec: good},
				{Kind: "link", Scope: "env_APP", Name: "broken", ID: "lnk_bad", Spec: []byte{0xff, 0xff, 0xff}},
			} {
				r.Change, r.At = "chg_1", now
				if _, err := tx.AddRevision(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_ = db.View(ctx, func(tx *store.Tx) error {
			links, skipped, err := Links(ctx, tx, rawDecoder{})
			if err != nil {
				t.Fatal(err)
			}
			if len(links) != 1 || links[0].Key != "env_APP/db" {
				t.Errorf("the links read: %+v", links)
			}
			if len(skipped) != 1 || skipped[0].Key != "env_APP/broken" || !strings.Contains(skipped[0].Err.Error(), "link broken in env_APP") {
				t.Errorf("the links skipped: %v", skipped)
			}
			return nil
		})
	})
}

func TestClickHouseUsesBothPortsAcrossServers(t *testing.T) {
	link := Link{
		Key: "env_APP/db", Engine: resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE,
		AppEnvironment: "env_APP", Readers: []string{"app"}, AppServers: []string{"srv_APP"},
		DatabaseEnvironment: "env_DB", DatabaseService: "db", DatabaseServers: []string{"srv_DB"},
		Address: "10.112.16.4", Port: 8123, NativePort: 9000,
	}
	networks := map[string][]*agentv1.MeshNetwork{"srv_APP": {{Scope: "env_APP", Subnet: "10.112.0.0/24"}}}
	for _, same := range []bool{false, true} {
		if same {
			link.DatabaseEnvironment = link.AppEnvironment
		}
		got := Paths([]Link{link}, networks)
		app, db := got["srv_APP"], got["srv_DB"]
		if len(app) != 2 || app[0].GetPort() != 8123 || app[1].GetPort() != 9000 ||
			app[0].GetKey() != link.Key || app[1].GetKey() != link.Key+":9000" {
			t.Fatalf("app policy (same environment %v): %v", same, app)
		}
		if same && len(db) != 0 || !same && len(db) != 2 {
			t.Fatalf("database policy (same environment %v): %v", same, db)
		}
	}
}

func TestAMongoReplicaSetHasNoPortPath(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx, now := t.Context(), time.Now()
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_mongo", Summary: "MongoDB", Actor: "tests", State: store.ChangeApplied, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			for name, cmd := range map[string][]string{"replica": {"mongod", "--replSet", "rs0"}, "router": {"mongos", "--config", "/etc/mongos.conf"}} {
				svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "mongo:8.0", Command: cmd, PostgresPrimaryAddress: "10.112.16.10",
				}}}
				raw, err := proto.Marshal(svc)
				if err != nil {
					return err
				}
				if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "svc_" + name, Scope: "env_DB", Kind: "service", Name: name, Spec: raw, Change: "chg_mongo", At: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			for name, want := range map[string]string{"replica": "", "router": "10.112.16.10"} {
				link := Link{Engine: resourcev1.LinkEngine_LINK_ENGINE_MONGODB, DatabaseEnvironment: "env_DB", DatabaseService: name}
				if err := fill(ctx, tx, rawDecoder{}, &link, nil); err != nil {
					return err
				}
				if link.Address != want {
					t.Errorf("%s address = %q, want %q", name, link.Address, want)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// A link within one environment to a database that isn't pinned yet, as one an
// install made beside an app on several servers, may take the address its server
// reports; one across environments, or one whose topology keeps its readers beside
// it, may not (ADR 0134).
func TestAnUnpinnedDatabaseWithinItsEnvironmentIsObserved(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx, now := t.Context(), time.Now()
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_db", Summary: "Databases", Actor: "tests", State: store.ChangeApplied, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			for name, image := range map[string]string{"maria": "mariadb:11.4", "replica": "mongo:8.0"} {
				app := &resourcev1.Container{Image: image}
				if name == "replica" {
					app.Command = []string{"mongod", "--replSet", "rs0"}
				}
				raw, err := proto.Marshal(&resourcev1.Service{Runs: &resourcev1.Service_App{App: app}})
				if err != nil {
					return err
				}
				if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "svc_" + name, Scope: "env_APP", Kind: "service", Name: name, Spec: raw, Change: "chg_db", At: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			for _, c := range []struct {
				name, env string
				engine    resourcev1.LinkEngine
				want      bool
			}{
				{"maria", "env_APP", resourcev1.LinkEngine_LINK_ENGINE_MARIADB, true},
				{"maria", "env_OTHER", resourcev1.LinkEngine_LINK_ENGINE_MARIADB, false},
				{"replica", "env_APP", resourcev1.LinkEngine_LINK_ENGINE_MONGODB, false},
			} {
				link := Link{Engine: c.engine, AppEnvironment: c.env, DatabaseEnvironment: "env_APP", DatabaseService: c.name}
				if err := fill(ctx, tx, rawDecoder{}, &link, nil); err != nil {
					return err
				}
				if link.Observed != c.want || link.Address != "" {
					t.Errorf("%s read from %s: observed %t, address %q", c.name, c.env, link.Observed, link.Address)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// A PostgreSQL link within one environment, by the private name, is read too, so
// its readers on other servers are checked at the address its database serves at,
// as every other engine's are (the review's M4). One by the need's name isn't.
func TestAPostgreSQLLinkWithinAnEnvironmentIsRead(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx, now := t.Context(), time.Now()
		spec := func(m proto.Message) []byte {
			raw, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		sets := []*resourcev1.LinkSet{{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "links", Actor: "tests", State: store.ChangeApplied, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			for _, r := range []store.NewRevision{
				{Kind: "link", Scope: "env_APP", Name: "db", ID: "lnk_named", Spec: spec(&resourcev1.Link{
					Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, PrivateName: "db.production.dockwell.internal", Sets: sets,
				})},
				{Kind: "link", Scope: "env_APP", Name: "local", ID: "lnk_local", Spec: spec(&resourcev1.Link{
					Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, Sets: sets,
				})},
				{Kind: "service", Scope: "env_APP", Name: "db", ID: "svc_db", Spec: spec(&resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}})},
			} {
				r.Change, r.At = "chg_1", now
				if _, err := tx.AddRevision(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		_ = db.View(ctx, func(tx *store.Tx) error {
			links, _, err := Links(ctx, tx, rawDecoder{})
			if err != nil {
				t.Fatal(err)
			}
			if len(links) != 1 || links[0].Key != "env_APP/db" || !links[0].Observed || !links[0].SameEnvironment() || links[0].Port != 5432 {
				t.Errorf("the links read: %+v", links)
			}
			return nil
		})
	})
}

// A cache within its readers' environment with no pin, as an install made one,
// whose fleet move failed: the move withdraws its address, and what its server
// reports doesn't bring it back, as the cache's move decides it while staged.
func TestAFailedCacheMoveIsntObserved(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx, now := t.Context(), time.Now()
		move := revision.FleetMove{
			Source: "srv_from", Target: "srv_to",
			CacheUsers: []resource.Ref{{Kind: "database.user", Scope: "env_APP", Name: "reader"}},
		}
		plan, err := json.Marshal(revision.Plan{FleetMove: &move})
		if err != nil {
			t.Fatal(err)
		}
		cache := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "redis:8.2"}}}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			for _, server := range []string{"srv_reader", move.Source, move.Target} {
				if err := tx.CreateServer(ctx, store.Server{ID: server, Name: server, CertSerial: server, CreatedAt: now, CertNotAfter: now}); err != nil {
					return err
				}
			}
			for _, c := range []store.Change{
				{ID: "chg_link", Summary: "link", Actor: "test", State: store.ChangeApplied, Fingerprint: "1", Plan: []byte("{}"), CreatedAt: now},
				{ID: "chg_move", Summary: "move", Actor: "test", State: store.ChangeFailed, Fingerprint: "2", Plan: plan, CreatedAt: now},
			} {
				if err := tx.CreateChange(ctx, c); err != nil {
					return err
				}
			}
			for _, fixture := range []struct {
				row           store.NewRevision
				spec          proto.Message
				server, state string
			}{
				{store.NewRevision{ID: "svc_cache", Name: "cache", Scope: "env_APP", Kind: "service", Change: "chg_link"}, cache, move.Source, store.DeploymentSuperseded},
				{store.NewRevision{ID: "svc_cache", Name: "cache", Scope: "env_APP", Kind: "service", Change: "chg_move"}, cache, move.Target, store.DeploymentFailed},
				{store.NewRevision{ID: "svc_reader", Name: "reader", Scope: "env_APP", Kind: "service", Change: "chg_link"}, &resourcev1.Service{Variables: map[string]string{"CACHE": "HOST"}}, "srv_reader", store.DeploymentLive},
				{store.NewRevision{ID: "lnk_cache", Name: "cache", Scope: "env_APP", Kind: "link", Change: "chg_link"}, &resourcev1.Link{
					Service: "cache", Engine: resourcev1.LinkEngine_LINK_ENGINE_REDIS, PrivateName: "cache.production.dockwell.internal",
					Sets: []*resourcev1.LinkSet{{Name: "HOST"}},
				}, "", ""},
			} {
				row := fixture.row
				row.At = now
				var err error
				if row.Spec, err = proto.Marshal(fixture.spec); err != nil {
					return err
				}
				rev, err := tx.AddRevision(ctx, row)
				if err != nil {
					return err
				}
				if fixture.server == "" {
					continue
				}
				if err := tx.PlaceRevision(ctx, row.ID, rev.Revision, []string{fixture.server}, now); err != nil {
					return err
				}
				if err := tx.SetDeploymentState(ctx, store.Deployment{ResourceID: row.ID, Revision: rev.Revision, Server: fixture.server, State: fixture.state, UpdatedAt: now}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, skipped, err := Links(ctx, tx, rawDecoder{})
			if err != nil {
				return err
			}
			if len(skipped) != 0 || len(got) != 1 || !got[0].Staged || got[0].Address != "" || got[0].Observed {
				t.Fatalf("the failed move's cache: %+v, skipped %v", got, skipped)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
