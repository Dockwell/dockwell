// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type replicaPlanner interface {
	Planned(context.Context, func(revision.By) (*revision.Plan, error)) (*v1.Change, error)
}

type replicaChangeEngine interface {
	PlanPromotionRecovery(context.Context, string, string, revision.Proposal) (*revision.Plan, error)
	Propose(context.Context, revision.Proposal) (*revision.Plan, error)
	Start(context.Context, string, revision.By) error
	Discard(context.Context, string, revision.By) error
	Change(context.Context, string) (*revision.Record, error)
	Resume(context.Context) error
}

type replicaStoreRow struct {
	row  store.Resource
	spec *spec.PostgresReplica
}

// ReplicasWith connects the database planner to the fleet mesh.
func (h *Handler) ReplicasWith(engine *revision.Engine, mesh func(context.Context) (*v1.GetServerMeshResponse, error)) {
	h.replicaEngine, h.replicaMesh = engine, mesh
	engine.ManagePostgresReplicas(h.applyReplica, h.checkPromotion)
	engine.PostgresFenceWith(h.fenceRecorded)
	engine.PostgresSyncStallWith(h.checkPostgresSyncStall)
	engine.CacheReplicaACLWith(h.cacheReplicaUsersChanged)
	if h.agents != nil {
		h.agents.OnConnect(func(server string) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := h.queueCacheACLOnConnect(ctx, server); err != nil && h.logger != nil {
				h.logger.WarnContext(ctx, "could not queue cache user reconciliation after agent connected", "server", server, "error", err)
			}
			h.wakeReplicaJobs()
		})
	}
}

func (h *Handler) replicaDatabase(ctx context.Context, databaseID, project, environment string) (*placed, error) {
	list, err := h.list(ctx)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	p, err := h.pick(ctx, list, databaseID, project, environment)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	return p, nil
}

func (h *Handler) replicas(ctx context.Context, p *placed) ([]replicaStoreRow, error) {
	var out []replicaStoreRow
	err := h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListResources(ctx, p.ref.Scope, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.Spec == nil {
				continue
			}
			items, rejected, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec}})
			if err != nil {
				return err
			}
			if rejected[0] != nil {
				return rejected[0]
			}
			replica := items[0].(*spec.PostgresReplica)
			if replica.GetDatabaseId() == p.db.GetId() {
				out = append(out, replicaStoreRow{row: row, spec: replica})
			}
		}
		return nil
	})
	return out, err
}

func replicaProblem(reason, message string) error {
	return authapi.ReasonError(connect.CodeFailedPrecondition, errors.New(message), reason)
}

func replicaAgentOutdated(serverID, name string) *connect.Error {
	name = cmp.Or(name, serverID)
	err := authapi.ReasonError(connect.CodeFailedPrecondition,
		fmt.Errorf("%s's agent needs an update to add a replica", name), "replica_agent_outdated")
	err.Meta().Set("Dockwell-Server-Id", serverID)
	err.Meta().Set("Dockwell-Server-Name", name)
	return err
}

func (h *Handler) replicaCandidates(ctx context.Context, p *placed) ([]*v1.DatabaseReplica, bool, error) {
	if h.replicaMesh == nil || len(p.servers) != 1 {
		return nil, false, nil
	}
	mesh, err := h.replicaMesh(ctx)
	if err != nil {
		return nil, false, err
	}
	rows := mesh.GetServers()
	i := slices.IndexFunc(rows, func(s *v1.ServerMesh) bool { return s.GetServerId() == p.servers[0].ID })
	if i < 0 || rows[i].GetAddress() == "" {
		return nil, false, nil
	}
	primary := rows[i]
	engine, _ := database.ReplicaEngine(p.db.GetEngine())
	if !h.replicaSupported(primary.GetServerId(), engine) {
		return nil, true, nil
	}
	var live map[string]map[string]bool
	err = h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		live, _, err = tx.MeshScopes(ctx)
		return err
	})
	if err != nil {
		return nil, true, err
	}
	var out []*v1.DatabaseReplica
	for _, peer := range primary.GetPeers() {
		server := peer.GetServerId()
		if peer.GetRunning() && live[server][p.ref.Scope] {
			if h.replicaSupported(server, engine) {
				out = append(out, &v1.DatabaseReplica{ServerId: server, ServerName: peer.GetName(), PrimaryServerId: primary.GetServerId(), EnvironmentId: p.ref.Scope})
			}
		}
	}
	return out, true, nil
}

func (h *Handler) replicaSupported(server string, engine spec.ReplicaEngine) bool {
	if h.replicaConnected != nil {
		return h.replicaConnected(server)
	}
	s, ok := h.agents.Session(server)
	return ok && s.PostgresReplicas() && (engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED || s.DatabaseReplicaEngines())
}

