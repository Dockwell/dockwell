// SPDX-License-Identifier: AGPL-3.0-only

// Package linkpaths derives the private network's port paths from links whose
// database runs on another server than their app, in another environment (ADR
// 0134): each is the database's one port, open to the link's readers on each
// server the app runs on. A path is no revision of its own: the link and the
// placements it follows are, as fleet ingress's paths follow routes.
package linkpaths

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/store"
)

// Decoder opens a stored spec.
type Decoder interface {
	Decode(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) (proto.Message, error)
}

// Link is a link whose database and app run in different environments, as the
// private network carries it: where each end runs, and what the path opens.
type Link struct {
	// Key is "<app environment ID>/<link name>", and Name the link's own.
	Key, Name string
	// AppEnvironment is the app's environment, by ID, and Readers the app's
	// services that read the link, by name.
	AppEnvironment string
	Readers        []string
	// ReaderIDs are the readers' service IDs, in Readers' order.
	ReaderIDs []string
	// AppServers are the servers the readers run on, by ID.
	AppServers []string
	// DatabaseEnvironment and DatabaseService are the database's, DatabaseID its
	// service's ID, and DatabaseServers the servers it runs on.
	DatabaseEnvironment, DatabaseService string
	DatabaseID                           string
	DatabaseServers                      []string
	// Address is the database's pinned address on its environment's bridge, and
	// Port the one it listens on in its container.
	Address string
	Port    uint32
	// PrivateName is the name the link's values hold, empty for one that holds
	// the need's name.
	PrivateName string
	Engine      resourcev1.LinkEngine
	// Sets are the names the link sets in the app's environment.
	Sets []string
	// Unreadable says Dockwell couldn't read the link this time: it's the link as
	// last read, kept so its reach says why its path closed, and opens no path.
	Unreadable bool
}

// Skipped is a link Links couldn't read, by its key, and why.
type Skipped struct {
	Key string
	Err error
}

// Across says the link's two ends run on different servers.
func (l Link) Across() bool {
	return len(l.DatabaseServers) == 1 && slices.ContainsFunc(l.AppServers, func(s string) bool { return s != l.DatabaseServers[0] })
}

// Carried says the private network carries the link through a port path: it's a
// PostgreSQL link, the engine slice 1 carries, across servers, and its database
// keeps its address.
func (l Link) Carried() bool {
	return !l.Unreadable && l.Engine == resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL && l.Across() && l.Address != "" && len(l.Readers) > 0
}

// Links reads every link whose database is in another environment than its app.
// One that can't be read is skipped, and named in skipped with why, so it
// doesn't hold every other link's path back (the review's L2).
func Links(ctx context.Context, tx *store.Tx, decoder Decoder) (out []Link, skipped []Skipped, err error) {
	rows, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		if row.Spec == nil {
			continue
		}
		msg, err := decoder.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
		if err != nil {
			skipped = append(skipped, Skipped{Key: row.Scope + "/" + row.Name, Err: fmt.Errorf("link %s in %s: %w", row.Name, row.Scope, err)})
			continue
		}
		l, ok := msg.(*resourcev1.Link)
		if !ok || l.GetMeetsEnvironment() == "" || l.GetMeetsEnvironment() == row.Scope || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED ||
			l.GetReplicaServer() != "" || l.GetService() == "" {
			continue
		}
		link := Link{
			Key: row.Scope + "/" + row.Name, Name: row.Name, AppEnvironment: row.Scope,
			DatabaseEnvironment: l.GetMeetsEnvironment(), DatabaseService: l.GetService(),
			PrivateName: l.GetPrivateName(), Engine: l.GetEngine(),
		}
		for _, set := range l.GetSets() {
			link.Sets = append(link.Sets, set.GetName())
		}
		if err := fill(ctx, tx, decoder, &link); err != nil {
			skipped = append(skipped, Skipped{Key: link.Key, Err: fmt.Errorf("link %s in %s: %w", row.Name, row.Scope, err)})
			continue
		}
		out = append(out, link)
	}
	slices.SortFunc(out, func(a, b Link) int { return strings.Compare(a.Key, b.Key) })
	return out, skipped, nil
}

