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
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type replicaPlanner interface {
	Planned(context.Context, func(revision.By) (*revision.Plan, error)) (*v1.Change, error)
}

type replicaChangeEngine interface {
	Propose(context.Context, revision.Proposal) (*revision.Plan, error)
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
			if h.replicaSupported(server) {
				out = append(out, &v1.DatabaseReplica{ServerId: server, ServerName: peer.GetName(), PrimaryServerId: primary.GetServerId(), EnvironmentId: p.ref.Scope})
			}
		}
	}
	return out, true, nil
}

func (h *Handler) replicaSupported(server string) bool {
	if h.replicaConnected != nil {
		return h.replicaConnected(server)
	}
	s, ok := h.agents.Session(server)
	return ok && s.PostgresReplicas()
}

// AddDatabaseReplica plans a standby on a reachable server in the database's environment.
func (h *Handler) AddDatabaseReplica(ctx context.Context, req *connect.Request[v1.AddDatabaseReplicaRequest]) (*connect.Response[v1.AddDatabaseReplicaResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if p.db.GetEngine() != v1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL || len(p.servers) != 1 {
		return nil, replicaProblem("needs_postgres_primary", "This database has no single PostgreSQL primary, so it cannot stream to a replica. Choose a PostgreSQL database on one server")
	}
	candidates, enabled, err := h.replicaCandidates(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	if !enabled {
		return nil, replicaProblem("mesh_off", "The primary has no fleet mesh, so the replica cannot receive WAL. Enable the private network on Servers")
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
	image := p.spec.GetApp().GetImage()
	major := database.Major(image)
	if m.GetMajor() != 0 && int(m.GetMajor()) != major {
		return nil, replicaProblem("replica_version_mismatch", "The requested PostgreSQL major differs from the primary, so streaming cannot start. Choose the primary's major version")
	}
	if major < 14 || major > 18 || !strings.Contains(image, "@sha256:") {
		return nil, replicaProblem("replica_unpinned_image", "The primary has no supported pinned PostgreSQL image. Deploy PostgreSQL 14–18 by digest before adding a replica")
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
		Image: image, Major: uint32(major), FirstUser: cmp.Or(p.firstUser, "postgres"),
		Slot: "dw_rep_" + hex.EncodeToString(serial[:]), Password: password,
	}
	source, err := h.replicaCall(ctx, replica.GetPrimaryServer(), p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, replica, "")
	if err != nil {
		return nil, replicaProblem("replica_primary_unready", fmt.Sprintf("The primary cannot start replication. %s", err))
	}
	if source.GetMajor() != replica.GetMajor() || source.GetImage() != image {
		return nil, replicaProblem("replica_version_mismatch", "The primary's running image differs from the reviewed image. Deploy the intended PostgreSQL major and try again")
	}
	replica.PrimaryAddress, replica.PrimaryContainer, replica.Port = source.GetAddress(), source.GetContainer(), source.GetPort()
	replica.PrimaryVolume = source.GetPrimaryVolume()
	replica.WalLimitMib = source.GetWalLimitMib()
	if replica.WalLimitMib == 0 || replica.PrimaryVolume == "" {
		return nil, replicaProblem("replica_primary_unready", "The primary did not report a bounded WAL budget or managed volume. Check its storage and update its agent")
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: replicaName(p.db.GetId(), replica.GetServer(), replica.GetPrimaryVolume())}
	// Keep each demotion's own record, even if the same server is later seeded again.
	change, err := h.planReplica(ctx, ref, replica, 0, "Add a PostgreSQL replica on "+target.GetServerName(), []revision.Note{
		{Reason: "postgres_replica_seed", Ref: ref, Message: fmt.Sprintf("Create a private replication login and WAL slot on %s. Copy a base backup to a separate volume on %s, then start streaming", p.servers[0].Name, target.GetServerName())},
		{Reason: "postgres_replica_wal_limit", Ref: ref, Message: fmt.Sprintf("Cap slot retention on the primary's WAL disk at %d MiB at checkpoints. If the slot loses required WAL, remove the replica and seed it again", replica.GetWalLimitMib())},
		{Reason: "postgres_replica_promotion_limits", Ref: ref, Message: "Before promoting, remove other standbys and move any links from other environments to this environment"},
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.AddDatabaseReplicaResponse{Change: change}), nil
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

func (h *Handler) planReplica(ctx context.Context, ref resource.Ref, next *spec.PostgresReplica, base int, summary string, notes []revision.Note) (*v1.Change, error) {
	planner, ok := h.changes.(replicaPlanner)
	if !ok || h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan PostgreSQL replicas. Connect the control server's mesh agent")
	}
	edit := revision.Edit{Ref: ref, Base: base, MustCreate: base == 0}
	if next != nil {
		edit.Spec, edit.Servers = next, []string{next.GetServer()}
	}
	return planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Edits: []revision.Edit{edit}, Notes: notes, Records: h.recordReplicaPlan(by, ref, summary)})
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
	if p.db.GetEngine() != v1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL {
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
	for _, candidate := range candidates {
		if !slices.ContainsFunc(rows, func(row replicaStoreRow) bool {
			return !row.spec.GetPromoted() && row.spec.GetServer() == candidate.GetServerId()
		}) {
			out.Candidates = append(out.Candidates, candidate)
		}
	}
	out.Replicas = h.replicaStatuses(ctx, rows)
	return connect.NewResponse(out), nil
}

func (h *Handler) replicaStatus(ctx context.Context, scope string, p *spec.PostgresReplica) *v1.DatabaseReplica {
	out := &v1.DatabaseReplica{ServerId: p.GetServer(), ServerName: h.replicaServerName(ctx, p.GetServer()), PrimaryServerId: p.GetPrimaryServer(), Port: p.GetPort(), State: "broken", EnvironmentId: scope}
	if p.GetPromoted() {
		out.ServerId, out.ServerName, out.PrimaryServerId = p.GetPrimaryServer(), h.replicaServerName(ctx, p.GetPrimaryServer()), p.GetServer()
		out.State = "retired"
		if p.GetPrimaryAway() && !h.fenceRecorded(ctx, p) {
			out.State = "fence_pending"
		}
		return out
	}
	var primary, status *agentv1.PostgresReplicaResult
	var calls errgroup.Group
	calls.Go(func() error {
		status, _ = h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
		return nil
	})
	online := h.replicaOnline(p.GetPrimaryServer())
	if online {
		calls.Go(func() error {
			primary, _ = h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, p, "")
			return nil
		})
	}
	_ = calls.Wait()
	if status != nil {
		out.State, out.Host = status.GetState(), status.GetAddress()
		out.ReceivedLsn, out.ReplayUnix = status.GetReceivedLsn(), status.GetReplayUnix()
		out.CanPromote = status.GetInRecovery() && status.GetAddress() != "" &&
			(!online && p.GetPrimaryVolume() != "" || status.GetState() == "streaming" && primary != nil && primary.LagBytes != nil)
	}
	if primary != nil {
		out.LagBytes, out.LagSeconds = primary.LagBytes, primary.LagSeconds
		out.RetainedWalBytes, out.SafeWalBytes, out.WalStatus = primary.RetainedWalBytes, primary.SafeWalBytes, primary.GetWalStatus()
	}
	return out
}

func (h *Handler) replicaStatuses(ctx context.Context, rows []replicaStoreRow) []*v1.DatabaseReplica {
	out := make([]*v1.DatabaseReplica, len(rows))
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var calls errgroup.Group
	calls.SetLimit(8)
	for i, row := range rows {
		calls.Go(func() error {
			out[i] = h.replicaStatus(ctx, row.row.Scope, row.spec)
			out[i].PlacementId = row.row.ID
			return nil
		})
	}
	_ = calls.Wait()
	return out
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
	return replicaStoreRow{}, connect.NewError(connect.CodeNotFound, errors.New("there is no PostgreSQL replica on that server"))
}

// RemoveDatabaseReplica plans dropping the standby, its volume and its upstream slot.
func (h *Handler) RemoveDatabaseReplica(ctx context.Context, req *connect.Request[v1.RemoveDatabaseReplicaRequest]) (*connect.Response[v1.RemoveDatabaseReplicaResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	row, err := h.findReplica(ctx, p, m.GetServer())
	if err != nil {
		return nil, err
	}
	if row.spec.GetPromoted() {
		return nil, replicaProblem("replica_promoted", "This replica became the primary. Remove the retired volume from Volumes when you no longer need its data")
	}
	if !h.replicaOnline(row.spec.GetPrimaryServer()) {
		return nil, replicaProblem("replica_primary_offline", "The primary is away, so Dockwell cannot remove the replica's WAL slot. Reconnect the primary and review the plan again")
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: row.row.Name}
	change, err := h.planReplica(ctx, ref, nil, row.row.Revision, "Remove the PostgreSQL replica on "+h.replicaServerName(ctx, row.spec.GetServer()), []revision.Note{
		{Reason: "postgres_replica_remove", Ref: ref, Message: "Drop the WAL slot and replication login from the primary first. Stop the standby and delete its volume when its agent is available"},
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.RemoveDatabaseReplicaResponse{Change: change}), nil
}

func (h *Handler) replicaCall(ctx context.Context, server, scope string, op agentv1.PostgresReplicaCall_Operation, p *spec.PostgresReplica, address string) (*agentv1.PostgresReplicaResult, error) {
	ask := proto.CloneOf(p)
	if op != agentv1.PostgresReplicaCall_OPERATION_PROMOTE {
		ask.Accounts = nil
	}
	if op != agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE && op != agentv1.PostgresReplicaCall_OPERATION_SEED {
		ask.Password = ""
	}
	call := &agentv1.PostgresReplicaCall{Scope: scope, Operation: op, Replica: ask, ReplicaAddress: address}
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
		return "Restored the retired PostgreSQL placement record", nil
	case was == nil && next != nil:
		return h.addReplica(ctx, scope, next)
	case was != nil && next != nil && next.GetPromoted():
		return h.promoteReplica(ctx, scope, next)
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
		return "Cleared the retired PostgreSQL placement record", nil
	case was != nil && next == nil:
		if err := h.dropReplicaSlot(ctx, scope, was); err != nil {
			if !errors.Is(err, resource.ErrNotConnected) && !errors.Is(err, resource.ErrLost) {
				return "", err
			}
			if err := h.queueSlotCleanup(ctx, scope, was); err != nil {
				return "", err
			}
			return "Dockwell will remove the WAL slot when the primary reconnects, then clean up the standby", nil
		}
		pending, err := h.cleanReplicaVolume(ctx, scope, was)
		if pending {
			return "Dropped the primary's WAL slot and login. The standby volume is scheduled for removal when the server returns", err
		}
		return "Removed the standby volume, replication login and WAL slot", err
	default:
		return "", errors.New("the requested PostgreSQL replica transition is unsupported")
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
	source, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, p, "")
	if err != nil {
		return "", err
	}
	if source.GetAddress() != p.GetPrimaryAddress() || source.GetPort() != p.GetPort() || source.GetMajor() != p.GetMajor() || source.GetImage() != p.GetImage() {
		return "", errors.New("the primary's address or PostgreSQL version changed. Review a new replica plan")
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
				err = errors.Join(err, errors.New("the WAL slot could not be dropped immediately"), h.queueSlotCleanup(cleanup, scope, p))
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
	if _, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE, p, standby.GetAddress()); err != nil {
		return "", err
	}
	if _, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_SEED, p, ""); err != nil {
		return "", err
	}
	wait, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		got, err := h.replicaCall(wait, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
		if err != nil {
			return "", err
		}
		if got.GetState() == "streaming" {
			return "PostgreSQL is streaming to the standby", nil
		}
		select {
		case <-wait.Done():
			return "", errors.New("the standby did not start streaming. Check PostgreSQL and the private network, then review a new plan")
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
		out[i] = alerts.ReplicaReading{
			DatabaseID: row.spec.GetDatabaseId(), ServerID: state.GetServerId(),
			ReplicaID: row.row.ID, Database: row.spec.GetService(), State: state.GetState(), LagSeconds: state.LagSeconds,
			RetainedWAL: state.RetainedWalBytes, SafeWAL: state.SafeWalBytes, WalStatus: state.GetWalStatus(),
			Primary: h.replicaServerName(ctx, row.spec.GetPrimaryServer()), Replica: state.GetServerName(), WalLimitMiB: row.spec.GetWalLimitMib(),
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