// AddDatabaseReplica plans a standby on a reachable server in the database's environment.
func (h *Handler) AddDatabaseReplica(ctx context.Context, req *connect.Request[v1.AddDatabaseReplicaRequest]) (*connect.Response[v1.AddDatabaseReplicaResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	engine, supported := database.ReplicaEngine(p.db.GetEngine())
	if !supported || len(p.servers) != 1 {
		return nil, replicaProblem("needs_database_primary", "This database has no supported single primary. Choose PostgreSQL, MySQL, MariaDB, Redis or Valkey on one server")
	}
	if m.GetEnableCachePersistence() {
		if !cacheReplicaEngine(engine) || m.GetServer() != "" || m.GetMajor() != 0 {
			return nil, replicaProblem("replica_cache_persistence", "Choose append-only persistence for a Redis or Valkey primary without selecting a standby")
		}
		if !h.replicaSupported(p.servers[0].ID, engine) {
			return nil, replicaProblem("replica_primary_agent", "Reconnect or update the primary's agent before turning on persistence")
		}
		if err := promotionLayout(p, database.Major(p.spec.GetApp().GetImage())); err != nil {
			return nil, err
		}
		change, err := h.planPrimaryReplicaSettings(ctx, p, database.AppendOnlyCacheCommand(p.spec.GetApp().GetCommand()),
			"Turn on append-only persistence for "+p.ref.Name,
			"Write the live data to an append-only file before restarting the cache. Apps reconnect after the restart")
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&v1.AddDatabaseReplicaResponse{Change: change}), nil
	}
	name := pgreplica.Name(engine)
	candidates, enabled, err := h.replicaCandidates(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if !enabled {
		return nil, replicaProblem("mesh_off", "The primary has no fleet mesh, so the replica cannot receive changes. Enable the private network on Servers")
	}
	if !h.replicaSupported(p.servers[0].ID, engine) {
		return nil, replicaProblem("replica_primary_agent", "The primary's agent cannot manage replicas for this engine. Reconnect or update that agent")
	}
	if m.GetServer() == p.servers[0].ID || m.GetServer() == p.servers[0].Name {
		return nil, replicaProblem("same_server", "A standby needs a different server so it can serve when the primary is away. Choose another server")
	}
	i := slices.IndexFunc(candidates, func(s *v1.DatabaseReplica) bool {
		return s.GetServerId() == m.GetServer() || s.GetServerName() == m.GetServer()
	})
	if i < 0 {
		return nil, h.replicaTargetProblem(ctx, p.ref.Scope, m.GetServer())
	}
	target := candidates[i]
	rows, err := h.replicas(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if slices.ContainsFunc(rows, func(r replicaStoreRow) bool {
		return !r.spec.GetPromoted() && r.spec.GetServer() == target.GetServerId()
	}) {
		return nil, replicaProblem("replica_exists", "That server already has a replica. Choose a different server")
	}
	if p.spec.GetDatabaseFailover().GetEnabled() && slices.ContainsFunc(rows, func(r replicaStoreRow) bool { return !r.spec.GetPromoted() }) {
		return nil, replicaProblem("failover_single_standby", "Automatic failover currently supports one standby. Turn off automatic failover before adding another replica")
	}
	image := p.spec.GetApp().GetImage()
	major := database.Major(image)
	if m.GetMajor() != 0 && int(m.GetMajor()) != major {
		return nil, replicaProblem("replica_version_mismatch", fmt.Sprintf("The requested %s major differs from the primary, so streaming cannot start. Choose the primary’s major version", name))
	}
	if !pgreplica.SupportsMajor(engine, major) || !strings.Contains(image, "@sha256:") {
		return nil, replicaProblem("replica_unpinned_image", fmt.Sprintf("The primary has no supported pinned %s image. Deploy a supported official image by digest before adding a replica", name))
	}
	if err := promotionLayout(p, major); err != nil {
		return nil, err
	}
	password, err := generate()
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	var serial [12]byte
	if _, err := rand.Read(serial[:]); err != nil {
		return nil, h.fail(ctx, err)
	}
	replica := &spec.PostgresReplica{
		DatabaseId: p.db.GetId(), Service: p.ref.Name, Server: target.GetServerId(), PrimaryServer: p.servers[0].ID,
		Image: image, Major: uint32(major), FirstUser: cmp.Or(p.firstUser, "default"), Engine: engine, //nolint:gosec // supported majors range from 7 to 18.
		Slot: "dw_rep_" + hex.EncodeToString(serial[:]), Password: password,
	}
	if engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		replica.FirstUser = cmp.Or(p.firstUser, "postgres")
	} else {
		replica.SourcePassword, err = h.replicaSourcePassword(ctx, p)
		if err != nil {
			return nil, err
		}
	}
	source, err := h.replicaCall(ctx, replica.GetPrimaryServer(), p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, replica, "")
	if err != nil {
		return nil, replicaProblem("replica_primary_unready", fmt.Sprintf("The primary cannot start replication. %s", err))
	}
	if source.GetMajor() != replica.GetMajor() || source.GetImage() != image {
		return nil, replicaProblem("replica_version_mismatch", "The primary's running image differs from the reviewed image. Deploy the intended database major and try again")
	}
	replica.PrimaryAddress, replica.PrimaryContainer, replica.Port = source.GetAddress(), source.GetContainer(), source.GetPort()
	replica.PrimaryVolume, replica.PrimaryVolumeCreated = source.GetPrimaryVolume(), source.GetPrimaryVolumeCreated()
	if replica.PrimaryVolume == "" {
		return nil, replicaProblem("replica_primary_unready", "The primary did not report a managed volume. Check its storage and update its agent")
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: replicaName(p.db.GetId(), replica.GetServer(), replica.GetPrimaryVolume())}
	notes := []revision.Note{{Reason: "database_replica_promotion_limits", Ref: ref, Message: "Before promoting, remove other standbys and move any links from other environments to this environment"}}
	var edits []revision.Edit
	if cacheReplicaEngine(engine) && p.spec.GetApp().GetPostgresPrimaryAddress() == "" && source.GetCachePersistent() && !source.GetCacheAppendonly() {
		return nil, replicaProblem("replica_cache_persistence", "The cache saves snapshots. Pinning its address requires a restart that could lose changes since the last snapshot. Turn on append-only persistence before adding a replica")
	}
	seedNotes, err := replicaSeedSettings(ref, replica, source, p.servers[0].Name, target.GetServerName())
	if err != nil {
		return nil, err
	}
	notes = append(notes, seedNotes...)
	pinPrimary := p.spec.GetApp().GetPostgresPrimaryAddress() == ""
	configuresSQL := database.ReplicaSQL(engine) && !source.GetReplicationConfigured()
	if engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && (configuresSQL || pinPrimary) {
		if configuresSQL && slices.ContainsFunc(rows, func(row replicaStoreRow) bool { return !row.spec.GetPromoted() }) {
			return nil, replicaProblem("replica_retention_changed", "The primary's replication settings changed with replicas still attached. Restore the settings before adding a replica")
		}
		replica.ConfiguresPrimary = true
		app := proto.CloneOf(p.spec)
		app.Revisions = nil
		if configuresSQL || cacheReplicaEngine(engine) {
			app.GetApp().Command = database.ReplicaPrimaryCommand(replica, app.GetApp().GetCommand(), false)
		}
		if cacheReplicaEngine(engine) {
			app.GetApp().Command = database.AppendOnlyCacheCommand(app.GetApp().GetCommand())
		}
		app.GetApp().PostgresPrimaryAddress = replica.GetPrimaryAddress()
		edits = append(edits, revision.Edit{Ref: p.ref, Spec: app, Base: p.revision, Servers: []string{replica.GetPrimaryServer()}})
		message := "Restart " + p.servers[0].Name + "'s database to keep its private address. Apps reconnect after the restart"
		if configuresSQL {
			message += ". Enable binary logging with " + replicaDuration(replica.Retention) + " of retention"
			if replica.GetBinlogSizeLimit() != 0 {
				message += " or a " + replicaSize(replica.GetBinlogSizeLimit()) + " cap"
			}
			if engine == spec.ReplicaEngine_REPLICA_ENGINE_MYSQL {
				message += ". MySQL will also enforce GTID consistency on statements"
			}
		}
		notes = append(notes, revision.Note{Reason: "database_replica_configure_primary", Ref: p.ref, Message: message})
	}
	change, err := h.planReplica(ctx, ref, replica, 0, "Add a "+name+" replica on "+target.GetServerName(), notes, edits...)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.AddDatabaseReplicaResponse{Change: change}), nil
}

