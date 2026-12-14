// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// PromoteDatabaseReplica plans a fenced transition to the chosen standby.
func (h *Handler) PromoteDatabaseReplica(ctx context.Context, req *connect.Request[v1.PromoteDatabaseReplicaRequest]) (*connect.Response[v1.PromoteDatabaseReplicaResponse], error) {
	m := req.Msg
	db, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	r, err := h.findReplica(ctx, db, m.GetServer())
	if err != nil {
		return nil, err
	}
	if err := h.checkCachePromotionAgent(ctx, r.spec); err != nil {
		return nil, err
	}
	primaryRevoked := h.primaryServerRevoked(ctx, r.spec.GetPrimaryServer())
	if r.spec.GetPromoted() || (!primaryRevoked && (len(db.servers) != 1 || db.servers[0].ID != r.spec.GetPrimaryServer())) {
		return nil, replicaProblem("replica_primary_changed", "The database's primary placement changed. Review the current replica placements before promoting")
	}
	if db.spec.GetApp().GetImage() != r.spec.GetImage() {
		return nil, replicaProblem("replica_version_mismatch", "The primary's pinned image changed after this replica was seeded. Remove the replica and seed it with the current primary's image before promoting")
	}
	oldID, oldName := r.spec.GetPrimaryServer(), h.replicaServerName(ctx, r.spec.GetPrimaryServer())
	if len(db.servers) == 1 && db.servers[0].ID == r.spec.GetPrimaryServer() {
		oldID, oldName = db.servers[0].ID, db.servers[0].Name
	}
	online := !primaryRevoked && h.replicaOnline(oldID)
	locallyFenced := online && r.spec.GetAutomaticFailover() && h.primaryLocallyFenced(db.db.GetId(), oldID, r.spec.GetFailoverGeneration())
	primaryUnavailable := !online || locallyFenced
	state, err := h.replicaCall(ctx, r.spec.GetServer(), db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, r.spec, "")
	if state.GetState() == "target_fenced" {
		return nil, replicaProblem("replica_target_fenced", "The standby mounts fenced data, so it cannot become the primary. Remove the replica and seed it on a fresh volume")
	}
	if err != nil || !state.GetInRecovery() || state.GetAddress() == "" {
		return nil, replicaProblem("replica_unready", "The standby did not confirm it is in recovery. Start it before promoting")
	}
	var primary *agentv1.PostgresReplicaResult
	if !primaryUnavailable {
		probe := proto.CloneOf(r.spec)
		probe.ReplicaAddress = state.GetAddress()
		primary, err = h.replicaCall(ctx, oldID, db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, probe, "")
		if err == nil && primaryReportedFenced(primary) {
			// F2: the old primary's container or volume carries a Layer 3 fence
			// marker on its server, so it can never start again; take the away
			// path regardless of whether automatic failover is still armed.
			locallyFenced = true
			primaryUnavailable = true
			if r.spec.GetPrimaryVolume() == "" {
				return nil, replicaProblem("replica_primary_offline", "The old primary is away and its data volume was not recorded. Reconnect it before promoting")
			}
		} else if err != nil || !replicaIsStreaming(probe, state, primary) {
			return nil, replicaProblem("replica_not_streaming", "The standby is disconnected from the primary, so its writes cannot drain safely. Restore streaming on the private network before promoting")
		}
	} else if r.spec.GetPrimaryVolume() == "" {
		return nil, replicaProblem("replica_primary_offline", "The old primary is away and its data volume was not recorded. Reconnect it before promoting")
	}
	if h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan replica promotion. Check its fleet mesh")
	}
	planner, ok := h.changes.(replicaPlanner)
	if !ok {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan replica promotion. Check its fleet mesh")
	}
	next := proto.CloneOf(r.spec)
	next.Promoted, next.PrimaryAway, next.ReplicaAddress = true, primaryUnavailable, state.GetAddress()
	if next.GetAutomaticFailover() || next.GetFailoverGeneration() > 0 {
		var storedGen uint64
		if h.db != nil {
			_ = h.db.View(ctx, func(tx *store.Tx) error {
				if st, err := tx.GetDatabaseFailoverState(ctx, db.db.GetId()); err == nil {
					storedGen = st.Generation
				}
				return nil
			})
		}
		maxAgentGen, _, _ := h.checkFailoverGenerationAgreement(db.db.GetId(), oldID, next.GetServer(), next, store.DatabaseFailoverState{Generation: storedGen})
		next.AutomaticFailover = false
		next.FailoverLeaseKey = nil
		next.FailoverGeneration = max(next.GetFailoverGeneration(), storedGen, maxAgentGen) + 1
	}
	name := pgreplica.Name(next.GetEngine())
	if !primaryUnavailable {
		probe := proto.CloneOf(next)
		probe.PrimaryContainer = ""
		current, err := h.replicaCall(ctx, oldID, db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, probe, "")
		if err != nil || current.GetPrimaryVolume() != next.GetPrimaryVolume() || current.GetPrimaryVolume() == "" {
			return nil, replicaProblem("replica_primary_changed", "The primary's volume changed or cannot be confirmed. Check the current primary before promoting")
		}
		if current.GetImage() != next.GetImage() || current.GetMajor() != next.GetMajor() {
			return nil, replicaProblem("replica_version_mismatch", "The running primary differs from this replica's pinned image. Restore the reviewed image or reseed the replica before promoting")
		}
		next.PrimaryContainer = current.GetContainer()
		if next.GetPrimaryVolumeCreated() != "" && current.GetPrimaryVolumeCreated() != next.GetPrimaryVolumeCreated() {
			return nil, replicaProblem("replica_primary_changed", "The primary data volume was replaced. Rebuild the replica before promoting")
		}
		next.PrimaryVolumeCreated = current.GetPrimaryVolumeCreated()
		if next.GetRetention() > 0 && current.GetCurrentRetention() > 0 {
			next.Retention = min(next.GetRetention(), current.GetCurrentRetention())
		}
		if limit := current.GetBinlogSizeLimit(); limit > 0 && (next.GetBinlogSizeLimit() == 0 || limit < next.GetBinlogSizeLimit()) {
			next.BinlogSizeLimit = limit
		}
	}
	next.StaleConfirm = primaryUnavailable && h.staleStandby(state)
	edits, notes, err := h.promotionEdits(ctx, db, r, next, state.GetAddress())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: db.ref.Scope, Name: r.row.Name}
	edits = append([]revision.Edit{{Ref: ref, Spec: next, Base: r.row.Revision, Servers: []string{next.GetServer()}}}, edits...)
	target := h.replicaServerName(ctx, next.GetServer())
	notes = append([]revision.Note{{
		Reason: "postgres_replica_promote", Ref: ref,
		Message: fmt.Sprintf("Fence %s and preserve its volume. Promote %s on %s, which takes over as primary and runs the backups", oldName, name, target),
	}}, notes...)
	if primaryUnavailable {
		awayMsg := oldName + " is unreachable and may still accept writes. Promotion may lose writes that did not reach the standby. Dockwell fences the old data and restarts linked apps there when the server reconnects"
		switch {
		case primaryRevoked:
			awayMsg = oldName + " was removed from the fleet. Promotion may lose writes that did not reach the standby. Stop any old primary container left on " + oldName
		case locallyFenced:
			awayMsg = oldName + " was stopped and locally disarmed. Promotion may lose writes that did not reach the standby before it stopped"
		}
		notes = append(notes, revision.Note{
			Reason: "postgres_replica_primary_away", Ref: ref,
			Message: awayMsg,
		}, revision.Note{Reason: "postgres_replica_freshness", Ref: ref, Message: h.standbyFreshness(next, state), Names: freshnessNames(next, state)})
	} else {
		notes = append(notes, revision.Note{
			Reason: "postgres_replica_drain", Ref: ref,
			Message: replicaDrainMessage(next, primary, state, oldName),
		})
	}
	change, err := planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{
			Summary: "Promote the " + name + " replica on " + target, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes,
			Records: h.recordReplicaPlan(by, ref, "Promote the "+name+" replica on "+target),
		})
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.PromoteDatabaseReplicaResponse{Change: change}), nil
}

