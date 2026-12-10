// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	defaultFailoverWaitSeconds   = 45
	minFailoverWaitSeconds       = 45
	maxFailoverWaitSeconds       = 600
	defaultFailoverMaxLagSeconds = 30
	minFailoverMaxLagSeconds     = 5
	maxFailoverMaxLagSeconds     = 900
	failoverLeaseWindow          = 30 * time.Second
	failoverWitnessFreshWindow   = 15 * time.Second
	failoverRecentOutageWindow   = 24 * time.Hour
)

type failoverRuntime struct {
	mu              sync.Mutex
	startedAt       time.Time
	controlServerID func() string
	meshWake        func()
	dbs             map[string]*failoverDBState
}

type failoverDBState struct {
	// Monotonic lease tracking (Go time.Time carries monotonic reading).
	lastGrantAt          time.Time
	lastGrantGen         uint64
	lastRenewAt          time.Time
	lastRemainingMs      int64
	lastPeerRecent       bool
	lastContainerRunning bool

	// Monotonic standby witness tracking.
	lastWitnessAt     time.Time
	lastWitnessServer string
	lastWitness       *agentv1.DatabaseWitnessReport

	// In-memory veto floor during promotion and M1 agent Hello states.
	vetoedGen   uint64
	agentStates map[string]*agentv1.DatabaseFailoverAgentState
}

func newFailoverRuntime() *failoverRuntime {
	return &failoverRuntime{
		startedAt: time.Now(),
		dbs:       make(map[string]*failoverDBState),
	}
}

func (f *failoverRuntime) dbLocked(dbID string) *failoverDBState {
	if f.dbs == nil {
		f.dbs = make(map[string]*failoverDBState)
	}
	st := f.dbs[dbID]
	if st == nil {
		st = &failoverDBState{agentStates: make(map[string]*agentv1.DatabaseFailoverAgentState)}
		f.dbs[dbID] = st
	}
	return st
}

// FailoverWith connects the failover lease manager to the control server ID,
// mesh distributor wake hook, and authenticated agent stream receiver.
func (h *Handler) FailoverWith(controlServerID func() string, meshWake func()) {
	if h.failover == nil {
		h.failover = newFailoverRuntime()
	}
	h.failover.mu.Lock()
	h.failover.controlServerID = controlServerID
	h.failover.meshWake = meshWake
	h.failover.mu.Unlock()
	if h.agents != nil {
		h.agents.OnDatabaseFailover(h)
	}
}

func (h *Handler) controlServerID() string {
	if h.failover == nil {
		return ""
	}
	h.failover.mu.Lock()
	fn := h.failover.controlServerID
	h.failover.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn()
}