func replicaSeedSettings(ref resource.Ref, replica *spec.PostgresReplica, source *agentv1.PostgresReplicaResult, primaryName, targetName string) ([]revision.Note, error) {
	engine := replica.GetEngine()
	name := pgreplica.Name(engine)
	var notes []revision.Note
	switch {
	case engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		if !source.GetReviewsWalRetention() {
			return nil, replicaAgentOutdated(replica.GetPrimaryServer(), primaryName)
		}
		replica.WalLimitMib = source.GetWalLimitMib()
		if replica.WalLimitMib == 0 || source.CurrentRetention == nil {
			return nil, replicaProblem("replica_primary_unready", "The primary did not report a bounded WAL budget. Check its storage and update its agent")
		}
		reviewedCap := source.GetCurrentRetention()
		replica.ReviewedWalCapMib = &reviewedCap
		notes = append(notes, revision.Note{Reason: "postgres_replica_seed", Ref: ref, Message: fmt.Sprintf("Create a private replication login and WAL slot on %s. Copy a base backup to a separate volume on %s, then start streaming", primaryName, targetName)},
			postgresRetentionNote(ref, primaryName, source))
	case database.ReplicaSQL(engine):
		replica.Retention = database.ReplicaBinlogSeconds
		if current := source.GetCurrentRetention(); current > 0 {
			replica.Retention = min(replica.Retention, current)
		}
		replica.SourceServerId = source.GetSourceServerId()
		if replica.SourceServerId == 0 {
			replica.SourceServerId = database.ReplicaServerID(replica.GetPrimaryServer() + replica.GetDatabaseId())
		}
		retention := "Expire binary logs on " + primaryName + " after " + replicaDuration(replica.Retention)
		seed := "Take a consistent InnoDB snapshot and import it on " + targetName
		if engine == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB {
			replica.BinlogSizeLimit = database.ReplicaBinlogBytes
			if bound := source.GetBinlogSizeLimit(); bound > 0 {
				replica.BinlogSizeLimit = min(replica.BinlogSizeLimit, bound)
			}
			retention += " or when it reaches " + replicaSize(replica.GetBinlogSizeLimit())
			seed += fmt.Sprintf(". Writes on %s may wait up to %d seconds while Dockwell aligns the account definitions with the snapshot",
				primaryName, database.MariaReplicaSeedWriteWaitSeconds)
		}
		notes = append(notes, revision.Note{Reason: "database_replica_seed", Ref: ref, Message: seed + ". Start GTID replication using a login restricted to its private address"},
			revision.Note{Reason: "database_replica_binlog_limit", Ref: ref, Message: retention + ". A standby that misses expired logs needs a new seed"})
	default:
		if !source.GetCachePersistent() {
			return nil, replicaProblem("replica_cache_persistence", "The primary has no saved data. Restarting it can empty the cache. Turn on append-only persistence before adding a replica")
		}
		replica.Retention = min(source.GetCurrentRetention(), database.ReplicaBacklogBytes)
		if replica.Retention == 0 {
			return nil, replicaProblem("replica_primary_unready", "The primary did not report its backlog limit. Check its replication settings")
		}
		notes = append(notes, revision.Note{Reason: "database_replica_seed", Ref: ref, Message: fmt.Sprintf("Copy the data to a separate volume on %s. Set the live backlog on %s to at most %s", targetName, primaryName, replicaSize(replica.Retention))},
			revision.Note{Reason: "database_replica_async", Ref: ref, Message: name + " replicates asynchronously. If the primary is unreachable, acknowledged writes that have not reached the replica can be lost"})
	}
	return notes, nil
}

func (h *Handler) replicaSourcePassword(ctx context.Context, p *placed) (string, error) {
	name := p.db.GetPasswordSecret()
	var value string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		if name == "" {
			return store.ErrNotFound
		}
		row, err := tx.GetResource(ctx, string(variable.SecretKind), p.ref.Scope, name)
		if err != nil {
			return err
		}
		decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec}})
		if err != nil {
			return err
		}
		if rejected[0] != nil {
			return rejected[0]
		}
		value = decoded[0].(*spec.Secret).GetValue()
		return nil
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", h.fail(ctx, err)
	}
	if value == "" || strings.ContainsAny(value, "\x00\r\n") {
		return "", replicaProblem("replica_source_password", "The primary needs its administrator password in a Dockwell secret before another server can seed a replica")
	}
	return value, nil
}

func (h *Handler) replicaTargetProblem(ctx context.Context, scope, target string) error {
	var belongs bool
	err := h.db.View(ctx, func(tx *store.Tx) error {
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		live, _, err := tx.MeshScopes(ctx)
		if err != nil {
			return err
		}
		for i := range servers {
			server := &servers[i]
			if server.ID == target || server.Name == target {
				belongs = live[server.ID][scope]
				break
			}
		}
		return nil
	})
	if err != nil {
		return h.fail(ctx, err)
	}
	if !belongs {
		return replicaProblem("replica_other_environment", "The target has no placement in this environment, so its bridge cannot reach the primary. Deploy an app in this environment on that server first")
	}
	return replicaProblem("replica_unreachable", "The target has no reachable mesh path or its agent cannot manage replicas. Check the mesh peer and update its agent")
}

func replicaName(databaseID, server, primaryVolume string) string {
	sum := sha256.Sum256([]byte(databaseID + "\x00" + server + "\x00" + primaryVolume))
	return "replica-" + hex.EncodeToString(sum[:12])
}