const staleStandbyAfter = 5 * time.Minute

func (h *Handler) staleStandby(state *agentv1.PostgresReplicaResult) bool {
	return state.GetReceivedLsn() == "" || state.GetReplayUnix() == 0 || h.now().Sub(time.Unix(state.GetReplayUnix(), 0)) > staleStandbyAfter
}

func replicaIsStreaming(p *spec.PostgresReplica, standby, primary *agentv1.PostgresReplicaResult) bool {
	if standby.GetState() != "streaming" || primary == nil {
		return false
	}
	if database.ReplicaSQL(p.GetEngine()) {
		return standby.LagSeconds != nil
	}
	return primary.LagBytes != nil
}

func replicaDrainMessage(p *spec.PostgresReplica, primary, standby *agentv1.PostgresReplicaResult, server string) string {
	switch {
	case p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		return fmt.Sprintf("Replay lag at review was %d bytes. Apply blocks new writes on %s and waits up to 25 seconds for replay through the final WAL position", primary.GetLagBytes(), server)
	case database.ReplicaSQL(p.GetEngine()):
		lag := "unknown"
		if standby.LagSeconds != nil {
			lag = replicaDuration(standby.GetLagSeconds())
		}
		return fmt.Sprintf("Replication lag at review was %s. Apply holds a global read lock on %s until the standby applies its final GTID. Queries may wait up to 25 s", lag, server)
	default:
		lag := "unknown"
		if primary.LagBytes != nil {
			lag = replicaSize(primary.GetLagBytes())
		}
		return fmt.Sprintf("Replication lag at review was %s. Replication is asynchronous. Apply pauses writes on %s until the standby confirms its final offset", lag, server)
	}
}