func (h *Handler) wakeFailoverMesh() {
	if h.failover == nil {
		return
	}
	h.failover.mu.Lock()
	fn := h.failover.meshWake
	h.failover.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// AdoptAgentHello adopts each agent's persisted failover generation high-water
// marks and local fence flags into database_failover_state on connect (ADR 0137 M1).
func (h *Handler) AdoptAgentHello(ctx context.Context, serverID string, states []*agentv1.DatabaseFailoverAgentState) {
	if h.failover == nil || serverID == "" || len(states) == 0 {
		return
	}
	now := h.now()
	h.failover.mu.Lock()
	for _, st := range states {
		if st.GetDatabaseId() == "" {
			continue
		}
		db := h.failover.dbLocked(st.GetDatabaseId())
		db.agentStates[serverID] = proto.CloneOf(st)
		if st.GetVetoedGeneration() > db.vetoedGen {
			db.vetoedGen = st.GetVetoedGeneration()
		}
	}
	h.failover.mu.Unlock()

	if h.db == nil {
		return
	}
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		for _, st := range states {
			dbID := st.GetDatabaseId()
			if dbID == "" {
				continue
			}
			seen := max(st.GetHighestGeneration(), st.GetVetoedGeneration())
			if seen == 0 {
				continue
			}
			if _, err := tx.AdoptDatabaseFailoverGeneration(ctx, dbID, seen, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// HandleWitnessReport records the standby agent's latest witness observation.
func (h *Handler) HandleWitnessReport(_ context.Context, serverID string, report *agentv1.DatabaseWitnessReport) {
	if h.failover == nil || serverID == "" || report.GetDatabaseId() == "" {
		return
	}
	now := time.Now()
	h.failover.mu.Lock()
	db := h.failover.dbLocked(report.GetDatabaseId())
	db.lastWitness = proto.CloneOf(report)
	db.lastWitnessAt = now
	db.lastWitnessServer = serverID
	if report.GetVetoedGeneration() > db.vetoedGen {
		db.vetoedGen = report.GetVetoedGeneration()
	}
	h.failover.mu.Unlock()
}

// HandleLeaseRenew processes a primary agent's mTLS lease renewal request.
func (h *Handler) HandleLeaseRenew(ctx context.Context, serverID string, renew *agentv1.DatabaseLeaseRenew) *agentv1.DatabaseLeaseReply {
	if renew == nil || renew.GetDatabaseId() == "" {
		return nil
	}
	dbID := renew.GetDatabaseId()
	reply := &agentv1.DatabaseLeaseReply{
		DatabaseId: dbID,
		Generation: renew.GetGeneration(),
		Nonce:      slices.Clone(renew.GetNonce()),
	}

	active, storedState, svcFailover, err := h.lookupArmedFailover(ctx, dbID)
	if err != nil {
		return reply
	}

	var inMemVeto uint64
	var mismatch bool
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			inMemVeto = st.vetoedGen
			if ag := st.agentStates[serverID]; ag != nil && ag.GetLocallyFenced() {
				mismatch = true
			}
		}
		h.failover.mu.Unlock()
	}

	highWater := max(storedState.Generation, inMemVeto)
	var activeGen uint64
	if active != nil {
		activeGen = active.GetFailoverGeneration()
	}
	currentGen := max(highWater, activeGen)
	reply.CurrentGeneration = currentGen

	// Superseded generation or locally fenced / promoted primary -> explicit revoke.
	if renew.GetGeneration() == 0 ||
		renew.GetGeneration() < currentGen ||
		renew.GetGeneration() <= inMemVeto ||
		mismatch ||
		(active != nil && active.GetPromoted() && active.GetPrimaryServer() == serverID) {
		reply.Revoked = true
		return reply
	}

	// Only grant if this server is the committed armed primary and revision
	// agrees with the M1 high-water generation mark.
	if active == nil ||
		active.GetPromoted() ||
		!active.GetAutomaticFailover() ||
		!svcFailover.GetEnabled() ||
		active.GetPrimaryServer() != serverID ||
		activeGen != renew.GetGeneration() ||
		activeGen < highWater {
		return reply
	}

	now := time.Now()
	if h.failover != nil {
		h.failover.mu.Lock()
		st := h.failover.dbLocked(dbID)
		st.lastGrantAt = now
		st.lastGrantGen = activeGen
		st.lastRenewAt = now
		st.lastRemainingMs = renew.GetLeaseRemainingMs()
		st.lastPeerRecent = renew.GetPeerRenewedRecently()
		st.lastContainerRunning = renew.GetContainerRunning()
		h.failover.mu.Unlock()
	}

	reply.Granted = true
	reply.DurationMs = failoverLeaseWindow.Milliseconds()
	return reply
}

// DesiredDatabaseLeases computes the UDP 51827 peer lease firewall tuples for
// every armed automatic-failover database across the fleet mesh (ADR 0137).
func (h *Handler) DesiredDatabaseLeases(ctx context.Context, meshIPs map[string]string) map[string][]*agentv1.DatabaseLeaseDesired {
	if h.db == nil || h.keeper == nil || len(meshIPs) == 0 {
		return nil
	}
	var out map[string][]*agentv1.DatabaseLeaseDesired
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		var specs []store.StoredSpec
		for _, row := range rows {
			specs = append(specs, store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec})
		}
		decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, specs)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if rejected[i] != nil {
				continue
			}
			p, ok := decoded[i].(*spec.PostgresReplica)
			if !ok || p.GetPromoted() || !p.GetAutomaticFailover() {
				continue
			}
			pIP := meshIPs[p.GetPrimaryServer()]
			rIP := meshIPs[p.GetServer()]
			if pIP == "" || rIP == "" {
				continue
			}
			if out == nil {
				out = make(map[string][]*agentv1.DatabaseLeaseDesired)
			}
			out[p.GetPrimaryServer()] = append(out[p.GetPrimaryServer()], &agentv1.DatabaseLeaseDesired{
				DatabaseId:       p.GetDatabaseId(),
				Scope:            row.Scope,
				Service:          p.GetService(),
				Role:             "primary",
				PeerServerId:     p.GetServer(),
				PeerMeshIp:       rIP,
				ContainerAddress: p.GetPrimaryAddress(),
				ContainerPort:    p.GetPort(),
				Generation:       p.GetFailoverGeneration(),
			})
			out[p.GetServer()] = append(out[p.GetServer()], &agentv1.DatabaseLeaseDesired{
				DatabaseId:       p.GetDatabaseId(),
				Scope:            row.Scope,
				Service:          p.GetService(),
				Role:             "standby",
				PeerServerId:     p.GetPrimaryServer(),
				PeerMeshIp:       pIP,
				ContainerAddress: p.GetReplicaAddress(),
				ContainerPort:    p.GetPort(),
				Generation:       p.GetFailoverGeneration(),
			})
		}
		return nil
	})
	return out
}

func (h *Handler) lookupArmedFailover(ctx context.Context, dbID string) (*spec.PostgresReplica, store.DatabaseFailoverState, *spec.DatabaseFailover, error) {
	var replica *spec.PostgresReplica
	var storedState store.DatabaseFailoverState
	var svcFailover *spec.DatabaseFailover
	if h.db == nil {
		return nil, storedState, nil, nil
	}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		st, err := tx.GetDatabaseFailoverState(ctx, dbID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		storedState = st

		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		var matching []store.Resource
		var specs []store.StoredSpec
		for _, row := range rows {
			matching = append(matching, row)
			specs = append(specs, store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec})
		}
		if len(specs) == 0 {
			return nil
		}
		decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, specs)
		if err != nil {
			return err
		}
		var scope, serviceName string
		for i, row := range matching {
			if rejected[i] != nil {
				continue
			}
			p, ok := decoded[i].(*spec.PostgresReplica)
			if !ok || p.GetDatabaseId() != dbID {
				continue
			}
			if !p.GetPromoted() {
				replica = p
				scope = row.Scope
				serviceName = p.GetService()
				break
			}
			if replica == nil {
				replica = p
				scope = row.Scope
				serviceName = p.GetService()
			}
		}
		if scope != "" && serviceName != "" {
			svcRow, err := tx.GetResource(ctx, "service", scope, serviceName)
			if err == nil && len(svcRow.Spec) > 0 {
				vals, rej, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(svcRow.ID, svcRow.Kind, svcRow.Revision), Spec: svcRow.Spec}})
				if err == nil && rej[0] == nil {
					if svc, ok := vals[0].(*spec.Service); ok {
						svcFailover = svc.GetDatabaseFailover()
					}
				}
			}
		}
		return nil
	})
	return replica, storedState, svcFailover, err
}

