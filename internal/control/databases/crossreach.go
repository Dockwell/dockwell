// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/database"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// A database on another server than the app's (ADR 0134): the app reaches it by
// its private name, over a port path the private network opens to the link's
// readers alone. Each server the app runs on is checked against the database's,
// over the path the private network chose for that pair, before the plan.

// FarMicros is from where a round trip is a warning: each query waits that long.
const FarMicros = 10_000

// PortPathMesh is what checking a link across servers reads of the private
// network: its status, each pair's round trip, what an agent last said of a
// service's container, and whether a server's agent keeps port paths.
type PortPathMesh struct {
	RTT                 func(from, to string) (uint32, bool)
	Observed            func(server, env, service string) *agentv1.MeshDNSObservation
	Keeps               func(server string) bool
	ChecksInEnvironment func(server string) bool
	Connected           func(server string) bool
}

// PortPathsWith has Connect a database, and the needs a catalog install shares a
// server for, reach a database on another server through a port path.
func (h *Handler) PortPathsWith(m PortPathMesh) { h.portMesh = &m }

// crossCheck gives each server's reach and any reason a plan is refused.
type crossCheck struct {
	block dockwellv1.CatalogDatabaseBlock
	why   string
	// reason is the API's word for block, as Connect a database refuses with it.
	reason string
	reach  []*dockwellv1.CatalogNeedReach
	// address is the database's address on its environment's bridge now, which
	// the link's plan pins where it isn't pinned yet.
	address string
}

// sameEnvironmentPortCheck refuses a plan whose reader can't do its reach check.
func (h *Handler) sameEnvironmentPortCheck(c catalog.Candidate, app *appEnv, mesh *dockwellv1.GetServerMeshResponse) error {
	if h.portMesh == nil || h.portMesh.ChecksInEnvironment == nil {
		return nil
	}
	for _, server := range app.servers {
		if server == c.Servers[0] {
			continue
		}
		name := server
		for _, row := range mesh.GetServers() {
			if row.GetServerId() == server {
				name = cmp.Or(row.GetName(), server)
				break
			}
		}
		if h.portMesh.Connected != nil && !h.portMesh.Connected(server) {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s isn't connected. Reconnect it or run the app beside %s", name, c.Service), "server_not_connected")
		}
		if !h.portMesh.ChecksInEnvironment(server) {
			return authapi.ReasonError(connect.CodeFailedPrecondition,
				fmt.Errorf("the agent on %s can't check whether the app reaches %s. Update it or run the app beside %s", name, c.Service, c.Service), "agent_update_required")
		}
	}
	return nil
}

// reader is one of the app's services that would read the link, as checked.
type reader struct {
	name string
	spec *resourcev1.Service
}

// meshNow reads the private network once, for the checks of one request.
func (h *Handler) meshNow(ctx context.Context) (*dockwellv1.GetServerMeshResponse, error) {
	if h.replicaMesh == nil {
		return nil, nil
	}
	return h.replicaMesh(ctx)
}