func (h *Handler) planReplica(ctx context.Context, ref resource.Ref, next *spec.PostgresReplica, base int, summary string, notes []revision.Note, extra ...revision.Edit) (*v1.Change, error) {
	planner, ok := h.changes.(replicaPlanner)
	if !ok || h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan database replicas. Connect the control server's mesh agent")
	}
	edit := revision.Edit{Ref: ref, Base: base, MustCreate: base == 0}
	if next != nil {
		edit.Spec, edit.Servers = next, []string{next.GetServer()}
	}
	return planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Edits: append([]revision.Edit{edit}, extra...), Notes: notes, Records: h.recordReplicaPlan(by, ref, summary)})
	})
}

// ListDatabaseReplicas reads the database's standbys and eligible mesh servers.
func (h *Handler) ListDatabaseReplicas(ctx context.Context, req *connect.Request[v1.ListDatabaseReplicasRequest]) (*connect.Response[v1.ListDatabaseReplicasResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	out := &v1.ListDatabaseReplicasResponse{}
	engine, ok := database.ReplicaEngine(p.db.GetEngine())
	if !ok {
		return connect.NewResponse(out), nil
	}
	rows, err := h.replicas(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	candidates, enabled, err := h.replicaCandidates(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	out.MeshEnabled = enabled
	out.CanDisablePrimaryReplication = len(p.servers) == 1 && database.ReplicaSQL(engine) &&
		database.HasSQLReplicaSettings(p.spec.GetApp().GetCommand()) &&
		!slices.ContainsFunc(rows, func(row replicaStoreRow) bool { return !row.spec.GetPromoted() })
	for _, candidate := range candidates {
		if !slices.ContainsFunc(rows, func(row replicaStoreRow) bool {
			return !row.spec.GetPromoted() && row.spec.GetServer() == candidate.GetServerId()
		}) {
			out.Candidates = append(out.Candidates, candidate)
		}
	}
	if cacheReplicaEngine(engine) && (len(rows) > 0 || len(out.Candidates) > 0 && p.spec.GetApp().GetPostgresPrimaryAddress() == "") {
		out.CacheAppendonly = h.cachePersistence(ctx, p, engine)
	}
	var primaryFenced bool
	out.Replicas, primaryFenced = h.replicaStatusesWithFence(ctx, rows)
	out.Failover = h.buildFailoverStatus(ctx, p, engine, rows, out.Replicas, enabled, primaryFenced)
	if cacheReplicaEngine(engine) && out.Failover.GetCanEnable() && !out.Failover.GetEnabled() {
		switch {
		case out.CacheAppendonly != nil && !out.GetCacheAppendonly():
			out.Failover.CanEnable = false
			out.Failover.ReasonCode = "replica_cache_persistence"
			out.Failover.Reason = "Automatic failover needs append-only persistence. Turn on persistence before turning on automatic failover"
		case p.spec.GetApp().GetPostgresPrimaryAddress() == "":
			out.Failover.CanEnable = false
			out.Failover.ReasonCode = "failover_cache_address"
			out.Failover.Reason = "Automatic failover needs a pinned private address"
		case out.Failover.GetCacheBacklogBytes() < minFailoverCacheLag:
			out.Failover.CanEnable = false
			out.Failover.ReasonCode = "failover_cache_backlog"
			out.Failover.Reason = "The cache needs a replication backlog of at least 1 MiB. Increase the backlog to arm failover"
		}
	}
	return connect.NewResponse(out), nil
}

func (h *Handler) replicaStatus(ctx context.Context, scope string, p *spec.PostgresReplica) *v1.DatabaseReplica {
	out, _ := h.replicaStatusWithFence(ctx, scope, p)
	return out
}

func (h *Handler) retiredVolumeID(ctx context.Context, scope string, p *spec.PostgresReplica) string {
	var volumeID string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		var row store.Resource
		managed, err := tx.DatabaseRetiredVolume(ctx, p.GetDatabaseId(), p.GetSlot())
		if errors.Is(err, store.ErrNotFound) {
			row, err = revision.DatabasePrimaryVolume(ctx, tx, scope, p.GetPrimaryVolume())
			if err == nil {
				retired, loadErr := revision.DatabaseRetiredCopy(ctx, tx, row, h.decodeResource)
				if loadErr != nil || retired.DatabaseID != p.GetDatabaseId() || retired.Slot != p.GetSlot() {
					return loadErr
				}
			}
		} else if err == nil {
			row, err = tx.GetResourceByID(ctx, managed)
		}
		if err == nil && row.Spec != nil {
			volumeID = row.ID
		}
		return err
	})
	return volumeID
}

func (h *Handler) replicaStatusWithFence(ctx context.Context, scope string, p *spec.PostgresReplica) (*v1.DatabaseReplica, bool) {
	out := &v1.DatabaseReplica{ServerId: p.GetServer(), ServerName: h.replicaServerName(ctx, p.GetServer()), PrimaryServerId: p.GetPrimaryServer(), Port: p.GetPort(), State: "unknown", EnvironmentId: scope}
	if p.GetPromoted() {
		out.ServerId, out.ServerName, out.PrimaryServerId = p.GetPrimaryServer(), h.replicaServerName(ctx, p.GetPrimaryServer()), p.GetServer()
		out.RetiredVolumeId = h.retiredVolumeID(ctx, scope, p)
		fence := h.fenceOutcome(ctx, p)
		if out.ServerName == out.ServerId && fence.ServerName != "" {
			out.ServerName = fence.ServerName
		}
		switch {
		case fence.State == "fenced":
			out.State = "retired"
		case fence.State == "revoked":
			out.State = "fence_revoked"
		case fence.State == "removed":
			out.State = "fence_removed"
		case p.GetPrimaryAway():
			out.State = "fence_pending"
		default:
			out.State = "promotion_unconfirmed"
		}
		return out, false
	}
	var primary, status *agentv1.PostgresReplicaResult
	var primaryErr error
	asked := false
	online := !h.primaryServerRevoked(ctx, p.GetPrimaryServer()) && h.replicaOnline(p.GetPrimaryServer())
	locallyFenced := online && h.primaryLocallyFenced(p.GetDatabaseId(), p.GetPrimaryServer(), p.GetFailoverGeneration())
	keyValue := p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_REDIS || p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY
	if online && !locallyFenced && !keyValue {
		var calls errgroup.Group
		calls.Go(func() error {
			status, _ = h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
			return nil
		})
		calls.Go(func() error {
			primary, primaryErr = h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, p, "")
			return nil
		})
		_ = calls.Wait()
		asked = true
	} else {
		status, _ = h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
		if online && !locallyFenced {
			// A key-value primary is asked whatever its standby answered, as a removal asks it: a stopped standby
			// has no address, and its primary's health matters most then (#1049's re-check, N6). The address, where
			// there is one, is what the primary's lag is read against.
			probe := proto.CloneOf(p)
			probe.ReplicaAddress = status.GetAddress()
			primary, primaryErr = h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, probe, "")
			asked = true
		}
	}
	layer3Fenced := asked && primaryErr == nil && primaryReportedFenced(primary)
	if layer3Fenced {
		locallyFenced = true
	}
	// The same call RemoveDatabaseReplica asks before it removes anything (#1049's review, H1). A call that ran out
	// of the listing's time says nothing of the primary, so it stays unknown rather than unhealthy (N6).
	out.PrimaryUnanswered = asked && !layer3Fenced && primaryErr != nil && !errors.Is(primaryErr, context.DeadlineExceeded)
	if status != nil {
		out.State, out.Host = status.GetState(), status.GetAddress()
		out.ReceivedLsn, out.ReplayUnix = status.GetReceivedLsn(), status.GetReplayUnix()
		out.LagBytes, out.LagSeconds = status.LagBytes, status.LagSeconds
		out.CanPromote = status.GetInRecovery() && status.GetAddress() != "" &&
			((!online || locallyFenced) && p.GetPrimaryVolume() != "" || replicaIsStreaming(p, status, primary))
	}
	if primary != nil && !layer3Fenced {
		if !database.ReplicaSQL(p.GetEngine()) {
			out.LagBytes, out.LagSeconds = primary.LagBytes, primary.LagSeconds
		}
		out.RetainedWalBytes, out.SafeWalBytes, out.WalStatus = primary.RetainedWalBytes, primary.SafeWalBytes, primary.GetWalStatus()
		out.CurrentRetention = primary.CurrentRetention
	}
	if keyValue && h.cacheReplicaACLNeedsUpgrade(p.GetServer()) {
		out.CacheAgentUpdateNeeded = true
		out.CanPromote = false
	}
	return out, locallyFenced
}