// freshnessNames is when the standby last replayed a write, as an instant, then the
// position it last received, for a surface with words of its own: the panel words the
// instant when the plan is read, so a plan reviewed later still says the real age, as
// Message, written once, can't (#1206 audit's re-check, N3). Empty where it's unknown.
func freshnessNames(p *spec.PostgresReplica, state *agentv1.PostgresReplicaResult) []string {
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED || state.GetReplayUnix() == 0 {
		return nil
	}
	return []string{time.Unix(state.GetReplayUnix(), 0).UTC().Format(time.RFC3339), state.GetReceivedLsn()}
}

func (h *Handler) standbyFreshness(p *spec.PostgresReplica, state *agentv1.PostgresReplicaResult) string {
	if p.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return "Last replication position received is " + cmp.Or(state.GetReceivedLsn(), "unknown") + ". The age of its last applied write is unknown"
	}
	position := cmp.Or(state.GetReceivedLsn(), "unknown")
	message := "Last WAL position received: " + position + ". Last replayed write: unknown"
	if state.GetReplayUnix() != 0 {
		at := time.Unix(state.GetReplayUnix(), 0)
		// How long ago, which reads the same in every time zone: an instant in one would be wrong in the rest.
		message = fmt.Sprintf("Last WAL position received: %s. Last replayed write: %s ago", position, human.Span(h.now().Sub(at)))
	}
	return message
}

func promotionLayout(db *placed, major int) error {
	found, ok := database.FromSpec(db.spec)
	app := db.spec.GetApp()
	switch {
	case !ok || found.Volume == "" || found.External || found.Target != found.Engine.Volume(major) || len(app.GetMounts()) != 1:
		return replicaProblem("replica_primary_layout", "The primary does not use a single managed database volume. Keep only the engine's managed data volume before adding or promoting a replica")
	case app.GetHostNetwork() || len(app.GetNetworks())+len(app.GetExternalNetworks()) != 0:
		return replicaProblem("replica_primary_layout", "The primary uses a custom network. Move it to the environment's default private network before adding or promoting a replica")
	}
	for _, port := range app.GetPorts() {
		ip, err := netip.ParseAddr(port.GetHostIp())
		if err != nil || !ip.IsLoopback() || port.GetContainerPort() != found.Port {
			return replicaProblem("replica_primary_layout", "The primary publishes more than its database port on loopback. Turn off external access and remove other published ports before adding or promoting a replica")
		}
	}
	return nil
}

