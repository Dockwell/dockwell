// SPDX-License-Identifier: AGPL-3.0-only

package linkpaths

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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
	}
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
				if err := fill(ctx, tx, rawDecoder{}, &link); err != nil {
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