func failoverAgentOutdated(serverID, name string) *connect.Error {
	name = cmp.Or(name, serverID)
	err := authapi.ReasonError(connect.CodeFailedPrecondition,
		fmt.Errorf("%s's agent needs an update before automatic database failover can be armed", name), "failover_agent_outdated")
	err.Meta().Set("Dockwell-Server-Id", serverID)
	err.Meta().Set("Dockwell-Server-Name", name)
	return err
}

// ConfigureDatabaseFailover plans turning automatic failover on, changing its
// bounds, or turning it off (ADR 0137).
func (h *Handler) ConfigureDatabaseFailover(ctx context.Context, req *connect.Request[v1.ConfigureDatabaseFailoverRequest]) (*connect.Response[v1.ConfigureDatabaseFailoverResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan automatic failover. Check its fleet mesh")
	}
	planner, ok := h.changes.(replicaPlanner)
	if !ok {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan automatic failover. Check its fleet mesh")
	}

	engine, supported := database.ReplicaEngine(p.db.GetEngine())
	if !supported || len(p.servers) != 1 {
		return nil, replicaProblem("needs_database_primary", "Automatic failover needs a single managed primary database")
	}
	if engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return nil, replicaProblem("failover_engine_unsupported", "Automatic failover currently supports PostgreSQL. MySQL, MariaDB, Redis and Valkey failover are planned in a later update")
	}

	rows, err := h.replicas(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	var activeStandbys []replicaStoreRow
	for _, r := range rows {
		if !r.spec.GetPromoted() {
			activeStandbys = append(activeStandbys, r)
		}
	}

	currentPolicy := p.spec.GetDatabaseFailover()
	if !m.GetEnabled() {
		if !currentPolicy.GetEnabled() {
			return nil, replicaProblem("failover_already_off", "Automatic failover is already turned off for "+p.ref.Name)
		}
		nextSvc := proto.CloneOf(p.spec)
		nextSvc.Revisions = nil
		nextPolicy := proto.CloneOf(currentPolicy)
		if nextPolicy == nil {
			nextPolicy = &spec.DatabaseFailover{}
		}
		nextPolicy.Enabled = false
		nextSvc.DatabaseFailover = nextPolicy

		edits := []revision.Edit{{
			Ref:                  p.ref,
			Spec:                 nextSvc,
			Base:                 p.revision,
			Servers:              []string{p.servers[0].ID},
			SetsDatabaseFailover: true,
		}}
		for _, r := range activeStandbys {
			if !r.spec.GetAutomaticFailover() {
				continue
			}
			nextRep := proto.CloneOf(r.spec)
			nextRep.AutomaticFailover = false
			nextRep.FailoverLeaseKey = nil
			edits = append(edits, revision.Edit{
				Ref:     resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: r.row.Name},
				Spec:    nextRep,
				Base:    r.row.Revision,
				Servers: []string{nextRep.GetServer()},
			})
		}
		summaryMsg := changesummary.New(changesummary.DatabaseFailoverPolicy, map[string]string{
			"action":   "disable",
			"database": p.ref.Name,
		})
		summary := changesummary.English(summaryMsg)
		notes := []revision.Note{{
			Reason:  "database_failover_disable",
			Ref:     p.ref,
			Message: fmt.Sprintf("Remove write leases from %s and its standby and restore the primary's Docker restart policy without restarting %s.", p.servers[0].Name, p.ref.Name),
		}}
		change, err := planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
			return h.replicaEngine.Propose(ctx, revision.Proposal{
				Summary:        summary,
				SummaryMessage: summaryMsg,
				Actor:          by.Actor,
				Via:            by.Via,
				Edits:          edits,
				Notes:          notes,
				Records:        h.recordReplicaPlan(by, p.ref, summary),
			})
		})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&v1.ConfigureDatabaseFailoverResponse{Change: change}), nil
	}

	// Turning on or updating automatic failover.
	mode := m.GetMode()
	if mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED {
		mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
	}
	if mode != spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC {
		return nil, replicaProblem("failover_mode_unsupported", "Synchronous automatic failover is planned in a later update. Choose asynchronous failover")
	}
	waitSec := m.GetWaitSeconds()
	if waitSec == 0 {
		waitSec = defaultFailoverWaitSeconds
	}
	if waitSec < minFailoverWaitSeconds || waitSec > maxFailoverWaitSeconds {
		return nil, replicaProblem("failover_invalid_bounds", fmt.Sprintf("Wait time must be between %d and %d seconds", minFailoverWaitSeconds, maxFailoverWaitSeconds))
	}
	maxLagSec := m.GetMaxLagSeconds()
	if maxLagSec == 0 {
		maxLagSec = defaultFailoverMaxLagSeconds
	}
	if maxLagSec < minFailoverMaxLagSeconds || maxLagSec > maxFailoverMaxLagSeconds {
		return nil, replicaProblem("failover_invalid_bounds", fmt.Sprintf("Max replication lag must be between %d and %d seconds", minFailoverMaxLagSeconds, maxFailoverMaxLagSeconds))
	}

	if len(activeStandbys) == 0 {
		return nil, replicaProblem("failover_needs_standby", "Automatic failover needs a streaming standby on another server. Add a replica first")
	}
	if len(activeStandbys) > 1 {
		return nil, replicaProblem("failover_single_standby", "Automatic failover currently supports one standby. Remove extra replicas before turning it on")
	}
	standbyRow := activeStandbys[0]
	primaryID := p.servers[0].ID
	primaryName := p.servers[0].Name
	standbyID := standbyRow.spec.GetServer()
	standbyName := h.replicaServerName(ctx, standbyID)

	ctrlID := h.controlServerID()
	if ctrlID == "" || ctrlID == primaryID || ctrlID == standbyID || primaryID == standbyID {
		return nil, replicaProblem("failover_needs_three_servers", "Automatic failover needs the control server, primary and standby on three separate servers so no single server failure causes a split-brain decision. Add a third server and place the standby there")
	}

	if err := h.checkFailoverMesh(ctx, primaryID, standbyID, ctrlID); err != nil {
		return nil, err
	}
	if err := h.checkFailoverAgent(primaryID, primaryName); err != nil {
		return nil, err
	}
	if err := h.checkFailoverAgent(standbyID, standbyName); err != nil {
		return nil, err
	}

	major := database.Major(p.spec.GetApp().GetImage())
	if err := promotionLayout(p, major); err != nil {
		return nil, err
	}

	// Verify standby is streaming and healthy before arming.
	standbyState, err := h.replicaCall(ctx, standbyID, p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, standbyRow.spec, "")
	if err != nil || !standbyState.GetInRecovery() || standbyState.GetAddress() == "" {
		return nil, replicaProblem("failover_not_streaming", "The standby is not ready in recovery. Check the standby and try again")
	}
	probe := proto.CloneOf(standbyRow.spec)
	probe.ReplicaAddress = standbyState.GetAddress()
	primaryState, err := h.replicaCall(ctx, primaryID, p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, probe, "")
	if err != nil || !replicaIsStreaming(probe, standbyState, primaryState) {
		return nil, replicaProblem("failover_not_streaming", "The standby is not streaming from the primary. Restore replication on the private network before turning on automatic failover")
	}

	// M1: verify control plane and agents agree on generation and primary is not locally fenced.
	storedState, recentOutage, autoReboot, err := h.failoverPreflightDB(ctx, p.db.GetId(), primaryID, standbyID)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	maxAgentGen, mismatch := h.checkFailoverGenerationAgreement(p.db.GetId(), primaryID, standbyID, standbyRow.spec, storedState)
	if mismatch {
		return nil, replicaProblem("failover_restore_mismatch", "An agent holds a newer failover generation or local fence for this database than this control server's record. Resolve the control-plane restore state before arming failover")
	}

	nextPolicy := &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          mode,
		WaitSeconds:   waitSec,
		MaxLagSeconds: maxLagSec,
	}
	nextSvc := proto.CloneOf(p.spec)
	nextSvc.Revisions = nil
	nextSvc.DatabaseFailover = nextPolicy

	alreadyArmed := currentPolicy.GetEnabled() && standbyRow.spec.GetAutomaticFailover()
	if alreadyArmed && proto.Equal(currentPolicy, nextPolicy) {
		return nil, replicaProblem("failover_unchanged", "Automatic failover already uses those settings")
	}

	edits := []revision.Edit{{
		Ref:                  p.ref,
		Spec:                 nextSvc,
		Base:                 p.revision,
		Servers:              []string{primaryID},
		SetsDatabaseFailover: true,
	}}
	notes := []revision.Note{{
		Reason:  "database_failover_async",
		Ref:     p.ref,
		Message: fmt.Sprintf("Asynchronous failover can lose up to %d s of uncommitted or unshipped writes if %s stops suddenly. Failing over does not re-arm automatically.", maxLagSec, primaryName),
	}}

	action := "update"
	if !alreadyArmed {
		action = "enable"
		nextGen := max(storedState.Generation, standbyRow.spec.GetFailoverGeneration(), maxAgentGen) + 1
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, h.fail(ctx, err)
		}
		nextRep := proto.CloneOf(standbyRow.spec)
		nextRep.AutomaticFailover = true
		nextRep.FailoverGeneration = nextGen
		nextRep.FailoverLeaseKey = key
		edits = append(edits, revision.Edit{
			Ref:     resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: standbyRow.row.Name},
			Spec:    nextRep,
			Base:    standbyRow.row.Revision,
			Servers: []string{standbyID},
		})
		// ADR 0137 M4: clear fact-consequence-fix note about stopping the agent.
		notes = append(notes, revision.Note{
			Reason:  "database_failover_agent_stop",
			Ref:     p.ref,
			Message: fmt.Sprintf("Stopping or uninstalling the Dockwell agent on %s stops renewing the write lease, so %s stops taking connections after 30 s. Turn off automatic failover before stopping the agent.", primaryName, p.ref.Name),
		})
		if recentOutage {
			notes = append(notes, revision.Note{
				Reason:  "database_failover_recent_outage",
				Ref:     p.ref,
				Message: standbyName + " went down or failed over in the last 24 hours. Make sure it is stable before relying on it for automatic failover.",
			})
		}
		if autoReboot {
			notes = append(notes, revision.Note{
				Reason:  "database_failover_auto_reboot",
				Ref:     p.ref,
				Message: fmt.Sprintf("Automatic OS reboots are enabled on %s. Unattended reboots outside Dockwell can trigger automatic failover; use Dockwell's managed reboot or turn off automatic reboots on that server.", primaryName),
			})
		}
	}

	summaryMsg := changesummary.New(changesummary.DatabaseFailoverPolicy, map[string]string{
		"action":   action,
		"database": p.ref.Name,
	})
	summary := changesummary.English(summaryMsg)
	change, err := planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{
			Summary:        summary,
			SummaryMessage: summaryMsg,
			Actor:          by.Actor,
			Via:            by.Via,
			Edits:          edits,
			Notes:          notes,
			Records:        h.recordReplicaPlan(by, p.ref, summary),
		})
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.ConfigureDatabaseFailoverResponse{Change: change}), nil
}