func (h *Handler) replicaStatuses(ctx context.Context, rows []replicaStoreRow) []*v1.DatabaseReplica {
	out, _ := h.replicaStatusesWithFence(ctx, rows)
	return out
}

func (h *Handler) replicaStatusesWithFence(ctx context.Context, rows []replicaStoreRow) ([]*v1.DatabaseReplica, bool) {
	out := make([]*v1.DatabaseReplica, len(rows))
	fenced := make([]bool, len(rows))
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var calls errgroup.Group
	calls.SetLimit(8)
	for i, row := range rows {
		calls.Go(func() error {
			out[i], fenced[i] = h.replicaStatusWithFence(ctx, row.row.Scope, row.spec)
			out[i].PlacementId = row.row.ID
			return nil
		})
	}
	_ = calls.Wait()
	return out, slices.Contains(fenced, true)
}

func (h *Handler) replicaServerName(ctx context.Context, serverID string) string {
	var name string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		s, err := tx.GetServer(ctx, serverID)
		name = s.Name
		return err
	})
	return cmp.Or(name, serverID)
}

func (h *Handler) findReplica(ctx context.Context, db *placed, server string) (replicaStoreRow, error) {
	rows, err := h.replicas(ctx, db)
	if err != nil {
		return replicaStoreRow{}, h.fail(ctx, err)
	}
	for _, row := range rows {
		if !row.spec.GetPromoted() && (row.spec.GetServer() == server || h.replicaServerName(ctx, row.spec.GetServer()) == server) {
			return row, nil
		}
	}
	for _, row := range rows {
		if row.spec.GetPromoted() && (row.spec.GetPrimaryServer() == server || h.replicaServerName(ctx, row.spec.GetPrimaryServer()) == server) {
			return row, nil
		}
	}
	return replicaStoreRow{}, connect.NewError(connect.CodeNotFound, errors.New("there is no database replica on that server"))
}