func (h *Handler) promotionEdits(ctx context.Context, db *placed, selected replicaStoreRow, p *spec.PostgresReplica, endpoint string) ([]revision.Edit, []revision.Note, error) {
	scope := db.ref.Scope
	rows, err := h.replicas(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	if slices.ContainsFunc(rows, func(r replicaStoreRow) bool { return r.row.ID != selected.row.ID && !r.spec.GetPromoted() }) {
		return nil, nil, replicaProblem("replica_other_standbys", "Other standbys still follow this timeline. Remove them before promoting, then add them to the new primary")
	}
	if err := promotionLayout(db, int(p.GetMajor())); err != nil {
		return nil, nil, err
	}
	found, _ := database.FromSpec(db.spec)
	oldVolume := found.Volume
	if endpoint == "" {
		return nil, nil, errors.New("the standby did not report its private address")
	}
	app := proto.CloneOf(db.spec)
	app.Revisions = nil
	app.GetApp().Mounts[0].Source = &spec.Mount_Volume{Volume: p.GetSlot()}
	loopback := len(app.GetApp().GetPorts()) != 0
	app.GetApp().Ports = nil
	if app.GetApp().Env == nil {
		app.GetApp().Env = map[string]string{}
	}
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		app.GetApp().Env["PGDATA"] = found.Target + "/dockwell-data"
	} else {
		app.GetApp().Command = database.ReplicaPrimaryCommand(p, app.GetApp().GetCommand(), true)
	}
	app.GetApp().PostgresPrimaryAddress = endpoint
	serviceEdit := revision.Edit{Ref: db.ref, Spec: app, Base: db.revision, Servers: []string{p.GetServer()}}
	if app.GetDatabaseFailover().GetEnabled() {
		app.DatabaseFailover = proto.CloneOf(app.GetDatabaseFailover())
		app.DatabaseFailover.Enabled = false
		serviceEdit.SetsDatabaseFailover = true
	}
	edits := []revision.Edit{
		{Ref: resource.Ref{Kind: "volume", Scope: scope, Name: p.GetSlot()}, Spec: &spec.Volume{Driver: "local"}, MustCreate: true, Servers: []string{p.GetServer()}},
		serviceEdit,
	}
	var notes []revision.Note
	if loopback {
		notes = append(notes, revision.Note{Reason: "database_replica_loopback", Ref: db.ref, Message: "The loopback port belongs to the old server and is removed. Linked apps use the new primary's private address"})
	}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		for _, kind := range []resource.Kind{database.UserKind, database.LogicalKind} {
			rows, err := tx.ListResources(ctx, scope, string(kind))
			if err != nil {
				return err
			}
			for _, row := range rows {
				account := &spec.PostgresReplicaAccount{Name: row.Name}
				var value proto.Message
				if kind == database.UserKind {
					var user spec.DatabaseUser
					if err := proto.Unmarshal(row.Spec, &user); err != nil {
						return err
					}
					if user.GetService() != db.ref.Name {
						continue
					}
					if slot := user.GetCacheReplicaSlot(); slot != "" {
						if slot != p.GetSlot() {
							continue
						}
						user.CacheReplicaSlot = ""
					}
					account.Kind = &spec.PostgresReplicaAccount_User{User: &user}
					value = &user
				} else {
					var logical spec.LogicalDatabase
					if err := proto.Unmarshal(row.Spec, &logical); err != nil {
						return err
					}
					if logical.GetService() != db.ref.Name {
						continue
					}
					account.Kind = &spec.PostgresReplicaAccount_Database{Database: &logical}
					value = &logical
				}
				p.Accounts = append(p.Accounts, account)
				edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: kind, Scope: scope, Name: row.Name}, Base: row.Revision, Spec: value, Servers: []string{p.GetServer()}})
			}
		}
		policies, err := tx.ListResources(ctx, scope, string(backuppolicy.Kind))
		if err != nil {
			return err
		}
		for _, row := range policies {
			var policy spec.BackupPolicy
			if err := proto.Unmarshal(row.Spec, &policy); err != nil {
				return err
			}
			if policy.GetVolume() == oldVolume {
				policy.Volume = p.GetSlot()
				edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: backuppolicy.Kind, Scope: scope, Name: row.Name}, Base: row.Revision, Spec: &policy})
			}
		}
		appEdits, appNotes, err := h.repointReplicaLinks(ctx, tx, db, p, endpoint)
		edits, notes = append(edits, appEdits...), append(notes, appNotes...)
		return err
	})
	return edits, notes, err
}