// fill reads where a link's ends run: its database's pinned address and servers,
// and its readers and theirs.
func fill(ctx context.Context, tx *store.Tx, decoder Decoder, link *Link) error {
	db, err := tx.GetResource(ctx, "service", link.DatabaseEnvironment, link.DatabaseService)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if db.Spec != nil {
		msg, err := decoder.Decode(ctx, tx, store.InRevision(db.ID, db.Kind, db.Revision), db.Spec)
		if err != nil {
			return err
		}
		if svc, ok := msg.(*resourcev1.Service); ok {
			link.Address = svc.GetApp().GetPostgresPrimaryAddress()
		}
	}
	link.Port = PortOf(link.Engine)
	ids := []string{db.ID}
	services, err := tx.ListResources(ctx, link.AppEnvironment, "service")
	if err != nil {
		return err
	}
	readers := map[string]string{}
	for _, r := range services {
		if r.Spec == nil {
			continue
		}
		msg, err := decoder.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		if svc, ok := msg.(*resourcev1.Service); ok && ReadsAny(svc, link.Sets) {
			readers[r.ID] = r.Name
			ids = append(ids, r.ID)
		}
	}
	deps, err := tx.LatestDeployments(ctx, ids)
	if err != nil {
		return err
	}
	link.DatabaseID, link.DatabaseServers = db.ID, servers(deps[db.ID])
	ids = ids[1:]
	slices.SortFunc(ids, func(a, b string) int { return strings.Compare(readers[a], readers[b]) })
	for _, id := range ids {
		link.Readers = append(link.Readers, readers[id])
		link.ReaderIDs = append(link.ReaderIDs, id)
		for _, s := range servers(deps[id]) {
			if !slices.Contains(link.AppServers, s) {
				link.AppServers = append(link.AppServers, s)
			}
		}
	}
	slices.Sort(link.AppServers)
	return nil
}

func servers(deps []store.Deployment) []string {
	var out []string
	for i := range deps {
		if d := &deps[i]; d.State != store.DeploymentSuperseded && !slices.Contains(out, d.Server) {
			out = append(out, d.Server)
		}
	}
	slices.Sort(out)
	return out
}

// PortOf is the port a link's database listens on in its container.
func PortOf(engine resourcev1.LinkEngine) uint32 {
	kinds := map[resourcev1.LinkEngine]dockwellv1.DatabaseEngine{
		resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL: dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL,
		resourcev1.LinkEngine_LINK_ENGINE_MYSQL:      dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL,
		resourcev1.LinkEngine_LINK_ENGINE_MARIADB:    dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB,
		resourcev1.LinkEngine_LINK_ENGINE_REDIS:      dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS,
		resourcev1.LinkEngine_LINK_ENGINE_VALKEY:     dockwellv1.DatabaseEngine_DATABASE_ENGINE_VALKEY,
		resourcev1.LinkEngine_LINK_ENGINE_MONGODB:    dockwellv1.DatabaseEngine_DATABASE_ENGINE_MONGODB,
		resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE: dockwellv1.DatabaseEngine_DATABASE_ENGINE_CLICKHOUSE,
	}
	if e := database.Of(kinds[engine]); e != nil {
		return e.Port
	}
	return 0
}

// ReadsAny reports a service that uses one of an environment's names.
func ReadsAny(s *resourcev1.Service, names []string) bool {
	for _, uses := range []map[string]string{s.GetVariables(), s.GetSecrets()} {
		for as, name := range uses {
			if slices.Contains(names, cmp.Or(name, as)) {
				return true
			}
		}
	}
	return false
}

// Paths are each server's port paths: for each link the private network
// carries, one for each server the app runs on but the database's, from the app
// environment's bridge there, as its agent advertises it. A server where the app
// environment has no bridge yet has no path, and the link's plan makes one.
func Paths(links []Link, networks map[string][]*agentv1.MeshNetwork) map[string][]*agentv1.MeshPortPath {
	out := map[string][]*agentv1.MeshPortPath{}
	for i := range links {
		l := &links[i]
		if !l.Carried() {
			continue
		}
		dbServer := l.DatabaseServers[0]
		for _, server := range l.AppServers {
			if server == dbServer {
				continue
			}
			subnet := SubnetOf(networks[server], l.AppEnvironment)
			if subnet == "" {
				continue
			}
			p := &agentv1.MeshPortPath{
				Key: l.Key, AppServer: server, AppSubnet: subnet, AppScope: l.AppEnvironment, Readers: slices.Clone(l.Readers),
				DatabaseServer: dbServer, DatabaseAddress: l.Address, Port: l.Port, DatabaseScope: l.DatabaseEnvironment,
				DatabaseService: l.DatabaseService, PrivateName: l.PrivateName,
			}
			out[server] = append(out[server], p)
			out[dbServer] = append(out[dbServer], proto.CloneOf(p))
		}
	}
	return out
}

// SubnetOf is an environment's bridge on a server, as its agent advertises it:
// the first, where there are several.
func SubnetOf(networks []*agentv1.MeshNetwork, env string) string {
	var best netip.Prefix
	for _, n := range networks {
		p, err := netip.ParsePrefix(n.GetSubnet())
		if err == nil && n.GetScope() == env && (!best.IsValid() || p.Addr().Less(best.Addr())) {
			best = p
		}
	}
	if !best.IsValid() {
		return ""
	}
	return best.String()
}