// RemoveDatabaseReplica plans dropping the standby, its volume and its upstream slot.
func (h *Handler) RemoveDatabaseReplica(ctx context.Context, req *connect.Request[v1.RemoveDatabaseReplicaRequest]) (*connect.Response[v1.RemoveDatabaseReplicaResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	rows, err := h.replicas(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if m.GetDisablePrimaryReplication() {
		engine, _ := database.ReplicaEngine(p.db.GetEngine())
		if m.GetServer() != "" || len(p.servers) != 1 || !database.ReplicaSQL(engine) ||
			!database.HasSQLReplicaSettings(p.spec.GetApp().GetCommand()) ||
			slices.ContainsFunc(rows, func(row replicaStoreRow) bool { return !row.spec.GetPromoted() }) {
			return nil, replicaProblem("replica_primary_settings", "Remove all replicas before turning off SQL replication settings on the primary")
		}
		change, err := h.planPrimaryReplicaSettings(ctx, p, database.WithoutSQLReplicaSettings(p.spec.GetApp().GetCommand()),
			"Turn off primary replication settings for "+p.ref.Name,
			"Restart the primary with binary logging and GTID replication off. Apps reconnect after the restart. Previous binary logs stay on the volume")
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&v1.RemoveDatabaseReplicaResponse{Change: change}), nil
	}
	row, err := h.findReplica(ctx, p, m.GetServer())
	if err != nil {
		return nil, err
	}
	if row.spec.GetPromoted() {
		return nil, replicaProblem("replica_promoted", "This replica became the primary. Delete the old primary's stopped copy from Volumes when you no longer need its data")
	}
	primaryRevoked := h.primaryServerRevoked(ctx, row.spec.GetPrimaryServer())
	if !primaryRevoked {
		if !h.replicaOnline(row.spec.GetPrimaryServer()) {
			return nil, replicaProblem("replica_primary_offline", "The primary is away, so Dockwell cannot clean up replication there. Reconnect the primary and review the plan again")
		}
		// A primary whose database doesn't answer or is Layer-3 fenced may have left the replica the only good copy,
		// and removing the replica deletes its volume, so it waits for a healthy primary (#1049's review, H1; ADR 0137 F2).
		if h.primaryLocallyFenced(row.spec.GetDatabaseId(), row.spec.GetPrimaryServer(), row.spec.GetFailoverGeneration()) {
			return nil, replicaProblem("replica_primary_unhealthy", "The primary is stopped and fenced, so the standby may hold the only usable copy. Promote the standby")
		}
		primary, err := h.replicaCall(ctx, row.spec.GetPrimaryServer(), p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, row.spec, "")
		if err == nil && primaryReportedFenced(primary) {
			return nil, replicaProblem("replica_primary_unhealthy", h.replicaServerName(ctx, row.spec.GetPrimaryServer())+" is stopped and fenced. Promote the replica.")
		}
		if err != nil {
			return nil, replicaProblem("replica_primary_unhealthy", "The primary's database on "+h.replicaServerName(ctx, row.spec.GetPrimaryServer())+
				" isn't answering, so this replica may hold the only good copy, and removing it deletes its volume. Promote the replica, or bring the primary back and review the plan again")
		}
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: row.row.Name}
	isLastStandby := !slices.ContainsFunc(rows, func(r replicaStoreRow) bool { return !r.spec.GetPromoted() && r.row.ID != row.row.ID })
	standbyName := h.replicaServerName(ctx, row.spec.GetServer())
	message := "Stop the replica and delete its volume when its agent is available"
	if !primaryRevoked {
		switch {
		case row.spec.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
			message = "Drop the WAL slot and replication login from the primary first. " + message
		case database.ReplicaSQL(row.spec.GetEngine()):
			message = "Drop the replication login from the primary first. " + message
		}
	}
	notes := []revision.Note{{Reason: "database_replica_remove", Ref: ref, Message: message}}
	if primaryRevoked && isLastStandby {
		notes = append(notes, revision.Note{
			Reason:  "database_replica_remove_last_copy",
			Ref:     p.ref,
			Names:   []string{standbyName, p.ref.Name},
			Message: fmt.Sprintf("%s holds the only reachable copy of %s's data. Removing this replica deletes that data permanently. Applying this takes a person and their passkey.", standbyName, p.ref.Name),
		})
	}
	if isLastStandby && !primaryRevoked {
		if database.ReplicaSQL(row.spec.GetEngine()) {
			notes = append(notes, revision.Note{Reason: "database_replica_settings", Ref: p.ref, Message: "The primary keeps binary logging, GTID settings and its private address. You can turn off replication settings from Replicas"})
		} else if cacheReplicaEngine(row.spec.GetEngine()) {
			notes = append(notes, revision.Note{Reason: "database_replica_settings", Ref: p.ref, Message: "The primary keeps its private address, live backlog setting and persistence"})
		}
	}
	extra, err := h.removeCacheReplicaUsers(ctx, p.ref.Scope, row.spec)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if p.spec.GetDatabaseFailover().GetEnabled() && row.spec.GetAutomaticFailover() && len(p.servers) > 0 {
		nextSvc := proto.CloneOf(p.spec)
		nextSvc.Revisions = nil
		nextPolicy := proto.CloneOf(p.spec.GetDatabaseFailover())
		nextPolicy.Enabled = false
		nextSvc.DatabaseFailover = nextPolicy
		extra = append(extra, revision.Edit{
			Ref:                  p.ref,
			Spec:                 nextSvc,
			Base:                 p.revision,
			Servers:              []string{p.servers[0].ID},
			SetsDatabaseFailover: true,
		})
		disarmMsg := fmt.Sprintf("Removing this standby also turns off automatic failover for %s and removes its write leases.", p.ref.Name)
		if row.spec.GetSynchronous() || p.spec.GetDatabaseFailover().GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC {
			disarmMsg = fmt.Sprintf("Removing this standby clears synchronous replication on %s so writes do not stall, turns off automatic failover for %s, and removes its write leases.", p.servers[0].Name, p.ref.Name)
		}
		if !h.replicaOnline(p.servers[0].ID) {
			disarmMsg = fmt.Sprintf("Removing this standby also turns off automatic failover for %s. Because %s is offline to the control server, the standby will keep renewing %s's write lease until %s reconnects and disarms.", p.ref.Name, p.servers[0].Name, p.ref.Name, p.servers[0].Name)
		}
		notes = append(notes, revision.Note{
			Reason:  "database_failover_disarmed",
			Ref:     p.ref,
			Message: disarmMsg,
		})
	}
	change, err := h.planReplica(ctx, ref, nil, row.row.Revision, "Remove the "+pgreplica.Name(row.spec.GetEngine())+" replica on "+h.replicaServerName(ctx, row.spec.GetServer()), notes, extra...)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.RemoveDatabaseReplicaResponse{Change: change}), nil
}

func (h *Handler) removeCacheReplicaUsers(ctx context.Context, scope string, replica *spec.PostgresReplica) ([]revision.Edit, error) {
	if !cacheReplicaEngine(replica.GetEngine()) {
		return nil, nil
	}
	var edits []revision.Edit
	err := h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListResources(ctx, scope, string(database.UserKind))
		if err != nil {
			return err
		}
		for _, row := range rows {
			var user spec.DatabaseUser
			if err := proto.Unmarshal(row.Spec, &user); err != nil {
				return err
			}
			if user.GetService() == replica.GetService() && user.GetCacheReplicaSlot() == replica.GetSlot() {
				edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: database.UserKind, Scope: scope, Name: row.Name}, Base: row.Revision})
			}
		}
		return nil
	})
	return edits, err
}

func (h *Handler) replicaCall(ctx context.Context, server, scope string, op agentv1.PostgresReplicaCall_Operation, p *spec.PostgresReplica, address string) (*agentv1.PostgresReplicaResult, error) {
	return h.replicaCallWithACL(ctx, server, scope, op, p, address, nil)
}

