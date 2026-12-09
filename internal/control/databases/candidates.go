// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// linkKind is the kind a link is, which says who shares a server (ADR 0084).
const linkKind = "link"

// pinnedApart reports a service a catalog install's pin keeps in a file of its own,
// as it does what a need's new one from the catalog added (CatalogPin.needs), so the
// app's upgrades leave it as it ran.
//
// pinnable reports the entry's own service for a need of its name, which the plan
// that first shares it pins apart from the app, so the app's upgrades leave it as it
// runs (ADR 0084).
func pinnedApart(pin *resourcev1.CatalogPin, service string, engine catalogv1.Engine) (kept, pinnable bool) {
	key, ok := catalog.NeedOf(pin, service, engine)
	if !ok {
		return false, false
	}
	kept = len(pin.GetNeeds()[key].GetFile()) > 0
	return kept, !kept && len(pin.GetFile()) > 0
}

// Candidates are the database servers Dockwell runs, as ways to meet an app's need
// (ADR 0084): each with its engine, the version it says of itself where a reading
// says it, its server, what its reading lists, the projects whose apps link to it
// already, and a service outside it that signs in as its administrator, where one
// does, which keeps it from being shared.
func (h *Handler) Candidates(ctx context.Context) ([]catalog.Candidate, error) {
	list, err := h.listWith(ctx, true)
	if err != nil {
		return nil, err
	}
	h.read(ctx, list)
	var out []catalog.Candidate
	// A database on another server is checked against the private network as it
	// stands, read once for all of them, when a choice first asks (ADR 0134).
	var meshOnce sync.Once
	var meshRead *dockwellv1.GetServerMeshResponse
	across := func(c catalog.Candidate, db *resourcev1.Service) func(string, []string, string) catalog.Across {
		return func(app string, servers []string, entryNetwork string) catalog.Across {
			meshOnce.Do(func() { meshRead, _ = h.meshNow(ctx) })
			check := h.crossReach(ctx, meshRead, c, db, app, servers, nil, entryNetwork, false)
			return catalog.Across{Block: check.block, Why: check.why, Reach: check.reach, Address: check.address, PrivateName: privateName(c, "")}
		}
	}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		names := map[string][2]string{} // by environment ID: its project's and its own name
		projectIDs := map[string]string{}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				names[e.ID] = [2]string{p.Name, e.Name}
				projectIDs[e.ID] = p.ID
			}
		}
		shared := map[string][]string{}    // by environment ID and service: the projects linking to it
		sharedIDs := map[string][]string{} // and by ID
		links, err := tx.ListKind(ctx, linkKind)
		if err != nil {
			return err
		}
		var stored []store.StoredSpec
		var live []store.Resource
		for _, r := range links {
			if r.Spec != nil {
				stored = append(stored, store.StoredSpec{At: store.InRevision(r.ID, r.Kind, r.Revision), Spec: r.Spec})
				live = append(live, r)
			}
		}
		decoded, _, err := h.keeper.DecodeEach(ctx, tx, stored)
		if err != nil {
			return err
		}
		for i, spec := range decoded {
			r := live[i]
			if l, ok := spec.(*resourcev1.Link); ok && l.GetMeetsEnvironment() != "" {
				key := l.GetMeetsEnvironment() + "/" + l.GetService()
				if p := names[r.Scope][0]; p != "" && !slices.Contains(shared[key], p) {
					shared[key] = append(shared[key], p)
					sharedIDs[key] = append(sharedIDs[key], projectIDs[r.Scope])
				}
			}
		}
		for _, p := range list {
			db := p.db
			env := p.ref.Scope
			c := catalog.Candidate{
				ServiceID: db.GetId(), Service: p.ref.Name,
				Project: names[env][0], Environment: names[env][1], ProjectID: projectIDs[env], EnvironmentID: env,
				Engine: catalogv1.Engine(db.GetEngine()), Version: db.GetVersion(),
				Port: db.GetPort(), SharedWith: shared[env+"/"+p.ref.Name], SharedWithIDs: sharedIDs[env+"/"+p.ref.Name],
				JoinsInPlace: len(p.servers) > 0, Unguarded: p.unguarded, Unprefixed: p.unprefixed,
			}
			// A database a catalog install brings in its app's file follows that app's
			// upgrades; one installed as a database of its own is its own, and so is one
			// a need's new one from the catalog added, which the install's pin keeps as
			// it ran.
			if c.Engine == catalogv1.Engine_ENGINE_CLICKHOUSE {
				c.Port, c.NativePort = db.GetHttpPort(), db.GetPort()
				c.ClickHousePasswordUnverified = !slices.ContainsFunc(db.GetReadings(), func(r *dockwellv1.DatabaseReading) bool {
					return r.GetUnread() == "" && r.GetClickhousePasswordVerified()
				})
			}
			if c.Engine == catalogv1.Engine_ENGINE_MONGODB {
				app := p.spec.GetApp()
				direct := database.MongoDirectCommand(app)
				if !direct || !database.MongoRouterCommand(app.GetCommand()) {
					topology, err := tx.MongoTopology(ctx, c.ServiceID)
					if err != nil && !errors.Is(err, store.ErrNotFound) {
						return err
					}
					c.MongoReplicaSet = topology.ReplicaSet
					c.MongoTopologyUnknown = !direct && (err != nil || topology.Revision != p.revision)
				}
			}
			pin := p.pin
			ownCatalog := pin.GetCatalog() == "" || snapshot.IsSource(pin.GetRepository(), pin.GetPath())
			entry := pin.GetEntry()
			c.OwnCatalogDatabase = ownCatalog && catalog.StandaloneDatabase(entry)
			if entry != "" && !c.OwnCatalogDatabase {
				kept, pinnable := pinnedApart(pin, p.ref.Name, c.Engine)
				if !kept {
					c.PartOf, c.Pinnable, c.PartOfRelease = entry, pinnable, pin.GetRelease()
					if !ownCatalog && len(db.GetBeside()) == 0 {
						repo := strings.TrimSuffix(strings.TrimRight(strings.TrimPrefix(pin.GetRepository(), "https://"), "/"), ".git")
						c.SingleServiceCatalog = pin.GetCatalog() + " (" + strings.TrimRight(repo, "/") + ")"
					}
				}
			}
			for i := range p.servers {
				s := &p.servers[i]
				c.Servers, c.ServerNames = append(c.Servers, s.ID), append(c.ServerNames, s.Name)
				sess, connected := h.agents.Session(s.ID)
				if !connected {
					c.ServerNotConnected = true
				}
				if !connected || !sess.Links() {
					c.JoinsInPlace = false
				}
			}
			// A Redis or Valkey keeps its apps apart only where every user on it that can
			// sign in, but a default that asks a password, is one Dockwell made with a key
			// prefix: a user's rules can't say it keeps to its keys, whoever made it, so any
			// other counts as reaching every one; and a server whose users can't be read
			// counts as not, so the choice never promises what it can't see.
			read := false
			for _, r := range db.GetReadings() {
				if r.GetUnread() != "" {
					continue
				}
				read = len(r.GetUsers()) > 0
				for _, u := range r.GetUsers() {
					switch {
					case !u.GetCanSignIn():
					case u.GetName() == "default":
						c.Unprefixed = c.Unprefixed || u.GetNoPassword()
					default:
						c.Unprefixed = c.Unprefixed || !slices.Contains(p.prefixed, u.GetName())
					}
				}
				c.MongoReplicaSet = c.MongoReplicaSet || r.GetReplicaSet() != ""
				if r.GetVersion() != "" {
					c.Version = r.GetVersion()
				}
				for _, d := range r.GetDatabases() {
					c.Databases = append(c.Databases, d.GetName())
					if c.Sizes == nil {
						c.Sizes = map[string]int64{}
					}
					c.Sizes[d.GetName()] = d.GetSizeBytes()
				}
				for _, u := range r.GetUsers() {
					c.Users = append(c.Users, u.GetName())
				}
				break
			}
			if catalog.KeyValue(c.Engine) && !read {
				c.Unprefixed = true
			}
			// The administrator's secret: what else uses it signs in as the administrator.
			if secret := db.GetPasswordSecret(); secret != "" {
				users, err := tx.UsersOf(ctx, env, string(variable.SecretKind), secret)
				if err != nil {
					return err
				}
				for i := range users {
					u := &users[i]
					if u.Kind == "service" && (u.Scope != env || u.Name != p.ref.Name) {
						c.AdministeredBy = u.Name
						break
					}
					if c.Engine == catalogv1.Engine_ENGINE_CLICKHOUSE && u.Kind == string(variable.SecretKind) {
						readers, err := tx.UsersOf(ctx, u.Scope, u.Kind, u.Name)
						if err != nil {
							return err
						}
						if j := slices.IndexFunc(readers, func(a store.Using) bool {
							return a.Kind == "service" && (a.Scope != env || a.Name != p.ref.Name)
						}); j >= 0 {
							c.AdministeredBy = readers[j].Name
							break
						}
					}
				}
			}
			if c.Engine == catalogv1.Engine_ENGINE_CLICKHOUSE && c.AdministeredBy == "" {
				c.AdministeredBy, err = h.clickHouseLiteralClient(ctx, tx, p)
				if err != nil {
					return err
				}
			}
			if catalog.CarriesAcross(c.Engine) && len(c.Servers) == 1 && h.portMesh != nil {
				c.Across = across(c, p.spec)
			}
			out = append(out, c)
		}
		return nil
	})
	return out, err
}