func (h *Handler) decodeResource(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) (proto.Message, error) {
	values, rejected, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: at, Spec: stored}})
	if err != nil {
		return nil, err
	}
	return values[0], rejected[0]
}

func (h *Handler) repointReplicaLinks(ctx context.Context, tx *store.Tx, db *placed, p *spec.PostgresReplica, endpoint string) ([]revision.Edit, []revision.Note, error) {
	edits, notes, err := revision.RepointServiceLinks(ctx, tx, db.ref, db.spec.GetApp().GetPostgresPrimaryAddress(), endpoint, p.GetPort(), p.GetServer(), h.decodeResource)
	if errors.Is(err, revision.ErrInvalid) {
		return nil, nil, replicaProblem("replica_link_cutover", err.Error())
	}
	for i := range notes {
		notes[i].Reason = "postgres_replica_apps"
	}
	if err != nil {
		return nil, nil, err
	}
	// A reader whose server has no working path to the promoted replica loses its
	// database: a warning, as a person may need to promote in an emergency (ADR 0134).
	var revokesSessions bool
	if h.agents != nil {
		if session, ok := h.agents.Session(p.GetServer()); ok {
			revokesSessions = session.CacheSessionRevocation()
		}
	}
	away, err := revision.ReadersAway(ctx, tx, db.ref, p.GetDatabaseId(), p.GetServer(), h.peerPath(ctx), db.spec.GetApp(), revokesSessions)
	return edits, append(notes, away...), err
}

// peerPath says whether one server has a working private path to another, as the
// private network last read it. With no private network, none has.
func (h *Handler) peerPath(ctx context.Context) func(from, to string) bool {
	mesh, err := h.meshNow(ctx)
	running := map[[2]string]bool{}
	if err == nil {
		for _, s := range mesh.GetServers() {
			for _, peer := range s.GetPeers() {
				running[[2]string{s.GetServerId(), peer.GetServerId()}] = peer.GetRunning()
			}
		}
	}
	return func(from, to string) bool { return running[[2]string{from, to}] }
}