func (h *Handler) replicaCallWithACL(ctx context.Context, server, scope string, op agentv1.PostgresReplicaCall_Operation, p *spec.PostgresReplica, address string, acl *agentv1.ReplicaCacheACL) (*agentv1.PostgresReplicaResult, error) {
	ask := proto.CloneOf(p)
	if op != agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
		ask.Accounts = nil
	}
	needsObserver := op == agentv1.PostgresReplicaCall_OPERATION_FENCE && database.ReplicaSQL(p.GetEngine()) && !p.GetPrimaryAway()
	authorizes := op == agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE || op == agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED
	if !needsObserver && !authorizes && op != agentv1.PostgresReplicaCall_OPERATION_SEED {
		ask.Password = ""
	}
	if op != agentv1.PostgresReplicaCall_OPERATION_SEED && (op != agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL || acl != nil) {
		ask.SourcePassword = ""
	}
	ask.FailoverLeaseKey = nil
	if op == agentv1.PostgresReplicaCall_OPERATION_SEED {
		// A rebuild can re-arm after it starts streaming. The seed operation
		// validates its own spec and never needs the key sent by ARM_LEASE.
		ask.AutomaticFailover = false
	}
	call := &agentv1.PostgresReplicaCall{Scope: scope, Operation: op, Replica: ask, ReplicaAddress: address, CacheAcl: acl}
	if op == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS {
		call.ReportPrimaryFenced = true
	}
	call.ReportFailoverPosition = op == agentv1.PostgresReplicaCall_OPERATION_STATUS && p.GetAutomaticFailover() && p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED
	if (op == agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS || op == agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY) && p.GetSynchronous() {
		call.Synchronous = true
	}
	if op == agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE || op == agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE {
		call.Generation = p.GetFailoverGeneration()
	}
	if h.replicaRPC != nil {
		return h.replicaRPC(ctx, server, call)
	}
	s, ok := h.agents.Session(server)
	if !ok {
		return nil, fmt.Errorf("%w: reconnect the server's agent", resource.ErrNotConnected)
	}
	return s.PostgresReplica(ctx, call)
}

func (h *Handler) replicaOnline(server string) bool {
	if h.replicaConnected != nil {
		return h.replicaConnected(server)
	}
	_, ok := h.agents.Session(server)
	return ok
}

func (h *Handler) applyReplica(ctx context.Context, scope string, was, next *spec.PostgresReplica) (string, error) {
	switch {
	case was == nil && next.GetPromoted():
		return "Restored the retired database placement record", nil
	case was == nil && next != nil:
		return h.addReplica(ctx, scope, next)
	case was != nil && next != nil && next.GetPromoted():
		return h.promoteReplicaFrom(ctx, scope, was, next)
	case was != nil && next != nil && !was.GetPromoted() && !next.GetPromoted() && (was.GetAutomaticFailover() != next.GetAutomaticFailover() || was.GetFailoverGeneration() != next.GetFailoverGeneration() || was.GetSynchronous() != next.GetSynchronous()):
		return h.applyFailoverLease(ctx, scope, was, next)
	case was.GetPromoted() && next != nil:
		return "Restored the standby placement after the primary's write gate reopened", nil
	case was != nil && was.GetPromoted() && next == nil:
		// A promoted placement is historical. The service and volume now have
		// their own revisions. Deliver any deferred fence before dropping its record.
		if was.GetPrimaryAway() && !h.fenceRecorded(ctx, was) {
			if err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, was.GetPrimaryServer(), scope, was); err != nil {
				return "", err
			}
		}
		return "Cleared the retired database placement record", nil
	case was != nil && next == nil:
		if h.replicaOnline(was.GetPrimaryServer()) && (h.primaryLocallyFenced(was.GetDatabaseId(), was.GetPrimaryServer(), was.GetFailoverGeneration()) ||
			h.primaryLayer3Fenced(ctx, scope, was)) {
			return "", replicaProblem("replica_primary_unhealthy", "The primary is stopped and fenced, so the standby may hold the only usable copy. Promote the standby")
		}
		if was.GetAutomaticFailover() {
			if _, err := h.applyFailoverLease(ctx, scope, was, &spec.PostgresReplica{FailoverGeneration: was.GetFailoverGeneration()}); err != nil {
				return "", err
			}
		} else if (was.GetSynchronous() || h.primaryHasLeftoverLiveSync(was.GetDatabaseId(), was.GetPrimaryServer(), was.GetSlot())) &&
			was.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED &&
			!h.primaryServerRevoked(ctx, was.GetPrimaryServer()) &&
			h.replicaOnline(was.GetPrimaryServer()) &&
			h.primaryHasSyncCapability(was.GetPrimaryServer()) {
			if _, err := h.failoverSetSyncCall(ctx, was.GetPrimaryServer(), scope, was, false); err != nil && !errors.Is(err, agentapi.ErrOlderAgent) {
				return "", err
			}
			h.clearFailoverSyncStallState(ctx, was.GetDatabaseId())
		}
		if !h.primaryServerRevoked(ctx, was.GetPrimaryServer()) {
			if err := h.dropReplicaSlot(ctx, scope, was); err != nil {
				if !errors.Is(err, resource.ErrNotConnected) && !errors.Is(err, resource.ErrLost) {
					return "", err
				}
				if err := h.queueSlotCleanup(ctx, scope, was); err != nil {
					return "", err
				}
				return "Dockwell will clean up replication when the primary reconnects, then remove the standby", nil
			}
		}
		pending, err := h.cleanReplicaVolume(ctx, scope, was)
		if pending {
			if h.primaryServerRevoked(ctx, was.GetPrimaryServer()) {
				return "Dockwell will remove the standby volume when its server returns", err
			}
			return "Cleaned up replication on the primary. Dockwell will remove the standby volume when its server returns", err
		}
		return "Removed the standby volume and its replication settings", err
	default:
		return "", errors.New("the requested database replica transition is unsupported")
	}
}

func (h *Handler) dropReplicaSlot(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	current := proto.CloneOf(p)
	current.PrimaryContainer = ""
	_, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, current, "")
	return err
}

func (h *Handler) queueSlotCleanup(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	primary := proto.CloneOf(p)
	primary.PrimaryContainer = ""
	err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE, p.GetPrimaryServer(), scope, primary)
	return err
}

func (h *Handler) cleanReplicaVolume(ctx context.Context, scope string, p *spec.PostgresReplica) (bool, error) {
	if _, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_REMOVE, p, ""); err == nil {
		return false, nil
	}
	err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_REMOVE, p.GetServer(), scope, p)
	return true, err
}