// crossReach checks each of the app's servers that isn't the database's against
// it, each in a row of its own, and what holds for all of them, which each row
// says too. The check refuses with what holds for all, or else with the first
// server's that can't. readers may be empty, as on the install sheet, where
// entryNetwork names the entry's own network the app would run on, if any, and
// nil appServers are every server on the private network. mesh is the private
// network as the request read it.
func (h *Handler) crossReach(ctx context.Context, mesh *dockwellv1.GetServerMeshResponse, c catalog.Candidate, db *resourcev1.Service, app string, appServers []string, readers []reader, entryNetwork string, sameEnvironment bool) crossCheck {
	dbServer := c.Servers[0]
	dbName := c.ServerNames[0]
	if h.portMesh == nil || mesh == nil {
		return crossCheck{block: dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_OTHER_SERVER, reason: "other_server", why: "Runs on another server"}
	}
	rows := map[string]*dockwellv1.ServerMesh{}
	for _, s := range mesh.GetServers() {
		rows[s.GetServerId()] = s
	}
	name := func(id string) string { return cmp.Or(rows[id].GetName(), id) }
	if appServers == nil {
		// Every server the app could run on, as the install sheet lists them.
		for _, row := range mesh.GetServers() {
			appServers = append(appServers, row.GetServerId())
		}
	}
	var out crossCheck
	var blocked *dockwellv1.CatalogNeedReach
	reasons := map[*dockwellv1.CatalogNeedReach]string{}
	for _, s := range appServers {
		if s == dbServer {
			continue
		}
		row := &dockwellv1.CatalogNeedReach{FromServerId: s, FromServer: name(s), ToServerId: dbServer, ToServer: dbName}
		block := func(b dockwellv1.CatalogDatabaseBlock, reason, why string) {
			row.Block, row.Why, reasons[row] = b, why, reason
			if blocked == nil {
				blocked = row
			}
		}
		out.reach = append(out.reach, row)
		from, to := rows[s], rows[dbServer]
		if from.GetAddress() == "" || to.GetAddress() == "" {
			block(dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PRIVATE_NETWORK, "no_private_network",
				fmt.Sprintf("%s and %s aren't on a private network, so %s can't reach %s", name(s), dbName, app, c.Service))
			continue
		}
		if !sameEnvironment && !h.portMesh.Keeps(s) {
			row.BlockingServerId = s
			block(dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_AGENT_UPDATE_REQUIRED, "agent_update_required",
				name(s)+"'s agent can't keep this link's path")
			continue
		}
		i := slices.IndexFunc(from.GetPeers(), func(p *dockwellv1.ServerMeshPeer) bool { return p.GetServerId() == dbServer })
		if i < 0 || !from.GetPeers()[i].GetRunning() {
			why := fmt.Sprintf("%s has no working path to %s, so %s can't reach %s", name(s), dbName, app, c.Service)
			if i >= 0 && from.GetPeers()[i].GetLastHandshake() != nil {
				why = fmt.Sprintf("%s has no working path to %s since %s, so %s can't reach %s", name(s), dbName,
					from.GetPeers()[i].GetLastHandshake().AsTime().UTC().Format("15:04 UTC"), app, c.Service)
			}
			block(dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_PRIVATE_PATH, "no_private_path", why)
			continue
		}
		if rtt, ok := h.portMesh.RTT(s, dbServer); ok {
			row.RttMicros, row.Far = rtt, rtt >= FarMicros
		}
		if relay := from.GetPeers()[i].GetRelayServer(); relay != "" {
			row.RelayServer = relay
		}
	}
	slices.SortFunc(out.reach, func(a, b *dockwellv1.CatalogNeedReach) int {
		return strings.Compare(a.GetFromServer(), b.GetFromServer())
	})
	common, reason, why := h.acrossAll(ctx, c, db, app, readers, entryNetwork, name, sameEnvironment)
	if common != dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_UNSPECIFIED {
		blockingServer := ""
		if common == dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_AGENT_UPDATE_REQUIRED ||
			common == dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_CACHE_AGENT_UPDATE_REQUIRED {
			blockingServer = dbServer
		}
		for _, row := range out.reach {
			row.Block, row.Why, row.BlockingServerId = common, why, blockingServer
		}
		out.block, out.reason, out.why = common, reason, why
		return out
	}
	out.address = h.portMesh.Observed(dbServer, c.EnvironmentID, c.Service).GetAddress()
	if blocked != nil {
		out.block, out.why, out.reason = blocked.GetBlock(), blocked.GetWhy(), reasons[blocked]
	}
	return out
}

// acrossAll is what refuses a database on another server whichever server the app
// runs on: its own networks or the readers', its server's agent, whether it serves
// at the address it keeps, and a move.
func (h *Handler) acrossAll(ctx context.Context, c catalog.Candidate, db *resourcev1.Service, app string, readers []reader, entryNetwork string, name func(string) string, sameEnvironment bool) (dockwellv1.CatalogDatabaseBlock, string, string) {
	dbServer := c.Servers[0]
	if catalog.KeyValue(c.Engine) {
		if why := database.CacheLinkProblem(resourcev1.LinkEngine(c.Engine), db.GetApp()); why != "" {
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_CACHE_TOPOLOGY, "cache_topology",
				fmt.Sprintf("%s %s. %s", c.Service, why, database.CacheStandaloneLink)
		}
		if c.Engine == catalogv1.Engine_ENGINE_REDIS && !database.RedisLinkVersion(db.GetApp().GetImage()) {
			var supported bool
			err := h.db.View(ctx, func(tx *store.Tx) error {
				supported = database.RedisLinkVersionAt(ctx, tx, c.ServiceID, db.GetApp().GetImage())
				return nil
			})
			if err != nil || !supported {
				return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_REDIS_CHANNELS_UNSUPPORTED, "redis_version",
					c.Service + " needs a confirmed Redis version of 6.2 or later for a cross-server link. Update its image, or choose another cache"
			}
		}
		if s, ok := h.agents.Session(dbServer); ok && !s.CacheSessionRevocation() {
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_CACHE_AGENT_UPDATE_REQUIRED, "agent_update_required",
				"Update the agent on " + name(dbServer) + " so it can rotate cache passwords and end their sessions"
		}
	}
	if c.Engine == catalogv1.Engine_ENGINE_MONGODB {
		if c.Unguarded {
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NO_ACCESS_CONTROL, "no_access_control",
				c.Service + " runs without access control. Enable it or choose another database"
		}
		if c.MongoReplicaSet || !database.MongoStandaloneCommand(db.GetApp().GetCommand()) {
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MONGODB_TOPOLOGY, "mongodb_topology", database.MongoStandaloneLink
		}
		if c.MongoTopologyUnknown {
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MONGODB_TOPOLOGY, "mongodb_topology_unverified",
				fmt.Sprintf("Dockwell hasn't confirmed %s's MongoDB topology. %s", c.Service, database.MongoStandaloneLink)
		}
	}
	if dbApp := db.GetApp(); len(dbApp.GetNetworks())+len(dbApp.GetExternalNetworks()) > 0 || dbApp.GetHostNetwork() {
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_OWN_NETWORKS, "own_networks",
			c.Service + " runs on networks of its own, so its address can't be kept"
	}
	for _, r := range readers {
		switch a := r.spec.GetApp(); {
		case a.GetHostNetwork():
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_HOST_NETWORK, "app_host_network",
				r.name + " runs on the server's own network, so it can't use a private network path"
		case len(a.GetNetworks())+len(a.GetExternalNetworks()) > 0:
			return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_OWN_NETWORKS, "app_own_networks",
				r.name + " runs on a network of its own, which the private network doesn't carry"
		}
	}
	if entryNetwork != "" {
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_APP_OWN_NETWORKS, "app_own_networks",
			fmt.Sprintf("%s runs on its own network, %s, which the private network doesn't carry", app, entryNetwork)
	}
	if !sameEnvironment && !h.portMesh.Keeps(dbServer) {
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_AGENT_UPDATE_REQUIRED, "agent_update_required",
			name(dbServer) + "'s agent can't keep this link's path"
	}
	observed := h.portMesh.Observed(dbServer, c.EnvironmentID, c.Service)
	switch pinned := db.GetApp().GetPostgresPrimaryAddress(); {
	case observed.GetNeedsRedeploy():
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NETWORK_PREDATES_MESH, "network_predates_mesh",
			c.Service + " was deployed before the private network, so other servers can't reach it"
	case observed == nil || !observed.GetServing() || observed.GetAddress() == "":
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NOT_SERVING, "not_serving",
			c.Service + " isn't running, so its name has no address"
	case pinned != "" && pinned != observed.GetAddress():
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_NOT_SERVING, "not_serving",
			fmt.Sprintf("%s came back at another address, so its name has no address. Redeploy %s first", c.Service, c.Service)
	}
	if to := h.movingTo(ctx, c, dbServer); to != "" {
		return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_MOVING, "moving",
			fmt.Sprintf("%s is moving to %s", c.Service, name(to))
	}
	return dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_UNSPECIFIED, "", ""
}