func (h *Handler) checkFailoverMesh(ctx context.Context, primaryID, standbyID, ctrlID string) error {
	if h.replicaMesh == nil {
		return replicaProblem("mesh_off", "The private network is off. Turn on the private network from Servers first")
	}
	meshStatus, err := h.replicaMesh(ctx)
	if err != nil {
		return h.fail(ctx, err)
	}
	servers := meshStatus.GetServers()
	pi := slices.IndexFunc(servers, func(s *v1.ServerMesh) bool { return s.GetServerId() == primaryID })
	if pi < 0 || servers[pi].GetAddress() == "" {
		return replicaProblem("mesh_off", "The primary is not on the private network. Turn on the private network from Servers first")
	}
	peers := servers[pi].GetPeers()
	ri := slices.IndexFunc(peers, func(p *v1.ServerMeshPeer) bool { return p.GetServerId() == standbyID })
	if ri < 0 || !peers[ri].GetRunning() {
		return replicaProblem("mesh_peer_down", "The primary and standby do not have an active private network tunnel. Check the private network from Servers")
	}
	if ctrlID != "" && meshStatus.GetRelayServerId() == ctrlID && (peers[ri].GetRelayServer() != "" || peers[ri].GetPath() == "relay") {
		return replicaProblem("failover_relayed_through_control", "The tunnel between the primary and standby is relayed through the control server, so a control-server outage would break peer lease renewal. Give the primary and standby a direct private network path first")
	}
	return nil
}