func (h *Handler) addReplica(ctx context.Context, scope string, p *spec.PostgresReplica) (message string, err error) {
	probe := p
	if p.GetConfiguresPrimary() {
		probe = proto.CloneOf(p)
		probe.PrimaryContainer = ""
	}
	ready, cancelReady := context.WithTimeout(ctx, 45*time.Second)
	defer cancelReady()
	var source *agentv1.PostgresReplicaResult
	for {
		source, err = h.replicaCall(ready, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, probe, "")
		if err == nil {
			break
		}
		if !p.GetConfiguresPrimary() {
			return "", err
		}
		select {
		case <-ready.Done():
			return "", err
		case <-time.After(time.Second):
		}
	}
	if source.GetAddress() != p.GetPrimaryAddress() || source.GetPort() != p.GetPort() || source.GetMajor() != p.GetMajor() || source.GetImage() != p.GetImage() || source.GetPrimaryVolume() != "" && source.GetPrimaryVolume() != p.GetPrimaryVolume() || p.GetPrimaryVolumeCreated() != "" && source.GetPrimaryVolumeCreated() != p.GetPrimaryVolumeCreated() {
		return "", errors.New("the primary's address, volume or database version changed. Review a new replica plan")
	}
	authorize := agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		if !source.GetReviewsWalRetention() {
			return "", replicaAgentOutdated(p.GetPrimaryServer(), h.replicaServerName(ctx, p.GetPrimaryServer()))
		}
		if p.ReviewedWalCapMib == nil || source.CurrentRetention == nil || source.GetCurrentRetention() != p.GetReviewedWalCapMib() || source.GetWalLimitMib() < p.GetWalLimitMib() {
			return "", errors.New("the primary's WAL cap or available space changed after review. Review a new replica plan")
		}
		authorize = agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED
	}
	authorizing := false
	defer func() {
		if err == nil {
			return
		}
		// An abandoned standby must stop holding WAL even if its agent is gone.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		err = errors.New(err.Error()) // This add failed. A new plan uses a new slot.
		if authorizing {
			if dropErr := h.dropReplicaSlot(cleanup, scope, p); dropErr != nil {
				err = errors.Join(err, errors.New("the primary’s replication settings could not be removed immediately"), h.queueSlotCleanup(cleanup, scope, p))
				return
			}
		}
		_, cleanupErr := h.cleanReplicaVolume(cleanup, scope, p)
		err = errors.Join(err, cleanupErr)
	}()
	standby, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PREPARE, p, "")
	if err != nil {
		return "", err
	}
	authorizing = true
	p = proto.CloneOf(p)
	p.PrimaryContainer = source.GetContainer()
	p.ReplicaAddress = standby.GetAddress()
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && p.GetSynchronous() && h.checkFailoverSyncAgent(p.GetPrimaryServer(), p.GetPrimaryServer()) == nil {
		// Reset any previous synchronous_standby_names before authorizing and
		// seeding a rebuilt standby; synchronous mode is enabled for the new
		// slot only after streaming is confirmed (ADR 0137 Slice 2).
		if _, err := h.failoverSetSyncCall(ctx, p.GetPrimaryServer(), scope, p, false); err != nil {
			return "", err
		}
	}
	if _, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, authorize, p, standby.GetAddress()); err != nil {
		return "", err
	}
	if _, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_SEED, p, ""); err != nil {
		return "", err
	}
	if database.ReplicaSQL(p.GetEngine()) {
		if _, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_FINISH_SEED, p, standby.GetAddress()); err != nil {
			return "", err
		}
	}
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		got, err := h.replicaCall(wait, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
		if err != nil {
			return "", err
		}
		if got.GetState() == "streaming" {
			if p.GetAutomaticFailover() && len(p.GetFailoverLeaseKey()) > 0 {
				if _, err := h.applyFailoverLease(ctx, scope, nil, p); err != nil {
					return "", fmt.Errorf("standby is streaming, but arming automatic failover failed: %w", err)
				}
				return pgreplica.Name(p.GetEngine()) + " is streaming to the standby and automatic failover is armed", nil
			}
			return pgreplica.Name(p.GetEngine()) + " is streaming to the standby", nil
		}
		select {
		case <-wait.Done():
			return "", errors.New("the standby did not start streaming. Check the database and the private network, then review a new plan")
		case <-time.After(time.Second):
		}
	}
}

// ReplicaReadings supplies one reading per applied standby to the alert evaluator.
func (h *Handler) ReplicaReadings(ctx context.Context) ([]alerts.ReplicaReading, error) {
	var rows []replicaStoreRow
	err := h.db.View(ctx, func(tx *store.Tx) error {
		all, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		var specs []store.StoredSpec
		for _, row := range all {
			specs = append(specs, store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec})
		}
		decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, specs)
		if err != nil {
			return err
		}
		for i, row := range all {
			if rejected[i] != nil {
				return rejected[i]
			}
			p := decoded[i].(*spec.PostgresReplica)
			if p.GetPromoted() && !p.GetPrimaryAway() {
				continue
			}
			rows = append(rows, replicaStoreRow{row: row, spec: p})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	states := h.replicaStatuses(ctx, rows)
	out := make([]alerts.ReplicaReading, len(rows))
	for i, state := range states {
		row := rows[i]
		var backlog int64
		if row.spec.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_REDIS || row.spec.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY {
			backlog = state.GetCurrentRetention()
		}
		out[i] = alerts.ReplicaReading{
			DatabaseID: row.spec.GetDatabaseId(), ServerID: state.GetServerId(),
			ReplicaID: row.row.ID, Database: row.spec.GetService(), State: state.GetState(), LagSeconds: state.LagSeconds, LagBytes: state.LagBytes, BacklogBytes: backlog,
			RetainedWAL: state.RetainedWalBytes, SafeWAL: state.SafeWalBytes, WalStatus: state.GetWalStatus(),
			Primary: h.replicaServerName(ctx, row.spec.GetPrimaryServer()), Replica: state.GetServerName(), WalLimitMiB: replicaCurrentWAL(row.spec, state),
		}
	}
	return out, nil
}

func (h *Handler) recordReplicaPlan(by revision.By, ref resource.Ref, summary string) func(string) []store.Event {
	return func(change string) []store.Event {
		return []store.Event{{
			ID: id.New(id.Event), At: h.now(), Actor: by.Actor, Surface: by.Via,
			Action: "database_replica.plan", Target: change, Subject: ref.Scope, Detail: summary,
		}}
	}
}

func replicaCurrentWAL(p *spec.PostgresReplica, state *v1.DatabaseReplica) *uint32 {
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED || state.CurrentRetention == nil {
		return nil
	}
	if current := state.GetCurrentRetention(); current >= 0 && current <= int64(^uint32(0)) {
		limit := uint32(current)
		return &limit
	}
	return nil
}
