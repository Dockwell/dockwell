// SPDX-License-Identifier: AGPL-3.0-only

// Package linkpaths derives the private network's port paths from links whose
// database runs on another server than their app (ADR 0134): each port opens
// to the link's readers in another environment, and is checked from each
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
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/revision"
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
	Address    string
	Port       uint32
	NativePort uint32
	// PrivateName is the name the link's values hold, empty for one that holds
	// the need's name.
	PrivateName string
	// Staged opens the reader path while the cache is still missing from DNS.
	Staged bool
	Engine resourcev1.LinkEngine
	// Sets are the names the link sets in the app's environment.
	Sets []string
	// Unreadable says Dockwell couldn't read the link this time: it's the link as
	// last read, kept so its reach says why its path closed, and opens no path.
	Unreadable bool
	// Observed says a link within one environment whose database isn't pinned,
	// as one an install made new beside an app on several servers, may take the
	// address its server reports it at as Address (ADR 0134).
	Observed bool `json:",omitempty"`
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

// SameEnvironment says the link uses the environment's own network.
func (l Link) SameEnvironment() bool { return l.AppEnvironment == l.DatabaseEnvironment }

// Carried says the agents hold port paths or reader checks for this link. Within
// one environment that's a reader check alone, for every engine, PostgreSQL's
// included since slice 4 (the review's M4), where the reader's agent can check.
func (l Link) Carried() bool {
	return !l.Unreadable && database.LinkCarriesAcross(l.Engine) && l.Across() && l.Address != "" && len(l.Readers) > 0 &&
		(!database.CacheLink(l.Engine) || l.PrivateName != "" || l.Staged)
}

// Ports returns the database's distinct ports.
func (l Link) Ports() []uint32 {
	ports := []uint32{l.Port}
	if l.NativePort != 0 && l.NativePort != l.Port {
		ports = append(ports, l.NativePort)
	}
	return ports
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
		dbEnv := cmp.Or(l.GetMeetsEnvironment(), row.Scope)
		if !ok || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetReplicaServer() != "" || l.GetService() == "" ||
			dbEnv == row.Scope && (!database.LinkCarriesAcross(l.GetEngine()) ||
				l.GetPrivateName() == "" && !database.CacheLink(l.GetEngine()) ||
				l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser()) {
			continue
		}
		link := Link{
			Key: row.Scope + "/" + row.Name, Name: row.Name, AppEnvironment: row.Scope,
			DatabaseEnvironment: dbEnv, DatabaseService: l.GetService(),
			PrivateName: l.GetPrivateName(), Engine: l.GetEngine(),
		}
		for _, set := range l.GetSets() {
			link.Sets = append(link.Sets, set.GetName())
		}
		if err := fill(ctx, tx, decoder, &link, &row); err != nil {
			skipped = append(skipped, Skipped{Key: link.Key, Err: fmt.Errorf("link %s in %s: %w", row.Name, row.Scope, err)})
			continue
		}
		if !link.SameEnvironment() || link.PrivateName != "" || link.Staged {
			out = append(out, link)
		}
	}
	slices.SortFunc(out, func(a, b Link) int { return strings.Compare(a.Key, b.Key) })
	return out, skipped, nil
}