func (h *Handler) checkFailoverAgent(serverID, serverName string) error {
	if h.replicaConnected != nil {
		if !h.replicaConnected(serverID) {
			return replicaProblem("failover_agent_offline", cmp.Or(serverName, serverID)+" is offline. Reconnect its agent before changing automatic failover")
		}
		return nil
	}
	s, ok := h.agents.Session(serverID)
	if !ok {
		return replicaProblem("failover_agent_offline", cmp.Or(serverName, serverID)+" is offline. Reconnect its agent before changing automatic failover")
	}
	if !s.DatabaseFailoverLease() {
		if problem := s.DatabaseFailoverLeaseProblem(); problem != "" {
			return replicaProblem("failover_kernel_unsupported", fmt.Sprintf("%s cannot enforce failover write leases: %s", cmp.Or(serverName, serverID), problem))
		}
		return failoverAgentOutdated(serverID, serverName)
	}
	return nil
}

func (h *Handler) failoverPreflightDB(ctx context.Context, dbID, primaryID, standbyID string) (store.DatabaseFailoverState, bool, bool, error) {
	var storedState store.DatabaseFailoverState
	var recentOutage, autoReboot bool
	since := h.now().Add(-failoverRecentOutageWindow)
	err := h.db.View(ctx, func(tx *store.Tx) error {
		st, err := tx.GetDatabaseFailoverState(ctx, dbID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		storedState = st
		if _, hadFailover, err := tx.RecentServerFailover(ctx, standbyID, since); err == nil && hadFailover {
			recentOutage = true
		}
		if !recentOutage {
			if hadDown, err := tx.RecentServerDown(ctx, standbyID, since); err == nil && hadDown {
				recentOutage = true
			}
		}
		row, err := tx.GetResource(ctx, "updates.schedule", primaryID, "automatic-updates")
		if err == nil && len(row.Spec) > 0 {
			var sched spec.AutomaticUpdateSchedule
			if proto.Unmarshal(row.Spec, &sched) == nil && (sched.GetRebootTime() != "" || sched.GetKeepNativeReboot()) {
				autoReboot = true
			}
		}
		return nil
	})
	return storedState, recentOutage, autoReboot, err
}

func (h *Handler) checkFailoverGenerationAgreement(dbID, primaryID, standbyID string, replica *spec.PostgresReplica, stored store.DatabaseFailoverState) (uint64, bool) {
	var maxGen uint64
	mismatch := false
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			maxGen = max(maxGen, st.vetoedGen)
			for srvID, ag := range st.agentStates {
				maxGen = max(maxGen, ag.GetHighestGeneration(), ag.GetVetoedGeneration())
				if srvID == primaryID && ag.GetLocallyFenced() {
					mismatch = true
				}
			}
		}
		h.failover.mu.Unlock()
	}
	if h.agents != nil {
		for _, srvID := range []string{primaryID, standbyID} {
			if sess, ok := h.agents.Session(srvID); ok {
				for _, ag := range sess.DatabaseFailoverStates() {
					if ag.GetDatabaseId() != dbID {
						continue
					}
					maxGen = max(maxGen, ag.GetHighestGeneration(), ag.GetVetoedGeneration())
					if srvID == primaryID && ag.GetLocallyFenced() {
						mismatch = true
					}
				}
			}
		}
	}
	if replica != nil && replica.GetAutomaticFailover() && (stored.Generation > replica.GetFailoverGeneration() || maxGen > replica.GetFailoverGeneration()) {
		mismatch = true
	}
	return maxGen, mismatch
}