func (h *Handler) checkPromotion(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	if err := h.checkCachePromotionAgent(ctx, p); err != nil {
		return err
	}
	vetoedAuto := p.GetPrimaryAway() && p.GetFailoverGeneration() > 0 && h.isFailoverVetoed(ctx, p.GetDatabaseId(), p.GetFailoverGeneration()-1)
	primaryAvailable := func() bool {
		if h.primaryServerRevoked(ctx, p.GetPrimaryServer()) || !h.replicaOnline(p.GetPrimaryServer()) {
			return false
		}
		if p.GetPrimaryAway() && p.GetFailoverGeneration() > 0 && h.primaryLocallyFenced(p.GetDatabaseId(), p.GetPrimaryServer(), p.GetFailoverGeneration()-1) {
			return false
		}
		if p.GetPrimaryAway() && h.primaryLayer3Fenced(ctx, scope, p) {
			return false
		}
		return true
	}
	if !vetoedAuto && p.GetPrimaryAway() == primaryAvailable() {
		return fault.New(revision.ErrPlanChanged, "the old primary's connection changed. Review a new plan so Dockwell can account for its writes")
	}
	read, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
	if err != nil || !read.GetInRecovery() || read.GetAddress() == "" || p.GetReplicaAddress() != "" && p.GetReplicaAddress() != read.GetAddress() {
		return fault.New(revision.ErrPlanChanged, "the standby is no longer ready for promotion. Restore it and review a new plan")
	}
	if !p.GetPrimaryAway() {
		primary, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, p, "")
		if err != nil || !replicaIsStreaming(p, read, primary) {
			return fault.New(revision.ErrPlanChanged, "the standby stopped streaming. Restore the private connection and review a new plan")
		}
	} else if !p.GetStaleConfirm() && h.staleStandby(read) {
		return fault.New(revision.ErrPlanChanged, "the standby's last replay is now more than five minutes old or unknown. Review a new plan to confirm the risk")
	}
	if !vetoedAuto && p.GetPrimaryAway() == primaryAvailable() {
		return fault.New(revision.ErrPlanChanged, "the old primary reconnected or went away during the checks. Review a new plan before promoting")
	}
	return nil
}

func (h *Handler) promoteReplica(ctx context.Context, scope string, p *spec.PostgresReplica) (string, error) { //nolint:unparam // called with dynamic scope by tests and runtime helpers
	return h.promoteReplicaFrom(ctx, scope, nil, p)
}