// fill reads where a link's ends run: its database's pinned address and servers,
// and its readers and theirs.
func fill(ctx context.Context, tx *store.Tx, decoder Decoder, link *Link, row *store.Resource) error {
	db, err := tx.GetResource(ctx, "service", link.DatabaseEnvironment, link.DatabaseService)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var cmd []string
	if db.Spec != nil {
		msg, err := decoder.Decode(ctx, tx, store.InRevision(db.ID, db.Kind, db.Revision), db.Spec)
		if err != nil {
			return err
		}
		if svc, ok := msg.(*resourcev1.Service); ok {
			cmd = svc.GetApp().GetCommand()
			if (link.Engine != resourcev1.LinkEngine_LINK_ENGINE_MONGODB || database.MongoStandaloneCommand(cmd)) &&
				database.CacheLinkProblem(link.Engine, svc.GetApp()) == "" &&
				(link.Engine != resourcev1.LinkEngine_LINK_ENGINE_REDIS || database.RedisLinkVersionAt(ctx, tx, db.ID, svc.GetApp().GetImage())) {
				link.Address = svc.GetApp().GetPostgresPrimaryAddress()
				link.Observed = link.Address == "" && link.SameEnvironment()
			}
		}
	}
	ports := database.LinkPorts(link.Engine, cmd)
	if len(ports) > 0 {
		link.Port = ports[0]
	}
	if len(ports) > 1 {
		link.NativePort = ports[1]
	}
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
	if database.CacheLink(link.Engine) && len(link.DatabaseServers) == 1 && db.ChangeID != "" {
		for i := range deps[db.ID] {
			d := &deps[db.ID][i]
			if d.Server == link.DatabaseServers[0] && d.State != store.DeploymentLive {
				if err := cacheMoveEndpoint(ctx, tx, decoder, link, db, row, d); err != nil {
					return err
				}
				break
			}
		}
	}
	// A cache's move decides its address while it's staged, and a failed one
	// withdraws it, so what its server reports doesn't stand in for a pin then.
	if link.Staged {
		link.Observed = false
	}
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

// cacheMoveEndpoint keeps the source's private name and path during the live
// copy. Once the source stops, both ends may install the destination's path for
// the login check, while the name stays withdrawn until the target is live.
func cacheMoveEndpoint(ctx context.Context, tx *store.Tx, decoder Decoder, link *Link, db store.Resource, row *store.Resource, d *store.Deployment) error {
	change, err := tx.GetChange(ctx, db.ChangeID)
	if err != nil {
		return err
	}
	plan, err := revision.DecodePlan(change.Plan)
	if err != nil {
		return err
	}
	m := plan.FleetMove
	if m == nil || len(m.CacheUsers) == 0 {
		return nil
	}
	target := m.Target
	rollback := revision.IsRollback(change)
	if rollback {
		target = m.Source
	}
	if target != d.Server {
		return nil
	}
	link.Staged = true
	if change.State == store.ChangeFailed || d.State == store.DeploymentFailed {
		link.Address = ""
		return nil
	}
	if rollback || db.Revision < 2 {
		return nil
	}
	others, err := tx.Deployments(ctx, db.ID, db.Revision-1)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(others, func(d store.Deployment) bool { return d.Server == m.Source && d.State == store.DeploymentLive }) {
		return nil
	}
	previous, err := tx.GetRevision(ctx, db.ID, db.Revision-1)
	if err != nil {
		return err
	}
	decoded, err := decoder.Decode(ctx, tx, store.InRevision(db.ID, db.Kind, previous.Revision), previous.Spec)
	if err != nil {
		return err
	}
	svc, _ := decoded.(*resourcev1.Service)
	link.Address = svc.GetApp().GetPostgresPrimaryAddress()
	link.DatabaseServers = []string{m.Source}
	link.Staged = false
	if row != nil && row.ChangeID == db.ChangeID && row.Revision > 1 {
		prior, err := tx.GetRevision(ctx, row.ID, row.Revision-1)
		if err != nil {
			return err
		}
		previous, err := decoder.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, prior.Revision), prior.Spec)
		if err != nil {
			return err
		}
		old, _ := previous.(*resourcev1.Link)
		link.PrivateName = old.GetPrivateName()
	}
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
	if ports := database.LinkPorts(engine, nil); len(ports) != 0 {
		return ports[0]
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
			name := l.PrivateName
			if l.Staged {
				name = ""
			}
			ports := l.Ports()
			for i, key := range database.LinkPathKeys(l.Key, ports) {
				p := &agentv1.MeshPortPath{
					Key: key, AppServer: server, AppSubnet: subnet, AppScope: l.AppEnvironment, Readers: slices.Clone(l.Readers),
					DatabaseServer: dbServer, DatabaseAddress: l.Address, Port: ports[i], DatabaseScope: l.DatabaseEnvironment,
					DatabaseService: l.DatabaseService, PrivateName: name,
				}
				out[server] = append(out[server], p)
				if !l.SameEnvironment() {
					out[dbServer] = append(out[dbServer], proto.CloneOf(p))
				}
			}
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