// applyFailoverLease arms or disarms write leases on standby and primary without
// restarting the database container (ADR 0137).
func (h *Handler) applyFailoverLease(ctx context.Context, scope string, was, next *spec.PostgresReplica) (string, error) {
	if next.GetAutomaticFailover() {
		now := h.now()
		if h.db != nil {
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.AdoptDatabaseFailoverGeneration(ctx, next.GetDatabaseId(), next.GetFailoverGeneration(), now)
				return err
			})
		}
		primaryIP, standbyIP := h.meshServerIPs(ctx, next.GetPrimaryServer(), next.GetServer())
		// Wake mesh first so UDP 51827 firewall rules begin rolling out immediately.
		h.wakeFailoverMesh()

		// Arm standby first, then primary.
		if err := h.failoverLeaseCall(ctx, next.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE, next, "standby", next.GetFailoverGeneration(), next.GetFailoverLeaseKey(), primaryIP); err != nil {
			return "", fmt.Errorf("arm standby failover lease: %w", err)
		}
		if err := h.failoverLeaseCall(ctx, next.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE, next, "primary", next.GetFailoverGeneration(), next.GetFailoverLeaseKey(), standbyIP); err != nil {
			_ = h.failoverLeaseCall(context.WithoutCancel(ctx), next.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, next, "", next.GetFailoverGeneration(), nil, "")
			return "", fmt.Errorf("arm primary failover lease: %w", err)
		}
		h.wakeFailoverMesh()
		return "Armed automatic failover write lease on standby and primary", nil
	}

	// Disarm primary first (if online), then standby.
	gen := max(was.GetFailoverGeneration(), next.GetFailoverGeneration())
	if h.replicaOnline(was.GetPrimaryServer()) {
		if err := h.failoverLeaseCall(ctx, was.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was, "", gen, nil, ""); err != nil {
			return "", fmt.Errorf("disarm primary failover lease: %w", err)
		}
	} else {
		_ = h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was.GetPrimaryServer(), scope, was)
	}
	if h.replicaOnline(was.GetServer()) {
		if err := h.failoverLeaseCall(ctx, was.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was, "", gen, nil, ""); err != nil {
			return "", fmt.Errorf("disarm standby failover lease: %w", err)
		}
	} else {
		_ = h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was.GetServer(), scope, was)
	}
	h.wakeFailoverMesh()
	return "Turned off automatic failover and removed write leases", nil
}

func (h *Handler) meshServerIPs(ctx context.Context, primaryID, standbyID string) (string, string) {
	if h.replicaMesh == nil {
		return "", ""
	}
	meshStatus, err := h.replicaMesh(ctx)
	if err != nil {
		return "", ""
	}
	var pIP, rIP string
	for _, s := range meshStatus.GetServers() {
		addr := stripMeshPrefix(s.GetAddress())
		if s.GetServerId() == primaryID {
			pIP = addr
		}
		if s.GetServerId() == standbyID {
			rIP = addr
		}
	}
	return pIP, rIP
}

func stripMeshPrefix(raw string) string {
	if p, err := netip.ParsePrefix(strings.TrimSpace(raw)); err == nil {
		return p.Addr().String()
	}
	return strings.TrimSpace(raw)
}

func (h *Handler) failoverLeaseCall(ctx context.Context, server, scope string, op agentv1.PostgresReplicaCall_Operation, p *spec.PostgresReplica, role string, gen uint64, key []byte, peerMeshIP string) error {
	ask := proto.CloneOf(p)
	ask.Accounts = nil
	ask.Password = ""
	ask.SourcePassword = ""
	ask.FailoverLeaseKey = nil
	call := &agentv1.PostgresReplicaCall{
		Scope:          scope,
		Operation:      op,
		Replica:        ask,
		ReplicaAddress: role,
		Generation:     gen,
		LeaseKey:       slices.Clone(key),
		PeerMeshIp:     peerMeshIP,
	}
	if h.replicaRPC != nil {
		_, err := h.replicaRPC(ctx, server, call)
		return err
	}
	s, ok := h.agents.Session(server)
	if !ok {
		return fmt.Errorf("%w: reconnect the server's agent", resource.ErrNotConnected)
	}
	_, err := s.PostgresReplica(ctx, call)
	return err
}