func (h *Handler) promoteReplicaFrom(ctx context.Context, scope string, was, p *spec.PostgresReplica) (string, error) {
	var acl *agentv1.ReplicaCacheACL
	if cacheReplicaEngine(p.GetEngine()) {
		if err := h.checkCachePromotionAgent(ctx, p); err != nil {
			return "", err
		}
		defer h.lockCacheReplicaACL(p.GetSlot())()
		var err error
		acl, err = h.cacheReplicaACL(ctx, scope, p)
		if err != nil {
			return "", fmt.Errorf("read managed user access before promotion: %w", err)
		}
	}
	if was.GetFailoverGeneration() > 0 && (was.GetAutomaticFailover() || p.GetPrimaryAway()) {
		gen := was.GetFailoverGeneration()
		if p.GetFailoverGeneration() > gen+1 {
			gen = p.GetFailoverGeneration() - 1
		}
		cLastGrantAt, cLastGrantGen := h.vetoLocalFailoverLease(p.GetDatabaseId(), gen)
		vetoRes, err := h.failoverLeaseCallResult(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, was, "", gen, nil, "", false)
		if err != nil {
			return "", fmt.Errorf("veto standby failover lease before promotion: %w", err)
		}
		// M12 / C7: when promoting an armed database with an unreachable primary,
		// wait until the 35 s monotonic lease barrier has elapsed on both C and R,
		// and whenever we waited, re-veto on both C and R and re-verify their grant
		// ages before making the standby writable so no race can slip a renewal in.
		if p.GetPrimaryAway() {
			barrierRemaining := func(cGrantAt time.Time, cGrantGen uint64, vr *agentv1.PostgresReplicaResult) time.Duration {
				var rem time.Duration
				if h.failover != nil {
					now := h.failover.nowMono()
					rem = max(rem, failoverBarrierDuration-now.Sub(h.failover.startedAt))
					if cGrantGen != 0 && cGrantGen <= gen && !cGrantAt.IsZero() {
						rem = max(rem, failoverBarrierDuration-now.Sub(cGrantAt))
					}
				}
				if vr != nil && (vr.GetVetoedGeneration() > 0 || vr.GetAgentUptimeMs() > 0 || vr.GetLastGrantAgeMs() != 0) {
					if ageMs := vr.GetLastGrantAgeMs(); ageMs >= 0 {
						if r := failoverBarrierDuration - time.Duration(ageMs)*time.Millisecond; r > rem {
							rem = r
						}
					}
					if uptimeMs := vr.GetAgentUptimeMs(); uptimeMs >= 0 {
						if r := failoverBarrierDuration - time.Duration(uptimeMs)*time.Millisecond; r > rem {
							rem = r
						}
					}
				}
				return rem
			}
			for attempt := range 3 {
				wait := barrierRemaining(cLastGrantAt, cLastGrantGen, vetoRes)
				if wait <= 0 {
					break
				}
				if attempt == 2 {
					return "", errors.New("primary renewed its failover write lease while waiting for the 35 s lease barrier; retry promotion once the primary stops renewing")
				}
				if err := h.waitFailoverBarrier(ctx, wait); err != nil {
					return "", fmt.Errorf("wait for failover lease barrier before promotion: %w", err)
				}
				cLastGrantAt, cLastGrantGen = h.vetoLocalFailoverLease(p.GetDatabaseId(), gen)
				vetoRes, err = h.failoverLeaseCallResult(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, was, "", gen, nil, "", false)
				if err != nil {
					return "", fmt.Errorf("re-veto standby failover lease after barrier wait: %w", err)
				}
			}
		}
		if h.db != nil {
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.AdoptDatabaseFailoverGeneration(ctx, p.GetDatabaseId(), max(gen+1, p.GetFailoverGeneration()), h.now())
				return err
			})
		}
	}
	receipt := h.fenceReceipt(ctx, p)
	if receipt == "" {
		fenced := !p.GetPrimaryAway()
		if fenced {
			if acl != nil {
				if _, err := h.replicaCallWithACL(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, p, "", acl); err != nil {
					return "", errors.Join(err, resource.ErrPostgresDrainAborted)
				}
			}
			if _, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_FENCE, p, ""); err != nil {
				return "", err
			}
		} else {
			fenced = h.tryReturningPrimaryFence(ctx, scope, p)
		}

		// Record the completed fence or queue the reviewed away fence before
		// making the standby writable. A restart can use the same decision.
		switch {
		case fenced:
			outcome := replicaFenceOutcome{State: "fenced", ServerName: h.replicaServerName(ctx, p.GetPrimaryServer())}
			if err := h.db.Update(ctx, func(tx *store.Tx) error { return recordReplicaFence(ctx, tx, p, outcome) }); err != nil {
				return "", err
			}
			receipt = "fenced"
		case h.primaryServerRevoked(ctx, p.GetPrimaryServer()):
			var state string
			if err := h.db.Update(ctx, func(tx *store.Tx) error {
				var err error
				state, err = retiredReplicaServer(ctx, tx, p.GetPrimaryServer())
				if err != nil {
					return err
				}
				if state == "" {
					state = "removed"
				}
				return recordReplicaFence(ctx, tx, p, replicaFenceOutcome{
					State:      state,
					ServerName: h.replicaServerName(ctx, p.GetPrimaryServer()),
				})
			}); err != nil {
				return "", err
			}
			receipt = state
		default:
			if err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, p.GetPrimaryServer(), scope, p); err != nil {
				return "", err
			}
			h.wakeReplicaJobs()
		}
	}
	if _, err := h.replicaCallWithACL(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PROMOTE, p, "", acl); err != nil {
		return "", err
	}
	if was.GetAutomaticFailover() {
		_ = h.failoverLeaseCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was, "", max(was.GetFailoverGeneration()+1, p.GetFailoverGeneration()), nil, "")
		h.wakeFailoverMesh()
	}
	if receipt == "" {
		receipt = h.fenceReceipt(ctx, p)
	}
	switch receipt {
	case "":
		return "Promoted the standby. Dockwell will retry fencing the old primary when its agent reconnects", nil
	case "revoked", "removed":
		return "Promoted the standby. The old primary's server lost access to Dockwell. Stop the old primary on that server", nil
	default:
		return "Fenced the old primary and promoted the standby. Both volumes are kept", nil
	}
}