// privateName is the name a link across servers holds for its database: its
// service, environment and project, in the app's environment, or its service and
// environment, in its own.
func privateName(c catalog.Candidate, appEnv string) string {
	if c.EnvironmentID == appEnv {
		return fleet.DNSName(c.Service, c.Environment)
	}
	return fleet.LinkedDNSName(c.Service, c.Environment, c.Project)
}

// reachNotes are what a link's plan says of the paths it opens: one for each of
// the app's servers, the distance from 10 ms, and a relay.
func reachNotes(c catalog.Candidate, app string, check crossCheck, opensPath bool) []revision.Note {
	var out []revision.Note
	ports := database.LinkPorts(resourcev1.LinkEngine(c.Engine), nil)
	if c.Port != 0 {
		ports[0] = c.Port
	}
	if len(ports) > 1 && c.NativePort != 0 {
		ports[1] = c.NativePort
	}
	for _, r := range check.reach {
		if opensPath {
			for _, port := range ports {
				out = append(out, revision.Note{
					Reason: "port_path", Names: []string{c.Service, strconv.Itoa(int(port)), r.GetToServer(), app, r.GetFromServer()},
					Message: fmt.Sprintf("Opens %s's port %d on %s to %s on %s", c.Service, port, r.GetToServer(), app, r.GetFromServer()),
				})
			}
		}
		if r.GetFar() {
			ms := strconv.Itoa(int((r.GetRttMicros() + 500) / 1000))
			out = append(out, revision.Note{
				Reason: "port_path_far", Names: []string{c.Service, ms, r.GetFromServer(), strconv.Itoa(int(r.GetRttMicros()) * 30 / 1000)},
				Message: fmt.Sprintf("%s is %s ms from %s, so each query waits that long, and a page that makes 30 queries one after another takes %s more",
					c.Service, ms, r.GetFromServer(), thirtyQueries(r.GetRttMicros())),
			})
		}
		if r.GetRelayServer() != "" {
			out = append(out, revision.Note{
				Reason: "port_path_relay", Names: []string{r.GetFromServer(), r.GetToServer(), r.GetRelayServer()},
				Message: fmt.Sprintf("%s reaches %s through %s, which carries it encrypted", r.GetFromServer(), r.GetToServer(), r.GetRelayServer()),
			})
		}
	}
	return out
}

// thirtyQueries says what 30 round trips one after another add, as a person reads
// it: "over a second", or in milliseconds.
func thirtyQueries(micros uint32) string {
	total := int(micros) * 30 / 1000
	if total >= 1000 {
		return "over a second"
	}
	return fmt.Sprintf("%d ms", total)
}

// movingTo is the server a change is placing the database on now, beside the
// one it runs on, as a move or a promotion does, or "".
func (h *Handler) movingTo(ctx context.Context, c catalog.Candidate, on string) string {
	var to string
	if h.db == nil {
		return ""
	}
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, c.ServiceID)
		if err != nil {
			return err
		}
		deps, err := tx.LatestDeployments(ctx, []string{r.ID})
		if err != nil {
			return err
		}
		for i := range deps[r.ID] {
			if d := &deps[r.ID][i]; d.Server != on && d.State == store.DeploymentPending {
				to = d.Server
			}
		}
		return nil
	})
	return to
}