// buildFailoverStatus computes DatabaseFailoverStatus for ListDatabaseReplicas.
func (h *Handler) buildFailoverStatus(ctx context.Context, p *placed, engine spec.ReplicaEngine, rows []replicaStoreRow, replicas []*v1.DatabaseReplica, meshEnabled bool) *v1.DatabaseFailoverStatus {
	policy := p.spec.GetDatabaseFailover()
	out := &v1.DatabaseFailoverStatus{
		Enabled:       policy.GetEnabled(),
		State:         "off",
		Mode:          policy.GetMode(),
		WaitSeconds:   policy.GetWaitSeconds(),
		MaxLagSeconds: policy.GetMaxLagSeconds(),
	}
	if out.Mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED {
		out.Mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
	}
	if out.WaitSeconds == 0 {
		out.WaitSeconds = defaultFailoverWaitSeconds
	}
	if out.MaxLagSeconds == 0 {
		out.MaxLagSeconds = defaultFailoverMaxLagSeconds
	}
	if len(p.servers) == 1 {
		out.PrimaryServerId = p.servers[0].ID
		out.PrimaryServerName = p.servers[0].Name
	}

	var storedState store.DatabaseFailoverState
	var activeServers int
	if h.db != nil {
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			if st, err := tx.GetDatabaseFailoverState(ctx, p.db.GetId()); err == nil {
				storedState = st
			}
			if list, err := tx.ListServers(ctx); err == nil {
				for i := range list {
					if list[i].RevokedAt == nil {
						activeServers++
					}
				}
			}
			return nil
		})
	}
	if storedState.LastOutcome != "" {
		lo := &v1.DatabaseFailoverLastOutcome{
			ChangeId:       storedState.LastChangeID,
			FromServerId:   storedState.LastFromServer,
			FromServerName: storedState.LastFromName,
			ToServerId:     storedState.LastToServer,
			ToServerName:   storedState.LastToName,
			Synchronous:    storedState.LastSyncMode,
			Outcome:        storedState.LastOutcome,
			Reason:         storedState.LastReason,
		}
		if !storedState.LastFailoverAt.IsZero() {
			lo.At = timestamppb.New(storedState.LastFailoverAt)
		}
		if storedState.LastLagSeconds >= 0 {
			v := storedState.LastLagSeconds
			lo.LagSeconds = &v
		}
		if storedState.LastLagBytes >= 0 {
			v := storedState.LastLagBytes
			lo.LagBytes = &v
		}
		out.LastOutcome = lo
	}

	var activeStandbys []replicaStoreRow
	var retiredRow *replicaStoreRow
	for i := range rows {
		if !rows[i].spec.GetPromoted() {
			activeStandbys = append(activeStandbys, rows[i])
		} else {
			retiredRow = &rows[i]
		}
	}
	if len(activeStandbys) == 1 {
		out.StandbyServerId = activeStandbys[0].spec.GetServer()
		out.StandbyServerName = h.replicaServerName(ctx, out.StandbyServerId)
		out.Generation = activeStandbys[0].spec.GetFailoverGeneration()
	}

	// Hide on single-server installs (ADR 0137).
	if activeServers <= 1 && !policy.GetEnabled() {
		out.ReasonCode = "single_server"
		return out
	}

	// Engine check.
	if engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		out.ReasonCode = "failover_engine_unsupported"
		out.Reason = "Automatic failover currently supports PostgreSQL."
		return out
	}

	// Check if recently failed over and awaiting rebuild.
	if !policy.GetEnabled() && storedState.LastOutcome == "promoted" && len(activeStandbys) == 0 && retiredRow != nil {
		out.State = "failed_over"
		out.RebuildServerId = retiredRow.spec.GetPrimaryServer()
		out.RebuildServerName = h.replicaServerName(ctx, out.RebuildServerId)
		out.CanRebuild = h.replicaOnline(out.RebuildServerId)
	}

	// If currently off, evaluate prerequisites so the panel can display the exact
	// action (Add server, Open private network, Update agent, Add standby, or Turn on).
	if !policy.GetEnabled() {
		if !meshEnabled {
			out.ReasonCode = "mesh_off"
			out.Reason = "Turn on the private network on Servers before enabling automatic failover."
			return out
		}
		if activeServers < 3 {
			out.ReasonCode = "failover_needs_three_servers"
			out.Reason = "Automatic failover needs 3 servers: the control server, primary and standby on separate servers."
			return out
		}
		if len(activeStandbys) == 0 {
			out.ReasonCode = "failover_needs_standby"
			out.Reason = "Add a streaming standby on a separate server to turn on automatic failover."
			return out
		}
		if len(activeStandbys) > 1 {
			out.ReasonCode = "failover_single_standby"
			out.Reason = "Automatic failover currently supports one standby. Remove extra replicas first."
			return out
		}
		ctrlID := h.controlServerID()
		if ctrlID == "" || ctrlID == out.PrimaryServerId || ctrlID == out.StandbyServerId {
			out.ReasonCode = "failover_needs_three_servers"
			out.Reason = "Automatic failover needs the control server, primary and standby on three separate servers."
			return out
		}
		if err := h.checkFailoverMesh(ctx, out.PrimaryServerId, out.StandbyServerId, ctrlID); err != nil {
			out.ReasonCode = reasonCodeOf(err)
			out.Reason = err.Error()
			return out
		}
		for _, pair := range [][2]string{{out.PrimaryServerId, out.PrimaryServerName}, {out.StandbyServerId, out.StandbyServerName}} {
			err := h.checkFailoverAgent(pair[0], pair[1])
			if err == nil {
				continue
			}
			out.ReasonCode = reasonCodeOf(err)
			out.Reason = err.Error()
			out.BlockingServerId = pair[0]
			out.BlockingServerName = pair[1]
			return out
		}
		if _, mismatch := h.checkFailoverGenerationAgreement(p.db.GetId(), out.PrimaryServerId, out.StandbyServerId, activeStandbys[0].spec, storedState); mismatch {
			out.State = "paused"
			out.ReasonCode = "failover_restore_mismatch"
			out.Reason = "An agent holds a newer failover generation or local fence than this control server."
			return out
		}
		// Check whether the single standby is streaming.
		streaming := false
		for _, rep := range replicas {
			if rep.GetServerId() == out.StandbyServerId && rep.GetState() == "streaming" {
				streaming = true
				break
			}
		}
		if !streaming {
			out.ReasonCode = "failover_not_streaming"
			out.Reason = "Wait for the standby to finish seeding and stream from the primary."
			return out
		}
		out.CanEnable = true
		return out
	}

	// Currently enabled: report live armed/paused/degraded/restore_mismatch state.
	out.State = "armed"
	out.CanEnable = true

	var standbyRow *replicaStoreRow
	if len(activeStandbys) == 1 {
		standbyRow = &activeStandbys[0]
	}
	if standbyRow == nil {
		out.State = "degraded"
		out.ReasonCode = "failover_needs_standby"
		out.Reason = "No active standby is attached to this database."
		return out
	}

	if _, mismatch := h.checkFailoverGenerationAgreement(p.db.GetId(), out.PrimaryServerId, out.StandbyServerId, standbyRow.spec, storedState); mismatch {
		out.State = "paused"
		out.ReasonCode = "failover_restore_mismatch"
		out.Reason = "Failover is suspended because an agent reports a newer generation or local fence than this control server."
		return out
	}

	// Populate live lease & witness telemetry from monotonic memory state.
	now := time.Now()
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[p.db.GetId()]; st != nil {
			if !st.lastGrantAt.IsZero() && st.lastGrantGen == out.Generation {
				elapsed := now.Sub(st.lastGrantAt)
				if elapsed < failoverLeaseWindow {
					out.LeaseValid = true
					out.LeaseRemainingMs = (failoverLeaseWindow - elapsed).Milliseconds()
					if st.lastPeerRecent {
						out.LeaseRenewedBy = "both"
					} else {
						out.LeaseRenewedBy = "control"
					}
				}
			}
			if st.lastWitness != nil && st.lastWitnessServer == out.StandbyServerId && now.Sub(st.lastWitnessAt) <= failoverWitnessFreshWindow {
				repState := st.lastWitness.GetReplicationState()
				out.WitnessOk = st.lastWitness.GetInRecovery() && repState != "stopped" && repState != "broken" && repState != "target_fenced"
				if !out.LeaseValid && st.lastWitness.GetLastGrantAgeMs() >= 0 && time.Duration(st.lastWitness.GetLastGrantAgeMs())*time.Millisecond < failoverLeaseWindow {
					out.LeaseValid = true
					out.LeaseRemainingMs = (failoverLeaseWindow - time.Duration(st.lastWitness.GetLastGrantAgeMs())*time.Millisecond).Milliseconds()
					out.LeaseRenewedBy = "standby"
				}
			}
		}
		h.failover.mu.Unlock()
	}

	// Check degraded / paused conditions.
	for _, pair := range [][2]string{{out.PrimaryServerId, out.PrimaryServerName}, {out.StandbyServerId, out.StandbyServerName}} {
		err := h.checkFailoverAgent(pair[0], pair[1])
		if err == nil {
			continue
		}
		code := reasonCodeOf(err)
		if code == "failover_agent_outdated" || code == "failover_kernel_unsupported" {
			out.State = "paused"
			out.ReasonCode = code
			out.Reason = err.Error()
			out.BlockingServerId = pair[0]
			out.BlockingServerName = pair[1]
			return out
		}
	}
	if !h.replicaOnline(out.StandbyServerId) {
		out.State = "degraded"
		out.ReasonCode = "failover_standby_offline"
		out.Reason = fmt.Sprintf("Standby %s is unreachable, so automatic failover cannot run until it reconnects.", out.StandbyServerName)
		out.BlockingServerId = out.StandbyServerId
		out.BlockingServerName = out.StandbyServerName
		return out
	}
	if err := h.checkFailoverMesh(ctx, out.PrimaryServerId, out.StandbyServerId, h.controlServerID()); err != nil {
		out.State = "degraded"
		out.ReasonCode = reasonCodeOf(err)
		out.Reason = err.Error()
		return out
	}
	return out
}

func reasonCodeOf(err error) string {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		if code := cerr.Meta().Get("Dockwell-Error"); code != "" {
			return code
		}
	}
	return "failover_unavailable"
}
