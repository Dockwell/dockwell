// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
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
	"github.com/dockwell/dockwell/internal/control/agentapi"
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
	failoverBarrierDuration      = 35 * time.Second
	failoverWitnessFreshWindow   = 15 * time.Second
	failoverReportingIntervalSec = 15
	failoverRecentOutageWindow   = 24 * time.Hour
	failoverCorroborateAfter     = 10 * time.Second
	failoverStartupMinHold       = 60 * time.Second
	failoverPostMaintGrace       = 60 * time.Second
	failoverCoordinatorTick      = 1 * time.Second
	failoverFailedProbeInterval  = 60 * time.Second
	failoverSyncStallAfter       = 30 * time.Second
)

type failoverRuntime struct {
	mu                    sync.Mutex
	startedAt             time.Time
	clock                 func() time.Time
	bootID                string
	nowFn                 func() time.Time
	barrierWait           func(context.Context, time.Duration) error
	onRenewAfterVetoCheck func()
	beforeRecordPromotion func(context.Context)
	controlServerID       func() string
	meshWake              func()
	dbs                   map[string]*failoverDBState
	maintGraceUntil       map[string]time.Time

	// Timing overrides for deterministic unit tests (zero uses ADR 0137 defaults).
	corroborateAfter    time.Duration
	barrierDuration     time.Duration
	startupMinHold      time.Duration
	postMaintGrace      time.Duration
	tickInterval        time.Duration
	failedProbeInterval time.Duration
	syncStallAfter      time.Duration
	monoNow             func() time.Time
}

func (f *failoverRuntime) nowMono() time.Time {
	if f != nil && f.monoNow != nil {
		return f.monoNow()
	}
	if f != nil && f.nowFn != nil {
		return f.nowFn()
	}
	if f != nil && f.clock != nil {
		return f.clock()
	}
	return time.Now()
}

type failoverDBState struct {
	evidenceLoaded           bool
	recoveredEvidence        *failoverEvidenceKey
	recoveredSyncInvalidated bool
	recoveredSyncFlushLSN    string
	evidenceKey              failoverEvidenceKey
	evidenceLimit            time.Duration
	evidenceRetryAt          time.Time
	lastSavedGrant           time.Time
	syncInvalidatedAt        time.Time
	lastRenewalTimed         bool

	// Monotonic lease tracking.
	lastGrantAt          time.Time
	lastGrantGen         uint64
	lastRenewAt          time.Time
	lastRemainingMs      int64
	lastPeerRecent       bool
	renewalTiming        failoverRenewalTiming
	primaryStopPendingAt time.Time
	peerStopPendingAt    time.Time

	// Primary-reported WAL flush telemetry for H2 lag bounding and Slice 2 sync confirmation.
	lastPrimaryFlushLSN      string
	lastReplicaFlushLSN      string
	lastPrimaryWALAt         time.Time
	engineLag                engineLagTelemetry
	lastPrimarySyncState     string
	lastPrimaryReplicaState  string
	lastPrimaryLiveSyncNames string
	lastPrimarySyncWaiters   int32
	lastPrimarySyncSampled   bool
	syncConfirmedSince       time.Time
	lastSyncConfirmedAt      time.Time
	syncEnabledAt            time.Time
	syncSwitchFlushLSN       string

	// Monotonic standby witness tracking.
	lastWitnessAt     time.Time
	lastWitnessServer string
	lastWitness       *agentv1.DatabaseWitnessReport
	lastReceivedLSN   string

	// Last confirmed healthy streaming lag observed before an outage.
	lastStreamingAt       time.Time
	lastStreamingLagSec   int64
	lastStreamingLagBytes int64
	hasStreamingSample    bool

	// Coordinator live state machine for this database.
	primarySilentSince           time.Time
	countdownStartedAt           time.Time
	countdownDeadline            time.Time
	countdownWallEnd             time.Time
	vetoedForPromotion           bool
	promoting                    bool
	promotingGen                 uint64
	promotingSvcName             string
	promotingPrimaryID           string
	promotingPrimary             string
	promotingStandbyID           string
	promotingStandby             string
	activeChangeID               string
	activeLagSec                 int64
	activeLagBytes               int64
	activeLossBoundSeconds       *int64
	activeSyncMode               bool
	syncStandbyDisconnectedSince time.Time
	syncStalled                  bool
	cancelledOutage              bool
	heldBackOutage               bool
	pauseReasonCode              string
	pauseReason                  string
	retryCause                   string
	retryCount                   int
	blockingChangeID             string
	blockingServerID             string
	blockingServerName           string
	lastFailedProbeAt            time.Time
	lastFailedProbeChangeID      string
	lastLeftoverProbeAt          time.Time
	lastLeftoverStandbyOK        bool

	// In-memory veto floor during promotion and M1 agent Hello states.
	vetoedGen   uint64
	agentStates map[string]*agentv1.DatabaseFailoverAgentState
}

func newFailoverRuntime() *failoverRuntime {
	clock, bootID := failoverBootClock()
	return &failoverRuntime{
		startedAt:       clock(),
		clock:           clock,
		bootID:          bootID,
		dbs:             make(map[string]*failoverDBState),
		maintGraceUntil: make(map[string]time.Time),
	}
}

func (f *failoverRuntime) corroborateDur() time.Duration {
	if f != nil && f.corroborateAfter > 0 {
		return f.corroborateAfter
	}
	return failoverCorroborateAfter
}

func (f *failoverRuntime) barrierDur() time.Duration {
	if f != nil && f.barrierDuration > 0 {
		return f.barrierDuration
	}
	return failoverBarrierDuration
}

func (f *failoverRuntime) startupHoldMin() time.Duration {
	if f != nil && f.startupMinHold > 0 {
		return f.startupMinHold
	}
	return failoverStartupMinHold
}

func (f *failoverRuntime) startupHoldRemaining(now time.Time, waitSec uint32) time.Duration {
	if waitSec < minFailoverWaitSeconds {
		waitSec = defaultFailoverWaitSeconds
	}
	return max(0, max(time.Duration(waitSec)*time.Second, f.startupHoldMin())-now.Sub(f.startedAt))
}

func (f *failoverRuntime) maintGraceDur() time.Duration {
	if f != nil && f.postMaintGrace > 0 {
		return f.postMaintGrace
	}
	return failoverPostMaintGrace
}

func (f *failoverRuntime) tickDur() time.Duration {
	if f != nil && f.tickInterval > 0 {
		return f.tickInterval
	}
	return failoverCoordinatorTick
}

func (f *failoverRuntime) failedProbeDur() time.Duration {
	if f != nil && f.failedProbeInterval > 0 {
		return f.failedProbeInterval
	}
	return failoverFailedProbeInterval
}

func (f *failoverRuntime) syncStallDur() time.Duration {
	if f != nil && f.syncStallAfter > 0 {
		return f.syncStallAfter
	}
	return failoverSyncStallAfter
}

func (h *Handler) isFailoverVetoed(ctx context.Context, dbID string, gen uint64) bool {
	if dbID == "" || gen == 0 {
		return false
	}
	if h.failover != nil {
		h.failover.mu.Lock()
		st := h.failover.dbs[dbID]
		vetoed := st != nil && st.vetoedGen >= gen
		h.failover.mu.Unlock()
		if vetoed {
			return true
		}
	}
	// Judgment #2: also check durable generation so a control-plane restart
	// mid-promotion still recognizes a vetoed/committed failover generation.
	if h.db != nil {
		var storedGen uint64
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			if st, err := tx.GetDatabaseFailoverState(ctx, dbID); err == nil {
				storedGen = st.Generation
			}
			return nil
		})
		if storedGen > gen {
			return true
		}
	}
	return false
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
	if h.failover.bootID == "" && h.logger != nil {
		h.logger.Warn("Could not verify the control server's boot clock and time namespace. Automatic database failover may pause after a control server restart.")
	}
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
// Claims are accepted only from servers that host or hosted the database (M5).
func (h *Handler) AdoptAgentHello(ctx context.Context, serverID string, states []*agentv1.DatabaseFailoverAgentState) {
	if h.failover == nil || serverID == "" || len(states) == 0 {
		return
	}
	authorized := make([]*agentv1.DatabaseFailoverAgentState, 0, len(states))
	for _, st := range states {
		dbID := st.GetDatabaseId()
		if dbID == "" {
			continue
		}
		if !h.serverAuthorizedForDatabaseHello(ctx, serverID, dbID) {
			if h.logger != nil {
				h.logger.WarnContext(ctx, "ignoring database failover Hello claim from unrelated server", "server", serverID, "database", dbID)
			}
			continue
		}
		authorized = append(authorized, st)
	}
	if len(authorized) == 0 {
		return
	}

	now := h.now()
	invalidate := make(map[string]bool)
	h.failover.mu.Lock()
	for _, st := range authorized {
		db := h.failover.dbLocked(st.GetDatabaseId())
		firstStandbyHello := db.agentStates[serverID] == nil && db.evidenceKey.Generation == 0 &&
			st.GetRole() == "standby" && st.GetLeaseArmed() && !st.GetLocallyFenced() &&
			st.GetVetoedGeneration() < st.GetHighestGeneration()
		db.agentStates[serverID] = proto.CloneOf(st)
		if st.GetVetoedGeneration() > db.vetoedGen {
			db.vetoedGen = st.GetVetoedGeneration()
		}
		// The standby's initial Hello after a control restart is expected.
		// Other reconnects require fresh synchronous confirmation from P.
		if !firstStandbyHello {
			db.syncConfirmedSince = time.Time{}
			db.lastSyncConfirmedAt = time.Time{}
			db.syncSwitchFlushLSN = ""
			db.recoveredSyncInvalidated = true
			invalidate[st.GetDatabaseId()] = true
		}
	}
	h.failover.mu.Unlock()

	if h.db == nil {
		return
	}
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		for _, st := range authorized {
			dbID := st.GetDatabaseId()
			if invalidate[dbID] {
				if err := clearSavedSyncEvidence(ctx, tx, dbID); err != nil {
					return err
				}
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

func (h *Handler) serverAuthorizedForDatabaseHello(ctx context.Context, serverID, dbID string) bool {
	if h.db == nil {
		return true
	}
	ok := false
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		if deployed, err := tx.HasDeploymentOn(ctx, dbID, serverID); err == nil && deployed {
			ok = true
			return nil
		}
		if st, err := tx.GetDatabaseFailoverState(ctx, dbID); err == nil {
			if st.LastFromServer == serverID || st.LastToServer == serverID {
				ok = true
				return nil
			}
		}
		svcRow, err := tx.GetResourceByID(ctx, dbID)
		if err != nil {
			return err
		}
		repRows, err := tx.ListResources(ctx, svcRow.Scope, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		if len(repRows) == 0 {
			return nil
		}
		specs := make([]store.StoredSpec, 0, len(repRows))
		for _, row := range repRows {
			specs = append(specs, store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec})
		}
		if h.keeper == nil {
			return nil
		}
		decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, specs)
		if err != nil {
			return err
		}
		for i := range repRows {
			if rejected[i] != nil {
				continue
			}
			p, isRep := decoded[i].(*spec.PostgresReplica)
			if isRep && p.GetDatabaseId() == dbID && (p.GetServer() == serverID || p.GetPrimaryServer() == serverID) {
				ok = true
				return nil
			}
		}
		return nil
	})
	return ok
}

// HandleWitnessReport records the standby agent's latest witness observation.
// Reports are accepted only from the committed active standby server (M5).
func (h *Handler) HandleWitnessReport(ctx context.Context, serverID string, report *agentv1.DatabaseWitnessReport) {
	if h.failover == nil || serverID == "" || report.GetDatabaseId() == "" {
		return
	}
	if h.db != nil {
		active, err := h.lookupArmedFailover(ctx, report.GetDatabaseId())
		if err != nil || active == nil || active.GetPromoted() || active.GetServer() != serverID || active.GetFailoverGeneration() != report.GetGeneration() {
			if h.logger != nil {
				h.logger.WarnContext(ctx, "ignoring database failover witness outside the active standby generation", "server", serverID, "database", report.GetDatabaseId())
			}
			return
		}
	}
	now := h.failover.nowMono()
	h.failover.mu.Lock()
	db := h.failover.dbLocked(report.GetDatabaseId())
	if db.lastWitness != nil && db.lastWitness.GetGeneration() != report.GetGeneration() {
		db.hasStreamingSample = false
		db.lastStreamingAt = time.Time{}
		db.lastReceivedLSN = ""
	}
	if report.GetPrimaryStopPending() {
		if db.peerStopPendingAt.IsZero() || db.lastWitness.GetGeneration() != report.GetGeneration() {
			db.peerStopPendingAt = now
		}
	} else {
		db.peerStopPendingAt = time.Time{}
	}
	db.lastWitness = proto.CloneOf(report)
	db.lastWitnessAt = now
	db.lastWitnessServer = serverID
	if report.GetReceivedLsn() != "" {
		db.lastReceivedLSN = report.GetReceivedLsn()
	}
	if report.GetInRecovery() && report.GetReplicationState() == "streaming" {
		statusAt := witnessStatusAt(report, now)
		if report.StatusAgeMs == nil {
			statusAt = now // Older PostgreSQL agents sent no age with a readable status.
		}
		if !statusAt.IsZero() {
			db.lastStreamingAt = statusAt
			db.lastStreamingLagSec = report.GetLagSeconds()
			db.lastStreamingLagBytes = report.GetLagBytes()
			db.hasStreamingSample = true
		}
	}
	if report.GetVetoedGeneration() > db.vetoedGen {
		db.vetoedGen = report.GetVetoedGeneration()
	}
	h.failover.mu.Unlock()
}

// vetoLocalFailoverLease atomically raises the in-memory veto floor to at least
// gen and returns the last lease grant timestamp observed on C under the exact
// same mutex that HandleLeaseRenew holds when checking veto and granting (H6).
func (h *Handler) vetoLocalFailoverLease(dbID string, gen uint64) (time.Time, uint64) {
	if h.failover == nil || dbID == "" || gen == 0 {
		return time.Time{}, 0
	}
	h.failover.mu.Lock()
	defer h.failover.mu.Unlock()
	st := h.failover.dbLocked(dbID)
	if gen > st.vetoedGen {
		st.vetoedGen = gen
	}
	return st.lastGrantAt, st.lastGrantGen
}

// releaseLocalFailoverVeto lowers C's in-memory veto floor from gen back to
// gen - 1 when a pre-promotion check or Start fails before promotion commits (H3).
func (h *Handler) releaseLocalFailoverVeto(dbID string, gen uint64) {
	if h.failover == nil || dbID == "" || gen == 0 {
		return
	}
	h.failover.mu.Lock()
	if st := h.failover.dbs[dbID]; st != nil && st.vetoedGen == gen {
		st.vetoedGen = gen - 1
	}
	h.failover.mu.Unlock()
}

// HandleLeaseRenew processes a primary agent's mTLS lease renewal request.
// Veto checking and grant timestamp recording happen inside one h.failover.mu
// critical section so HandleLeaseRenew can never race with vetoLocalFailoverLease (H6).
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
	if h.db == nil || h.failover == nil {
		return reply
	}

	// Renewals read committed desired state. The evidence writer can be
	// stalled without taking away the control server's grant.
	if h.db.Fenced() != nil {
		return reply
	}
	ctx, cancel := context.WithTimeout(ctx, database.FailoverRenewTimeout)
	defer cancel()
	var active *spec.PostgresReplica
	var policy *spec.DatabaseFailover
	var key failoverEvidenceKey
	var storedState store.DatabaseFailoverState
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		active, storedState, policy, key, err = h.lookupArmedFailoverTx(ctx, tx, dbID)
		return err
	})
	if err != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "Could not check the primary's write lease. The primary can renew through its standby.", "database", dbID, "error", err)
		}
		return reply
	}
	if h.db.Fenced() != nil {
		return reply
	}
	grant, clearCancel := h.acceptLeaseRenewal(serverID, renew, reply, active, storedState, policy, key)
	if grant {
		reply.Granted = true
		reply.DurationMs = failoverLeaseWindow.Milliseconds()
	}
	if clearCancel {
		// This is an outage transition, independent of checkpointing. Do
		// not spend the renewal window waiting for a blocked store writer.
		clearCtx, stop := context.WithTimeout(ctx, 250*time.Millisecond)
		defer stop()
		_ = h.db.Update(clearCtx, func(tx *store.Tx) error {
			current, err := tx.GetDatabaseFailoverState(clearCtx, dbID)
			if err != nil || !current.CancelledOutageAt.Equal(storedState.CancelledOutageAt) {
				return err
			}
			return tx.ClearDatabaseFailoverCancelled(clearCtx, dbID, h.now())
		})
	}
	return reply
}

func (h *Handler) acceptLeaseRenewal(serverID string, renew *agentv1.DatabaseLeaseRenew, reply *agentv1.DatabaseLeaseReply, active *spec.PostgresReplica, storedState store.DatabaseFailoverState, svcFailover *spec.DatabaseFailover, key failoverEvidenceKey) (granted, clearCancel bool) {
	dbID := renew.GetDatabaseId()
	activeGen := active.GetFailoverGeneration()
	f := h.failover
	f.mu.Lock()
	defer f.mu.Unlock()

	var inMemVeto uint64
	var mismatch bool
	if st := f.dbs[dbID]; st != nil {
		inMemVeto = st.vetoedGen
		mismatch = st.agentStates[serverID].GetLocallyFenced()
	}

	highWater := max(storedState.Generation, inMemVeto)
	currentGen := max(highWater, activeGen)
	reply.CurrentGeneration = currentGen

	desiredSync := active != nil &&
		!active.GetPromoted() &&
		active.GetAutomaticFailover() &&
		svcFailover.GetEnabled() &&
		svcFailover.GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC &&
		active.GetSynchronous()
	activeSlot := ""
	if active != nil {
		activeSlot = active.GetSlot()
	}
	// S4: whenever desired state is not synchronous (off, async, disarmed, or
	// restored from before sync was enabled), tell the primary agent to clear a
	// live Dockwell synchronous_standby_names setting.
	if !desiredSync && database.IsDockwellSyncStandby(renew.GetLiveSyncStandbyNames(), activeSlot) {
		reply.ClearSynchronous = true
	}

	// Superseded generation or locally fenced / promoted primary -> explicit revoke.
	if renew.GetGeneration() == 0 ||
		renew.GetGeneration() < currentGen ||
		renew.GetGeneration() <= inMemVeto ||
		mismatch ||
		(active != nil && active.GetPromoted() && active.GetPrimaryServer() == serverID) {
		reply.Revoked = true
		return false, false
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
		return false, false
	}

	st := f.dbLocked(dbID)
	st.evidenceLoaded = true
	previousKey := st.evidenceKey
	if st.recoveredEvidence != nil {
		previousKey = *st.recoveredEvidence
	}
	if previousKey.Generation != 0 && previousKey != key {
		if !key.sameReplicationAs(previousKey) {
			st.engineLag = engineLagTelemetry{}
			st.renewalTiming = failoverRenewalTiming{}
		}
		st.syncConfirmedSince = time.Time{}
		st.lastSyncConfirmedAt = time.Time{}
		st.lastSavedGrant = time.Time{}
	}
	st.evidenceKey = key
	lagSeconds := svcFailover.GetMaxLagSeconds()
	if lagSeconds < minFailoverMaxLagSeconds {
		lagSeconds = defaultFailoverMaxLagSeconds
	}
	st.evidenceLimit = time.Duration(max(lagSeconds, failoverReportingIntervalSec))*time.Second + failoverWALSampleStaleWindow
	st.recoveredEvidence = nil
	st.recoveredSyncFlushLSN = ""
	if f.onRenewAfterVetoCheck != nil {
		f.onRenewAfterVetoCheck()
	}
	now := f.nowMono()
	st.lastGrantAt = now
	st.lastGrantGen = activeGen
	st.lastRenewAt = now
	st.lastRemainingMs = renew.GetLeaseRemainingMs()
	st.lastPeerRecent = renew.GetPeerRenewedRecently()
	if renew.GetPrimaryStopPending() {
		if st.primaryStopPendingAt.IsZero() {
			st.primaryStopPendingAt = now
		}
	} else {
		st.primaryStopPendingAt = time.Time{}
	}
	sentAt, timed := st.renewalTiming.record(now, renew)
	st.engineLag.capture(sentAt, active.GetEngine(), renew, timed)
	// Capture primary-reported flushed WAL and synchronous replication telemetry.
	wasSyncConfirmed := !st.syncConfirmedSince.IsZero()
	if renew.GetPrimaryFlushLsn() != "" && renew.GetWalSampleAgeMs() >= 0 {
		sampleAt := sentAt.Add(-time.Duration(renew.GetWalSampleAgeMs()) * time.Millisecond)
		st.lastPrimaryFlushLSN = renew.GetPrimaryFlushLsn()
		st.lastReplicaFlushLSN = renew.GetReplicaFlushLsn()
		st.lastPrimaryWALAt = sampleAt
		st.lastPrimarySyncState = renew.GetSyncState()
		st.lastPrimaryReplicaState = renew.GetReplicaState()
		st.lastPrimaryLiveSyncNames = renew.GetLiveSyncStandbyNames()
		st.lastPrimarySyncWaiters = renew.GetSyncWaiters()
		st.lastPrimarySyncSampled = renew.GetSyncSampled()

		// S1: confirm synchronous durability only from a fresh primary sample
		// taken after the mode change showing pg_stat_replication.sync_state = 'sync',
		// state = 'streaming', live synchronous_standby_names naming the slot,
		// and replica flush LSN at or past the switch flush LSN.
		if !desiredSync {
			st.syncConfirmedSince = time.Time{}
			st.lastSyncConfirmedAt = time.Time{}
			st.syncSwitchFlushLSN = ""
		} else {
			liveSyncOK := renew.GetSyncState() == "sync" &&
				renew.GetReplicaState() == "streaming" &&
				syncStandbyNamesSlot(renew.GetLiveSyncStandbyNames(), activeSlot)
			if !liveSyncOK {
				st.syncConfirmedSince = time.Time{}
				st.lastSyncConfirmedAt = time.Time{}
				st.syncSwitchFlushLSN = ""
			} else if st.syncEnabledAt.IsZero() || !sampleAt.Before(st.syncEnabledAt) {
				pLSN, pOK := parsePostgresLSN(renew.GetPrimaryFlushLsn())
				rLSN, rOK := parsePostgresLSN(renew.GetReplicaFlushLsn())
				if st.syncConfirmedSince.IsZero() {
					switch {
					case st.syncSwitchFlushLSN != "":
						if swLSN, swOK := parsePostgresLSN(st.syncSwitchFlushLSN); rOK && swOK && rLSN >= swLSN {
							st.syncConfirmedSince = sampleAt
							st.lastSyncConfirmedAt = sampleAt
						}
					case pOK && rOK && rLSN >= pLSN:
						st.syncConfirmedSince = sampleAt
						st.lastSyncConfirmedAt = sampleAt
					case pOK:
						st.syncSwitchFlushLSN = renew.GetPrimaryFlushLsn()
					}
				} else {
					st.lastSyncConfirmedAt = sampleAt
				}
				if !st.syncConfirmedSince.IsZero() {
					st.hasStreamingSample = true
					if sampleAt.After(st.lastStreamingAt) {
						st.lastStreamingAt = sampleAt
					}
				}
			}
		}
	}
	if wasSyncConfirmed && st.syncConfirmedSince.IsZero() {
		st.syncInvalidatedAt = now
		st.evidenceRetryAt = time.Time{}
	}
	st.lastRenewalTimed = timed
	if !st.promoting {
		st.primarySilentSince = time.Time{}
		st.countdownStartedAt = time.Time{}
		st.countdownDeadline = time.Time{}
		st.countdownWallEnd = time.Time{}
		st.cancelledOutage = false
		st.heldBackOutage = false
	}
	return true, !st.promoting && !storedState.CancelledOutageAt.IsZero()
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
		seenDBs := make(map[string]bool)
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
			seenDBs[p.GetDatabaseId()] = true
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
		// M2: keep UDP 51827 open between P and R while a deferred primary disarm
		// is queued for an offline primary so R can keep granting P's lease.
		if jobs, err := tx.PostgresReplicaJobs(ctx); err == nil {
			for _, payload := range jobs {
				var job replicaJob
				if json.Unmarshal(payload, &job) != nil ||
					job.Operation != agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE ||
					job.ThenDisarmServer == "" ||
					job.Replica == nil ||
					seenDBs[job.Replica.GetDatabaseId()] {
					continue
				}
				pIP := meshIPs[job.Server]
				rIP := meshIPs[job.ThenDisarmServer]
				if pIP == "" || rIP == "" {
					continue
				}
				if out == nil {
					out = make(map[string][]*agentv1.DatabaseLeaseDesired)
				}
				seenDBs[job.Replica.GetDatabaseId()] = true
				out[job.Server] = append(out[job.Server], &agentv1.DatabaseLeaseDesired{
					DatabaseId:       job.Replica.GetDatabaseId(),
					Scope:            job.Scope,
					Service:          job.Replica.GetService(),
					Role:             "primary",
					PeerServerId:     job.ThenDisarmServer,
					PeerMeshIp:       rIP,
					ContainerAddress: job.Replica.GetPrimaryAddress(),
					ContainerPort:    job.Replica.GetPort(),
					Generation:       job.Replica.GetFailoverGeneration(),
				})
				out[job.ThenDisarmServer] = append(out[job.ThenDisarmServer], &agentv1.DatabaseLeaseDesired{
					DatabaseId:       job.Replica.GetDatabaseId(),
					Scope:            job.Scope,
					Service:          job.Replica.GetService(),
					Role:             "standby",
					PeerServerId:     job.Server,
					PeerMeshIp:       pIP,
					ContainerAddress: job.Replica.GetReplicaAddress(),
					ContainerPort:    job.Replica.GetPort(),
					Generation:       job.Replica.GetFailoverGeneration(),
				})
			}
		}
		return nil
	})
	return out
}

func (h *Handler) lookupArmedFailover(ctx context.Context, dbID string) (*spec.PostgresReplica, error) {
	var replica *spec.PostgresReplica
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		replica, _, _, _, err = h.lookupArmedFailoverTx(ctx, tx, dbID)
		return err
	})
	return replica, err
}

func (h *Handler) lookupArmedFailoverTx(ctx context.Context, tx *store.Tx, dbID string) (*spec.PostgresReplica, store.DatabaseFailoverState, *spec.DatabaseFailover, failoverEvidenceKey, error) {
	var replica *spec.PostgresReplica
	var storedState store.DatabaseFailoverState
	var svcFailover *spec.DatabaseFailover
	var key failoverEvidenceKey
	st, err := tx.GetDatabaseFailoverState(ctx, dbID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, storedState, nil, key, err
	}
	storedState = st

	svcRow, err := tx.GetResourceByID(ctx, dbID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, storedState, nil, key, nil
	}
	if err != nil || svcRow.Kind != "service" {
		return nil, storedState, nil, key, err
	}
	if len(svcRow.Spec) > 0 && h.keeper != nil {
		vals, rej, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(svcRow.ID, svcRow.Kind, svcRow.Revision), Spec: svcRow.Spec}})
		if err == nil && rej[0] == nil {
			if svc, ok := vals[0].(*spec.Service); ok {
				svcFailover = svc.GetDatabaseFailover()
			}
		}
	}

	// L1: read only replicas inside this database's environment instead of
	// decoding every replica across the entire fleet on every renewal.
	rows, err := tx.ListResources(ctx, svcRow.Scope, string(pgreplica.Kind))
	if err != nil || len(rows) == 0 || h.keeper == nil {
		return nil, storedState, nil, key, err
	}
	specs := make([]store.StoredSpec, 0, len(rows))
	for _, row := range rows {
		specs = append(specs, store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec})
	}
	decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, specs)
	if err != nil {
		return nil, storedState, nil, key, err
	}
	for i := range rows {
		if rejected[i] != nil {
			continue
		}
		p, ok := decoded[i].(*spec.PostgresReplica)
		if !ok || p.GetDatabaseId() != dbID {
			continue
		}
		if !p.GetPromoted() {
			replica = p
			key = primaryEvidenceKey(p, svcFailover, svcRow, rows[i])
			break
		}
		if replica == nil {
			replica = p
		}
	}
	return replica, storedState, svcFailover, key, nil
}

func failoverAgentOutdated(serverID, name string) *connect.Error {
	name = cmp.Or(name, serverID)
	err := authapi.ReasonError(connect.CodeFailedPrecondition,
		fmt.Errorf("%s's agent needs an update before automatic database failover can be armed", name), "failover_agent_outdated")
	err.Meta().Set("Dockwell-Server-Id", serverID)
	err.Meta().Set("Dockwell-Server-Name", name)
	return err
}

func failoverSyncAgentOutdated(serverID, name string) *connect.Error {
	name = cmp.Or(name, serverID)
	err := authapi.ReasonError(connect.CodeFailedPrecondition,
		fmt.Errorf("%s's agent needs an update before synchronous failover can be turned on", name), "failover_agent_outdated")
	err.Meta().Set("Dockwell-Server-Id", serverID)
	err.Meta().Set("Dockwell-Server-Name", name)
	return err
}

func syncStandbyNamesSlot(live, slot string) bool {
	trimmed := strings.Trim(strings.TrimSpace(live), `'"`)
	return trimmed != "" && slot != "" && trimmed == slot
}

func failoverSyncCommitOverrideNote(ref resource.Ref, overrides []string) *revision.Note {
	if len(overrides) == 0 {
		return nil
	}
	formatted := make([]string, len(overrides))
	for i, ov := range overrides {
		formatted[i] = database.FormatSyncCommitOverride(ov)
	}
	return &revision.Note{
		Reason: "database_failover_sync_commit_override",
		Ref:    ref,
		Names:  slices.Clone(overrides),
		Message: fmt.Sprintf("PostgreSQL overrides synchronous_commit for %s, so those writes can be lost on failover.",
			strings.Join(formatted, ", ")),
	}
}

// PlanRemainingFailoverSteps proposes a new change for the work left after promotion.
func (h *Handler) PlanRemainingFailoverSteps(ctx context.Context, req *connect.Request[v1.PlanRemainingFailoverStepsRequest]) (*connect.Response[v1.PlanRemainingFailoverStepsResponse], error) {
	m := req.Msg
	db, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	planner, ok := h.changes.(replicaPlanner)
	if !ok || h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control server cannot plan failover changes. Check its fleet mesh")
	}
	if m.GetChangeId() == "" {
		return nil, replicaProblem("failover_change_missing", "The failed change is missing. Open the database to review the current failover")
	}
	summary := changesummary.New(changesummary.FinishDatabaseFailover, map[string]string{"database": db.ref.Name})
	change, err := planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.PlanPromotionRecovery(ctx, db.db.GetId(), m.GetChangeId(), revision.Proposal{
			Summary: changesummary.English(summary), SummaryMessage: summary, Actor: by.Actor, Via: by.Via,
		})
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.PlanRemainingFailoverStepsResponse{Change: change}), nil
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
		var hasLeftoverSync bool
		for _, r := range activeStandbys {
			if h.primaryReportsLeftoverLiveSync(p.db.GetId(), r.spec.GetPrimaryServer(), r.spec.GetSlot()) {
				hasLeftoverSync = true
				break
			}
		}
		if !currentPolicy.GetEnabled() && !hasLeftoverSync {
			return nil, replicaProblem("failover_already_off", "Automatic failover is already turned off for "+p.ref.Name)
		}
		if !currentPolicy.GetEnabled() && hasLeftoverSync && h.replicaOnline(p.servers[0].ID) && !h.primaryHasSyncCapability(p.servers[0].ID) {
			return nil, failoverSyncAgentOutdated(p.servers[0].ID, p.servers[0].Name)
		}
		nextSvc := proto.CloneOf(p.spec)
		nextSvc.Revisions = nil
		nextPolicy := proto.CloneOf(currentPolicy)
		if nextPolicy == nil {
			nextPolicy = &spec.DatabaseFailover{}
		}
		nextPolicy.Enabled = false
		if !currentPolicy.GetEnabled() && hasLeftoverSync && nextPolicy.GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC {
			nextPolicy.Mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
		}
		nextSvc.DatabaseFailover = nextPolicy

		edits := []revision.Edit{{
			Ref:                  p.ref,
			Spec:                 nextSvc,
			Base:                 p.revision,
			Servers:              []string{p.servers[0].ID},
			SetsDatabaseFailover: true,
		}}
		wasSync := currentPolicy.GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC || hasLeftoverSync
		for _, r := range activeStandbys {
			if !r.spec.GetAutomaticFailover() && !r.spec.GetSynchronous() && !hasLeftoverSync {
				continue
			}
			if r.spec.GetSynchronous() {
				wasSync = true
			}
			nextRep := proto.CloneOf(r.spec)
			nextRep.AutomaticFailover = false
			nextRep.Synchronous = false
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
		disableMsg := fmt.Sprintf("Remove write leases from %s and its standby and restore the primary's Docker restart policy without restarting %s.", p.servers[0].Name, p.ref.Name)
		if wasSync {
			disableMsg = fmt.Sprintf("Clear synchronous replication on %s so writes resume without waiting on the standby, remove write leases, and restore the primary's Docker restart policy without restarting %s.", p.servers[0].Name, p.ref.Name)
		}
		if !h.replicaOnline(p.servers[0].ID) {
			disableMsg = fmt.Sprintf("%s is currently offline to the control server. The standby will keep renewing %s's write lease until %s reconnects and removes its lease without restarting %s.", p.servers[0].Name, p.ref.Name, p.servers[0].Name, p.ref.Name)
		}
		notes := []revision.Note{{
			Reason:  "database_failover_disable",
			Ref:     p.ref,
			Message: disableMsg,
		}}
		if wasSync && h.replicaOnline(p.servers[0].ID) && !h.primaryHasSyncCapability(p.servers[0].ID) {
			notes = append(notes, revision.Note{
				Reason: "database_failover_sync_needs_upgrade",
				Ref:    p.ref,
				Names:  []string{p.servers[0].Name, p.ref.Name},
				Message: fmt.Sprintf("%s's agent cannot clear PostgreSQL's synchronous setting. Upgrade the agent on %s so Dockwell clears synchronous_standby_names automatically.",
					p.servers[0].Name, p.servers[0].Name),
			})
		}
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
	if mode != spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC && mode != spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC {
		return nil, replicaProblem("failover_mode_unsupported", "Choose asynchronous or synchronous failover")
	}
	wantSync := mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC
	if wantSync && engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return nil, replicaProblem("failover_mode_unsupported", "Synchronous failover is available for PostgreSQL. Choose asynchronous failover")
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
	if err := h.checkFailoverAgent(primaryID, primaryName, engine); err != nil {
		return nil, err
	}
	if err := h.checkFailoverAgent(standbyID, standbyName, engine); err != nil {
		return nil, err
	}
	if wantSync {
		if err := h.checkFailoverSyncAgent(primaryID, primaryName); err != nil {
			return nil, err
		}
		if err := h.checkFailoverSyncAgent(standbyID, standbyName); err != nil {
			return nil, err
		}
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
	probe.Synchronous = wantSync
	primaryState, err := h.replicaCall(ctx, primaryID, p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, probe, "")
	if err == nil && primaryReportedFenced(primaryState) {
		return nil, replicaProblem("failover_primary_locally_fenced", fmt.Sprintf("%s is stopped and fenced. Promote %s to restore the database before turning on automatic failover", primaryName, standbyName))
	}
	if err == nil && cacheReplicaEngine(engine) {
		if err := cacheFailoverPrerequisites(p, probe, primaryState); err != nil {
			return nil, err
		}
	}
	if err != nil {
		return nil, replicaProblem("replica_primary_unready", err.Error())
	}
	if !replicaIsStreaming(probe, standbyState, primaryState) {
		return nil, replicaProblem("failover_not_streaming", "The standby is not streaming from the primary. Restore replication on the private network before turning on automatic failover")
	}

	var maxLagBytes int64
	if cacheReplicaEngine(engine) {
		maxLagBytes, err = cacheFailoverBounds(m.GetMaxLagBytes(), min(probe.GetRetention(), primaryState.GetCurrentRetention()))
		if err != nil {
			return nil, err
		}
		maxLagSec = 0
	}

	// M1: verify control plane and agents agree on generation and primary is not locally fenced.
	storedState, recentOutage, autoReboot, err := h.failoverPreflightDB(ctx, p.db.GetId(), primaryID, standbyID)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	maxAgentGen, mismatch, _ := h.checkFailoverGenerationAgreement(p.db.GetId(), primaryID, standbyID, standbyRow.spec, storedState)
	if mismatch {
		return nil, replicaProblem("failover_restore_mismatch", "A database server already moved ahead of this restored backup. Reconcile the surviving primary before turning on automatic failover")
	}

	// M11 / ADR section 4: dry-run promotion link cutover against R so any
	// un-repointable link fails at arming time instead of after a failover veto,
	// upgrade legacy non-private-name links to Link.private_name while healthy,
	// and surface reach/placement warnings in the arming plan.
	var linkUpgradeEdits []revision.Edit
	var linkArmNotes []revision.Note
	if h.db != nil && h.keeper != nil {
		decode := func(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) (proto.Message, error) {
			values, rejected, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: at, Spec: stored}})
			if err != nil {
				return nil, err
			}
			return values[0], rejected[0]
		}
		var appsOnlyOnPrimary []string
		err = h.db.View(ctx, func(tx *store.Tx) error {
			_, dryNotes, derr := h.repointReplicaLinks(ctx, tx, p, probe, standbyState.GetAddress())
			if derr != nil {
				return derr
			}
			for i := range dryNotes {
				if dryNotes[i].Reason != "postgres_replica_apps" {
					linkArmNotes = append(linkArmNotes, dryNotes[i])
				}
			}
			upEdits, upNotes, primaryOnly, uerr := revision.UpgradeServiceLinksToPrivateName(
				ctx, tx, p.ref, p.spec.GetApp().GetPostgresPrimaryAddress(), primaryID, decode,
			)
			if errors.Is(uerr, revision.ErrInvalid) {
				return replicaProblem("replica_link_cutover", uerr.Error())
			}
			if uerr != nil {
				return uerr
			}
			linkUpgradeEdits = upEdits
			linkArmNotes = append(linkArmNotes, upNotes...)
			appsOnlyOnPrimary = primaryOnly
			return nil
		})
		if err != nil {
			var cerr *connect.Error
			if errors.As(err, &cerr) {
				return nil, err
			}
			return nil, h.fail(ctx, err)
		}
		if len(appsOnlyOnPrimary) > 0 {
			linkArmNotes = append(linkArmNotes, revision.Note{
				Reason: "database_failover_app_on_primary",
				Ref:    p.ref,
				Names:  appsOnlyOnPrimary,
				Message: fmt.Sprintf("Linked app(s) %s run only on %s and stay unavailable during failover until %s returns unless also placed on another server.",
					strings.Join(appsOnlyOnPrimary, ", "), primaryName, primaryName),
			})
		}
	}

	nextPolicy := &spec.DatabaseFailover{
		Enabled:       true,
		Mode:          mode,
		WaitSeconds:   waitSec,
		MaxLagSeconds: maxLagSec,
		MaxLagBytes:   maxLagBytes,
	}
	nextSvc := proto.CloneOf(p.spec)
	nextSvc.Revisions = nil
	nextSvc.DatabaseFailover = nextPolicy

	alreadyArmed := currentPolicy.GetEnabled() && standbyRow.spec.GetAutomaticFailover()
	if alreadyArmed && proto.Equal(currentPolicy, nextPolicy) && standbyRow.spec.GetSynchronous() == wantSync && len(linkUpgradeEdits) == 0 {
		return nil, replicaProblem("failover_unchanged", "Automatic failover already uses those settings")
	}

	edits := []revision.Edit{{
		Ref:                  p.ref,
		Spec:                 nextSvc,
		Base:                 p.revision,
		Servers:              []string{primaryID},
		SetsDatabaseFailover: true,
	}}
	edits = append(edits, linkUpgradeEdits...)
	var notes []revision.Note
	if wantSync {
		notes = append(notes, revision.Note{
			Reason:  "database_failover_sync",
			Ref:     p.ref,
			Message: fmt.Sprintf("No committed writes are lost once %s confirms synchronous replication, but every write waits on it and stalls if it disconnects.", standbyName),
		})
		if rttNote := h.failoverSyncRTTNote(p.ref, primaryID, primaryName, standbyID, standbyName); rttNote != nil {
			notes = append(notes, *rttNote)
		}
		if ovNote := failoverSyncCommitOverrideNote(p.ref, primaryState.GetSyncCommitOverrides()); ovNote != nil {
			notes = append(notes, *ovNote)
		}
	} else {
		notes = append(notes, asyncFailoverNote(p.ref, engine, maxLagSec))
	}
	notes = append(notes, linkArmNotes...)

	action := "update"
	if !alreadyArmed {
		action = "enable"
		nextGen := max(storedState.Generation, standbyRow.spec.GetFailoverGeneration(), maxAgentGen) + 1
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, h.fail(ctx, err)
		}
		nextRep := proto.CloneOf(standbyRow.spec)
		nextRep.ReplicaAddress = probe.GetReplicaAddress()
		nextRep.AutomaticFailover = true
		nextRep.Synchronous = wantSync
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
	} else if standbyRow.spec.GetSynchronous() != wantSync {
		nextRep := proto.CloneOf(standbyRow.spec)
		nextRep.Synchronous = wantSync
		edits = append(edits, revision.Edit{
			Ref:     resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: standbyRow.row.Name},
			Spec:    nextRep,
			Base:    standbyRow.row.Revision,
			Servers: []string{standbyID},
		})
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

func (h *Handler) checkFailoverAgent(serverID, serverName string, engine spec.ReplicaEngine) error {
	var lease, engines, connected bool
	var problem string
	switch {
	case h.failoverAgentCaps != nil:
		lease, _, engines, connected = h.failoverAgentCaps(serverID)
	case h.replicaConnected != nil:
		lease, engines, connected = true, true, h.replicaConnected(serverID)
	default:
		if s, ok := h.agents.Session(serverID); ok {
			connected, lease, engines, problem = true, s.DatabaseFailoverLease(), s.DatabaseFailoverEngines(), s.DatabaseFailoverLeaseProblem()
		}
	}
	if !connected {
		return replicaProblem("failover_agent_offline", cmp.Or(serverName, serverID)+" is offline. Reconnect its agent before changing automatic failover")
	}
	if !lease && problem != "" {
		return replicaProblem("failover_kernel_unsupported", fmt.Sprintf("%s cannot enforce failover write leases: %s", cmp.Or(serverName, serverID), problem))
	}
	if !lease || engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !engines {
		return failoverAgentOutdated(serverID, serverName)
	}
	return nil
}

func (h *Handler) checkFailoverSyncAgent(serverID, serverName string) error {
	if h.failoverAgentCaps != nil {
		_, syncCap, _, connected := h.failoverAgentCaps(serverID)
		if !connected {
			return replicaProblem("failover_agent_offline", cmp.Or(serverName, serverID)+" is offline. Reconnect its agent before changing automatic failover")
		}
		if !syncCap {
			return failoverSyncAgentOutdated(serverID, serverName)
		}
		return nil
	}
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
	if !s.DatabaseFailoverSync() {
		return failoverSyncAgentOutdated(serverID, serverName)
	}
	return nil
}

func (h *Handler) primaryHasSyncCapability(serverID string) bool {
	if h.failoverAgentCaps != nil {
		_, syncCap, _, connected := h.failoverAgentCaps(serverID)
		return connected && syncCap
	}
	if h.replicaConnected != nil {
		return h.replicaConnected(serverID)
	}
	if h.agents == nil {
		return true
	}
	s, ok := h.agents.Session(serverID)
	return ok && s.DatabaseFailoverSync()
}

func (h *Handler) failoverPairRTT(primaryID, standbyID string) (uint32, bool) {
	if h.portMesh == nil || h.portMesh.RTT == nil || primaryID == "" || standbyID == "" {
		return 0, false
	}
	if rtt, ok := h.portMesh.RTT(primaryID, standbyID); ok && rtt > 0 {
		return rtt, true
	}
	if rtt, ok := h.portMesh.RTT(standbyID, primaryID); ok && rtt > 0 {
		return rtt, true
	}
	return 0, false
}

func (h *Handler) failoverSyncRTTNote(ref resource.Ref, primaryID, primaryName, standbyID, standbyName string) *revision.Note {
	rtt, ok := h.failoverPairRTT(primaryID, standbyID)
	if !ok || rtt < FarMicros {
		return nil
	}
	ms := strconv.Itoa(int((rtt + 500) / 1000))
	return &revision.Note{
		Reason: "database_failover_sync_rtt",
		Ref:    ref,
		Names:  []string{primaryName, standbyName, ms},
		Message: fmt.Sprintf("%s and %s are %s ms apart, so every commit waits one round trip (%s ms) in synchronous mode.",
			primaryName, standbyName, ms, ms),
	}
}

func (h *Handler) failoverSetSyncCall(ctx context.Context, server, scope string, p *spec.PostgresReplica, synchronous bool) (*agentv1.PostgresReplicaResult, error) {
	ask := proto.CloneOf(p)
	ask.Accounts = nil
	ask.Password = ""
	ask.SourcePassword = ""
	ask.FailoverLeaseKey = nil
	ask.PrimaryContainer = ""
	call := &agentv1.PostgresReplicaCall{
		Scope:       scope,
		Operation:   agentv1.PostgresReplicaCall_OPERATION_SET_SYNC,
		Replica:     ask,
		Synchronous: synchronous,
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

func (h *Handler) clearFailoverSyncStallState(ctx context.Context, dbID string) {
	if h.failover != nil && dbID != "" {
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			st.syncStandbyDisconnectedSince = time.Time{}
			st.syncStalled = false
			if st.pauseReasonCode == "failover_sync_stalled" {
				st.pauseReasonCode = ""
				st.pauseReason = ""
				st.blockingServerID = ""
				st.blockingServerName = ""
			}
		}
		h.failover.mu.Unlock()
	}
	if dbID != "" {
		h.resolveFailoverAlert(ctx, nil, "failover-sync-stalled:"+dbID)
	}
}

// failoverSyncStallStandby reports whether PostgreSQL writes on dbID are
// stalled waiting on a synchronous standby (either via an open stall state or
// alert, or via fresh primary WAL telemetry showing SyncRep waiters with the
// standby missing/not streaming as sync) and returns the standby name if known.
func (h *Handler) failoverSyncStallStandby(ctx context.Context, dbID string) (bool, string) {
	if dbID == "" {
		return false, ""
	}
	var stalled bool
	var standbyName string
	if h.failover != nil {
		monoNow := h.failover.nowMono()
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			if st.syncStalled || st.pauseReasonCode == "failover_sync_stalled" {
				stalled = true
				standbyName = st.blockingServerName
			} else if !st.lastPrimaryWALAt.IsZero() &&
				monoNow.Sub(st.lastPrimaryWALAt) <= failoverWALSampleStaleWindow &&
				database.IsDockwellSyncStandby(st.lastPrimaryLiveSyncNames, "") &&
				st.lastPrimarySyncWaiters > 0 &&
				(st.lastReplicaFlushLSN == "" || (st.lastPrimarySyncSampled && (st.lastPrimarySyncState != "sync" || st.lastPrimaryReplicaState != "streaming"))) {
				stalled = true
				standbyName = st.blockingServerName
			}
		}
		h.failover.mu.Unlock()
	}
	if !stalled && h.db != nil {
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			a, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, "failover-sync-stalled:"+dbID)
			if err == nil {
				stalled = true
				var facts struct {
					Server string `json:"server"`
				}
				if json.Unmarshal([]byte(a.Facts), &facts) == nil && facts.Server != "" {
					standbyName = facts.Server
				} else if a.ServerID != "" {
					standbyName = a.ServerID
				}
			}
			return nil
		})
	}
	return stalled, standbyName
}

func formatSyncStallWriteRefusal(dbName, standbyName, verb string) error {
	target := standbyName
	if target == "" {
		target = "the standby"
	}
	return replicaProblem("failover_sync_stalled",
		fmt.Sprintf("Writes on %s are waiting on %s, so this change can't be %s. Resume writes without standby, or bring %s back.", dbName, target, verb, target))
}

// refuseIfFailoverSyncStalled refuses Dockwell-managed PostgreSQL user,
// logical database, and password proposals while a synchronous write stall is
// open so a cancelled psql wait never commits locally on the primary alone
// (ADR 0137 Slice 2, S5, T4).
func (h *Handler) refuseIfFailoverSyncStalled(ctx context.Context, dbID, dbName string) error {
	stalled, standbyName := h.failoverSyncStallStandby(ctx, dbID)
	if !stalled {
		return nil
	}
	return formatSyncStallWriteRefusal(dbName, standbyName, "planned")
}

// checkPostgresSyncStall refuses applying any revision step that writes
// PostgreSQL users, logical databases, or passwords on a primary whose writes
// are waiting on an absent synchronous standby (ADR 0137 Slice 2, T4).
func (h *Handler) checkPostgresSyncStall(ctx context.Context, dbID, dbName string) error {
	stalled, standbyName := h.failoverSyncStallStandby(ctx, dbID)
	if !stalled {
		return nil
	}
	return formatSyncStallWriteRefusal(dbName, standbyName, "applied")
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

func (h *Handler) checkFailoverGenerationAgreement(dbID, primaryID, standbyID string, replica *spec.PostgresReplica, stored store.DatabaseFailoverState) (uint64, bool, string) {
	var maxGen uint64
	mismatch := false
	blockingServerID := ""
	repGen := replica.GetFailoverGeneration()
	noteServer := func(srvID string, gen uint64, fenced bool) {
		if gen > maxGen {
			maxGen = gen
			if replica == nil || gen > repGen {
				blockingServerID = srvID
			}
		}
		if srvID == primaryID && fenced {
			// A locally-fenced primary blocks only when the fence is from a
			// newer generation than desired state (M1 restore mismatch) or
			// when automatic failover is currently armed at or below that
			// generation (D2 local disarm). A stale LocallyFenced flag from
			// an older generation after disarm/rebuild/failback is ignored
			// (ADR 0137 E3, P1).
			if gen > repGen || (replica != nil && replica.GetAutomaticFailover() && gen >= repGen) {
				mismatch = true
				if blockingServerID == "" {
					blockingServerID = srvID
				}
			}
		}
	}
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			maxGen = max(maxGen, st.vetoedGen)
			for srvID, ag := range st.agentStates {
				noteServer(srvID, max(ag.GetHighestGeneration(), ag.GetVetoedGeneration()), ag.GetLocallyFenced())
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
					noteServer(srvID, max(ag.GetHighestGeneration(), ag.GetVetoedGeneration()), ag.GetLocallyFenced())
				}
			}
		}
	}
	if replica != nil && replica.GetAutomaticFailover() && (stored.Generation > replica.GetFailoverGeneration() || maxGen > replica.GetFailoverGeneration()) {
		mismatch = true
	}
	return maxGen, mismatch, blockingServerID
}

// applyFailoverLease arms, updates synchronous replication on, or disarms write
// leases on standby and primary without restarting the database container (ADR 0137).
func (h *Handler) applyFailoverLease(ctx context.Context, scope string, was, next *spec.PostgresReplica) (string, error) {
	if next.GetAutomaticFailover() {
		// Mode toggle on an already-armed replica at the same generation: update
		// PostgreSQL synchronous replication live without touching leases.
		if was != nil && was.GetAutomaticFailover() && was.GetFailoverGeneration() == next.GetFailoverGeneration() && was.GetSynchronous() != next.GetSynchronous() {
			syncRes, err := h.failoverSetSyncCall(ctx, next.GetPrimaryServer(), scope, next, next.GetSynchronous())
			if err != nil {
				return "", fmt.Errorf("update primary synchronous replication: %w", err)
			}
			if h.failover != nil {
				monoNow := h.failover.nowMono()
				h.failover.mu.Lock()
				st := h.failover.dbLocked(next.GetDatabaseId())
				st.syncConfirmedSince = time.Time{}
				st.lastSyncConfirmedAt = time.Time{}
				if next.GetSynchronous() {
					st.syncEnabledAt = monoNow
					st.syncSwitchFlushLSN = syncRes.GetPrimaryFlushLsn()
				} else {
					st.syncEnabledAt = time.Time{}
					st.syncSwitchFlushLSN = ""
				}
				h.failover.mu.Unlock()
			}
			if !next.GetSynchronous() {
				h.clearFailoverSyncStallState(ctx, next.GetDatabaseId())
				return "Switched automatic failover to asynchronous replication on primary", nil
			}
			return "Enabled synchronous replication on primary", nil
		}
		now := h.now()
		if h.failover != nil {
			h.failover.mu.Lock()
			if st := h.failover.dbs[next.GetDatabaseId()]; st != nil {
				st.promoting = false
				st.promotingGen = 0
				st.promotingSvcName = ""
				st.promotingPrimaryID = ""
				st.promotingPrimary = ""
				st.promotingStandbyID = ""
				st.promotingStandby = ""
				st.activeChangeID = ""
				st.activeLagSec = 0
				st.activeLagBytes = 0
				st.activeLossBoundSeconds = nil
				st.activeSyncMode = false
				st.syncStandbyDisconnectedSince = time.Time{}
				st.syncStalled = false
				st.vetoedForPromotion = false
				st.cancelledOutage = false
				st.heldBackOutage = false
				st.pauseReasonCode = ""
				st.pauseReason = ""
				st.blockingChangeID = ""
				st.blockingServerID = ""
				st.blockingServerName = ""
			}
			h.failover.mu.Unlock()
		}
		if h.db != nil {
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.AdoptDatabaseFailoverGeneration(ctx, next.GetDatabaseId(), next.GetFailoverGeneration(), now)
				return err
			})
		}
		primaryIP, standbyIP := h.meshServerIPs(ctx, next.GetPrimaryServer(), next.GetServer())
		// Wake mesh first so UDP 51827 firewall rules begin rolling out immediately.
		h.wakeFailoverMesh()

		for _, server := range []string{next.GetServer(), next.GetPrimaryServer()} {
			if err := h.checkFailoverAgent(server, h.replicaServerName(ctx, server), next.GetEngine()); err != nil {
				return "", err
			}
		}
		if cacheReplicaEngine(next.GetEngine()) {
			unlock := h.lockCacheReplicaACL(next.GetSlot())
			err := h.syncCacheReplicaACL(ctx, scope, next)
			unlock()
			if err != nil {
				return "", fmt.Errorf("reconcile standby user access before arming: %w", err)
			}
		}

		// Arm standby first, then primary.
		if err := h.failoverLeaseCall(ctx, next.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE, next, "standby", next.GetFailoverGeneration(), next.GetFailoverLeaseKey(), primaryIP); err != nil {
			return "", fmt.Errorf("arm standby failover lease: %w", err)
		}
		if err := h.failoverLeaseCall(ctx, next.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE, next, "primary", next.GetFailoverGeneration(), next.GetFailoverLeaseKey(), standbyIP); err != nil {
			_ = h.failoverLeaseCall(context.WithoutCancel(ctx), next.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, next, "", next.GetFailoverGeneration(), nil, "")
			return "", fmt.Errorf("arm primary failover lease: %w", err)
		}
		var syncRes *agentv1.PostgresReplicaResult
		if next.GetSynchronous() {
			var err error
			syncRes, err = h.failoverSetSyncCall(ctx, next.GetPrimaryServer(), scope, next, true)
			if err != nil {
				bg := context.WithoutCancel(ctx)
				_ = h.failoverLeaseCall(bg, next.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, next, "", next.GetFailoverGeneration(), nil, "")
				_ = h.failoverLeaseCall(bg, next.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, next, "", next.GetFailoverGeneration(), nil, "")
				return "", fmt.Errorf("enable primary synchronous replication: %w", err)
			}
		}
		h.clearCachedAgentLocallyFenced(next.GetDatabaseId(), next.GetPrimaryServer())
		if h.failover != nil {
			monoNow := h.failover.nowMono()
			h.failover.mu.Lock()
			st := h.failover.dbLocked(next.GetDatabaseId())
			st.hasStreamingSample = true
			st.lastStreamingAt = monoNow
			st.lastStreamingLagSec = 0
			st.lastStreamingLagBytes = 0
			st.lastGrantAt = monoNow
			st.lastGrantGen = next.GetFailoverGeneration()
			st.syncConfirmedSince = time.Time{}
			st.lastSyncConfirmedAt = time.Time{}
			if next.GetSynchronous() {
				st.syncEnabledAt = monoNow
				st.syncSwitchFlushLSN = syncRes.GetPrimaryFlushLsn()
			} else {
				st.syncEnabledAt = time.Time{}
				st.syncSwitchFlushLSN = ""
			}
			st.syncStandbyDisconnectedSince = time.Time{}
			st.syncStalled = false
			st.cancelledOutage = false
			st.heldBackOutage = false
			st.pauseReasonCode = ""
			st.pauseReason = ""
			st.blockingChangeID = ""
			st.blockingServerID = ""
			st.blockingServerName = ""
			h.failover.mu.Unlock()
		}
		h.wakeFailoverMesh()
		if next.GetSynchronous() {
			return "Armed synchronous automatic failover write lease on standby and primary", nil
		}
		return "Armed automatic failover write lease on standby and primary", nil
	}

	// Disarm primary first (if online and not revoked/compromised), then standby.
	// When synchronous replication was active, clear synchronous_standby_names
	// on the primary first so stalled writes resume immediately (ADR 0137 Slice 2).
	gen := max(was.GetFailoverGeneration(), next.GetFailoverGeneration())
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[was.GetDatabaseId()]; st != nil {
			st.evidenceKey = failoverEvidenceKey{}
		}
		h.failover.mu.Unlock()
	}
	if h.db != nil {
		if err := h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.DeleteDatabaseFailoverEvidence(ctx, was.GetDatabaseId())
		}); err != nil {
			return "", fmt.Errorf("remove obsolete database failover evidence: %w", err)
		}
	}
	disarmSpec := proto.CloneOf(was)
	disarmSpec.FailoverGeneration = gen
	if h.primaryServerRevoked(ctx, was.GetPrimaryServer()) {
		h.clearFailoverSyncStallState(ctx, was.GetDatabaseId())
		if h.replicaOnline(was.GetServer()) {
			if err := h.failoverLeaseCall(ctx, was.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, disarmSpec, "", gen, nil, ""); err != nil {
				return "", fmt.Errorf("disarm standby failover lease: %w", err)
			}
		} else {
			if err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was.GetServer(), scope, disarmSpec); err != nil {
				return "", err
			}
			h.wakeReplicaJobs()
		}
		h.wakeFailoverMesh()
		return "Turned off automatic failover and removed standby write leases", nil
	}
	if h.replicaOnline(was.GetPrimaryServer()) {
		// S4 & S7: clear live PostgreSQL synchronous_standby_names via SET_SYNC
		// when desired state or live telemetry reports sync (and DisarmLease on
		// the agent also always clears any live Dockwell dw_rep_* setting). If
		// the primary agent lacks database_failover_sync, fall back cleanly to
		// DISARM_LEASE instead of failing and rolling back.
		clearedSync := false
		needSetSync := was.GetSynchronous() || h.primaryHasLeftoverLiveSync(was.GetDatabaseId(), was.GetPrimaryServer(), was.GetSlot())
		if needSetSync && was.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && h.primaryHasSyncCapability(was.GetPrimaryServer()) {
			if _, err := h.failoverSetSyncCall(ctx, was.GetPrimaryServer(), scope, was, false); err != nil {
				if !errors.Is(err, agentapi.ErrOlderAgent) {
					return "", fmt.Errorf("clear primary synchronous replication: %w", err)
				}
			} else {
				clearedSync = true
			}
		}
		if err := h.failoverLeaseCall(ctx, was.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, disarmSpec, "", gen, nil, ""); err != nil {
			return "", fmt.Errorf("disarm primary failover lease: %w", err)
		}
		h.clearCachedAgentLocallyFenced(was.GetDatabaseId(), was.GetPrimaryServer())
		if h.failover != nil {
			h.failover.mu.Lock()
			if st := h.failover.dbs[was.GetDatabaseId()]; st != nil {
				st.syncConfirmedSince = time.Time{}
				st.lastSyncConfirmedAt = time.Time{}
				st.syncEnabledAt = time.Time{}
				st.syncSwitchFlushLSN = ""
			}
			h.failover.mu.Unlock()
		}
		h.clearFailoverSyncStallState(ctx, was.GetDatabaseId())
		if h.replicaOnline(was.GetServer()) {
			if err := h.failoverLeaseCall(ctx, was.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, disarmSpec, "", gen, nil, ""); err != nil {
				return "", fmt.Errorf("disarm standby failover lease: %w", err)
			}
		} else {
			if err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was.GetServer(), scope, disarmSpec); err != nil {
				return "", err
			}
			h.wakeReplicaJobs()
		}
		h.wakeFailoverMesh()
		if was.GetSynchronous() && clearedSync {
			return "Cleared synchronous replication, turned off automatic failover and removed write leases", nil
		}
		if was.GetSynchronous() && !clearedSync {
			return "Turned off automatic failover and removed write leases; upgrade the primary agent to clear PostgreSQL synchronous_standby_names", nil
		}
		return "Turned off automatic failover and removed write leases", nil
	}

	// M2: primary is offline to C (may still be live and renewing via R). Queue
	// P's disarm (carrying Synchronous so DisarmLease resets sync on reconnect)
	// and keep R armed granting P's lease until P reconnects and disarms!
	h.clearFailoverSyncStallState(ctx, was.GetDatabaseId())
	if err := h.queueReplicaJobWithFollowup(ctx, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, was.GetPrimaryServer(), scope, disarmSpec, was.GetServer()); err != nil {
		return "", err
	}
	h.wakeReplicaJobs()
	h.wakeFailoverMesh()
	return "Queued primary lease removal for when the primary reconnects; standby keeps renewing the primary's write lease until then", nil
}

func (h *Handler) primaryServerRevoked(ctx context.Context, serverID string) bool {
	if h.db == nil || serverID == "" {
		return false
	}
	var revoked bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		srv, err := tx.GetServer(ctx, serverID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && srv.RevokedAt != nil) {
			revoked = true
			return nil
		}
		if _, err := tx.GetSetting(ctx, store.SettingCompromised(serverID)); err == nil {
			revoked = true
		}
		return nil
	})
	return revoked
}

func primaryReportedFenced(res *agentv1.PostgresReplicaResult) bool {
	return res != nil && res.GetState() == database.PrimaryFencedState
}

func (h *Handler) primaryLayer3Fenced(ctx context.Context, scope string, p *spec.PostgresReplica) bool {
	if p == nil || p.GetPrimaryServer() == "" {
		return false
	}
	res, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, p, "")
	return err == nil && primaryReportedFenced(res)
}

func (h *Handler) clearCachedAgentLocallyFenced(dbID, serverID string) {
	if h.failover == nil || dbID == "" || serverID == "" {
		return
	}
	h.failover.mu.Lock()
	if st := h.failover.dbs[dbID]; st != nil {
		if ag := st.agentStates[serverID]; ag != nil {
			ag.LocallyFenced = false
		}
	}
	h.failover.mu.Unlock()
}

// primaryLocallyFenced reports whether primaryID reported LocallyFenced=true
// for dbID at a generation >= minGen. A stale flag from an older generation
// after disarm, rebuild, or failback returns false (ADR 0137 E3, P1).
func (h *Handler) primaryLocallyFenced(dbID, primaryID string, minGen uint64) bool {
	if dbID == "" || primaryID == "" || minGen == 0 {
		return false
	}
	matches := func(ag *agentv1.DatabaseFailoverAgentState) bool {
		return ag != nil && ag.GetLocallyFenced() && ag.GetHighestGeneration() >= minGen
	}
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			if matches(st.agentStates[primaryID]) {
				h.failover.mu.Unlock()
				return true
			}
		}
		h.failover.mu.Unlock()
	}
	if h.agents != nil {
		if sess, ok := h.agents.Session(primaryID); ok {
			for _, ag := range sess.DatabaseFailoverStates() {
				if ag.GetDatabaseId() == dbID && matches(ag) {
					return true
				}
			}
		}
	}
	return false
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
	_, err := h.failoverLeaseCallResult(ctx, server, scope, op, p, role, gen, key, peerMeshIP, false)
	return err
}

func (h *Handler) failoverLeaseCallResult(ctx context.Context, server, scope string, op agentv1.PostgresReplicaCall_Operation, p *spec.PostgresReplica, role string, gen uint64, key []byte, peerMeshIP string, releaseVeto bool) (*agentv1.PostgresReplicaResult, error) {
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
		ReleaseVeto:    releaseVeto,
		PeerMeshIp:     peerMeshIP,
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

func (h *Handler) waitFailoverBarrier(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	if h.failover != nil && h.failover.barrierWait != nil {
		return h.failover.barrierWait(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Handler) setReplicaRelayDrainStatus(ctx context.Context, out *v1.DatabaseFailoverStatus, changeID, standbyID string) bool {
	if changeID == "" || h.replicaEngine == nil {
		return false
	}
	change, err := h.replicaEngine.Change(ctx, changeID)
	if err != nil || change.State != store.ChangeApplying || !change.Progress.WaitingForReplicaRelay() {
		return false
	}
	out.State = "promoting"
	out.ReasonCode = "failover_relay_draining"
	out.Reason = "The database is down while the standby applies its received relay logs."
	out.ActiveChangeId = changeID
	out.StandbyServerId = standbyID
	out.StandbyServerName = h.replicaServerName(ctx, standbyID)
	return true
}

// buildFailoverStatus computes DatabaseFailoverStatus for ListDatabaseReplicas.
func (h *Handler) buildFailoverStatus(ctx context.Context, p *placed, engine spec.ReplicaEngine, rows []replicaStoreRow, replicas []*v1.DatabaseReplica, meshEnabled, primaryFenced bool) *v1.DatabaseFailoverStatus {
	policy := p.spec.GetDatabaseFailover()
	out := &v1.DatabaseFailoverStatus{
		Enabled:       policy.GetEnabled(),
		State:         "off",
		Mode:          policy.GetMode(),
		WaitSeconds:   policy.GetWaitSeconds(),
		MaxLagSeconds: policy.GetMaxLagSeconds(),
	}
	if out.Enabled && h.failover != nil {
		out.RestartEvidenceUnavailable = h.failover.bootID == ""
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
			ChangeId:         storedState.LastChangeID,
			FromServerId:     storedState.LastFromServer,
			FromServerName:   storedState.LastFromName,
			ToServerId:       storedState.LastToServer,
			ToServerName:     storedState.LastToName,
			Synchronous:      storedState.LastSyncMode,
			Outcome:          storedState.LastOutcome,
			Reason:           storedState.LastReason,
			LossBoundSeconds: storedState.LastLossBoundSeconds,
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
		} else if retiredRow == nil ||
			rows[i].spec.GetFailoverGeneration() > retiredRow.spec.GetFailoverGeneration() ||
			(rows[i].spec.GetFailoverGeneration() == retiredRow.spec.GetFailoverGeneration() &&
				((storedState.LastChangeID != "" && rows[i].row.ChangeID == storedState.LastChangeID) ||
					rows[i].row.Revision > retiredRow.row.Revision)) {
			retiredRow = &rows[i]
		}
	}
	if len(activeStandbys) == 1 {
		out.StandbyServerId = activeStandbys[0].spec.GetServer()
		out.StandbyServerName = h.replicaServerName(ctx, out.StandbyServerId)
		out.Generation = activeStandbys[0].spec.GetFailoverGeneration()
		if cacheReplicaEngine(engine) {
			out.CacheBacklogBytes = min(activeStandbys[0].spec.GetRetention(), database.ReplicaBacklogBytes)
		}
	}
	if cacheReplicaEngine(engine) {
		if out.CacheBacklogBytes == 0 && retiredRow != nil {
			out.CacheBacklogBytes = min(retiredRow.spec.GetRetention(), database.ReplicaBacklogBytes)
		}
		out.MaxLagSeconds = 0
		out.MaxLagBytes = cmp.Or(policy.GetMaxLagBytes(), int64(defaultFailoverCacheLag))
		if out.CacheBacklogBytes > 0 {
			out.MaxLagBytes = min(out.MaxLagBytes, out.CacheBacklogBytes)
		}
	}

	// Hide on single-server installs (ADR 0137).
	if activeServers <= 1 && !policy.GetEnabled() {
		out.ReasonCode = "single_server"
		return out
	}

	// Check if recently failed over and awaiting rebuild, or if the last
	// automatic promotion failed after Start while the old primary stays fenced (C3).
	if !policy.GetEnabled() && len(activeStandbys) == 0 {
		if retiredRow != nil && h.setReplicaRelayDrainStatus(ctx, out, retiredRow.row.ChangeID, retiredRow.spec.GetServer()) {
			return out
		}
		if storedState.LastOutcome == "failed" &&
			(retiredRow == nil || retiredRow.row.ChangeID == "" || storedState.LastChangeID == "" || retiredRow.row.ChangeID == storedState.LastChangeID) {
			out.State = "degraded"
			out.ReasonCode = "failover_failed"
			if h.replicaEngine != nil && storedState.LastChangeID != "" {
				if change, err := h.replicaEngine.Change(ctx, storedState.LastChangeID); err == nil {
					out.FailureReason = change.Progress.ReplicaRelayFailure()
				}
			}
			out.Reason = cmp.Or(storedState.LastReason, "Automatic failover did not confirm promotion yet.")
			out.ActiveChangeId = storedState.LastChangeID
			out.BlockingChangeId = storedState.LastChangeID
			targetID := storedState.LastToServer
			if targetID == "" && retiredRow != nil {
				targetID = retiredRow.spec.GetServer()
			}
			out.BlockingServerId = targetID
			if targetID != "" {
				out.BlockingServerName = cmp.Or(storedState.LastToName, h.replicaServerName(ctx, targetID))
			}
			if storedState.LastFromServer != "" {
				out.PrimaryServerId = storedState.LastFromServer
				out.PrimaryServerName = cmp.Or(storedState.LastFromName, h.replicaServerName(ctx, storedState.LastFromServer))
			}
			return out
		}
		if storedState.LastOutcome == "promoted" && retiredRow != nil {
			out.State = "failed_over"
			out.RebuildServerId = retiredRow.spec.GetPrimaryServer()
			out.RebuildServerName = h.replicaServerName(ctx, out.RebuildServerId)
			fence := h.fenceOutcome(ctx, retiredRow.spec)
			out.CanRebuild = h.replicaOnline(out.RebuildServerId) && fence.State == "fenced"
			// F3: if the standby exited recovery late after the automatic
			// failover change itself failed (for example a later link-cutover
			// step did not run), surface that explicitly on the failed_over
			// status so the panel warns the operator and points to the change.
			if storedState.LastChangeID != "" && h.db != nil {
				var chState string
				_ = h.db.View(ctx, func(tx *store.Tx) error {
					if ch, err := tx.GetChange(ctx, storedState.LastChangeID); err == nil {
						if !revision.PromotionRemainingStepsApplied(ch) {
							chState = ch.State
						}
					}
					return nil
				})
				if chState == store.ChangeFailed {
					fromName := cmp.Or(storedState.LastFromName, out.RebuildServerName, retiredRow.spec.GetPrimaryServer())
					out.ReasonCode = "failover_change_incomplete"
					out.ActiveChangeId = storedState.LastChangeID
					out.BlockingChangeId = storedState.LastChangeID
					if fromName != "" {
						out.Reason = fmt.Sprintf("Linked apps may still point at %s.", fromName)
					} else {
						out.Reason = "Linked apps may still point at the old primary."
					}
				}
			}
			return out
		}
	}

	// If currently off, check whether a leftover live synchronous setting on a
	// disarmed primary is currently stalling writes (T2), then evaluate
	// prerequisites so the panel can display the exact action.
	if !policy.GetEnabled() {
		if len(activeStandbys) == 1 && h.failover != nil {
			h.failover.mu.Lock()
			st := h.failover.dbs[p.db.GetId()]
			leftoverStalled := st != nil && (st.syncStalled || st.pauseReasonCode == "failover_sync_stalled")
			blockingID := ""
			blockingName := ""
			if st != nil {
				blockingID = st.blockingServerID
				blockingName = st.blockingServerName
			}
			h.failover.mu.Unlock()
			if leftoverStalled {
				out.State = "degraded"
				out.ReasonCode = "failover_sync_stalled"
				out.BlockingServerId = cmp.Or(blockingID, out.StandbyServerId)
				out.BlockingServerName = cmp.Or(blockingName, out.StandbyServerName)
				out.Reason = cmp.Or(out.BlockingServerName, "Standby") + " disconnected"
				return out
			}
		}
		if len(p.servers) == 0 || (len(activeStandbys) == 1 && h.primaryServerRevoked(ctx, activeStandbys[0].spec.GetPrimaryServer())) {
			out.ReasonCode = "failover_primary_removed"
			out.Reason = "The primary's server was removed. Promote the replica to restore the database."
			return out
		}
		if primaryFenced {
			out.ReasonCode = "failover_primary_locally_fenced"
			out.BlockingServerId = out.PrimaryServerId
			out.BlockingServerName = out.PrimaryServerName
			out.Reason = out.PrimaryServerName + " is stopped and fenced. Promote the replica to restore the database."
			return out
		}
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
			err := h.checkFailoverAgent(pair[0], pair[1], engine)
			if err == nil {
				continue
			}
			out.ReasonCode = reasonCodeOf(err)
			out.Reason = err.Error()
			out.BlockingServerId = pair[0]
			out.BlockingServerName = pair[1]
			return out
		}
		if maxGen, mismatch, blockingID := h.checkFailoverGenerationAgreement(p.db.GetId(), out.PrimaryServerId, out.StandbyServerId, activeStandbys[0].spec, storedState); mismatch {
			out.State = "paused"
			out.BlockingServerId = blockingID
			if blockingID != "" {
				out.BlockingServerName = h.replicaServerName(ctx, blockingID)
			}
			genBehind := activeStandbys[0].spec.GetAutomaticFailover() &&
				(storedState.Generation > activeStandbys[0].spec.GetFailoverGeneration() || maxGen > activeStandbys[0].spec.GetFailoverGeneration())
			if !genBehind && activeStandbys[0].spec.GetAutomaticFailover() && h.primaryLocallyFenced(p.db.GetId(), out.PrimaryServerId, activeStandbys[0].spec.GetFailoverGeneration()) {
				out.ReasonCode = "failover_primary_locally_fenced"
				out.BlockingServerId = out.PrimaryServerId
				out.BlockingServerName = out.PrimaryServerName
				out.Reason = out.PrimaryServerName + " was stopped and locally disarmed. Promote the replica to restore writes."
				return out
			}
			out.ReasonCode = "failover_restore_mismatch"
			if out.BlockingServerName != "" {
				out.Reason = out.BlockingServerName + " already moved ahead of this backup, so automatic failover is suspended."
			} else {
				out.Reason = "A database server already moved ahead of this backup, so automatic failover is suspended."
			}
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

	if primaryFenced && !h.failoverInFlight(p.db.GetId()) {
		out.State = "paused"
		out.ReasonCode = "failover_primary_locally_fenced"
		out.BlockingServerId = out.PrimaryServerId
		out.BlockingServerName = out.PrimaryServerName
		out.Reason = out.PrimaryServerName + " was stopped and locally disarmed. Promote the replica to restore writes."
		return out
	}

	if maxGen, mismatch, blockingID := h.checkFailoverGenerationAgreement(p.db.GetId(), out.PrimaryServerId, out.StandbyServerId, standbyRow.spec, storedState); mismatch {
		out.State = "paused"
		out.BlockingServerId = blockingID
		if blockingID != "" {
			out.BlockingServerName = h.replicaServerName(ctx, blockingID)
		}
		genBehind := standbyRow.spec.GetAutomaticFailover() &&
			(storedState.Generation > standbyRow.spec.GetFailoverGeneration() || maxGen > standbyRow.spec.GetFailoverGeneration())
		if !genBehind && standbyRow.spec.GetAutomaticFailover() && h.primaryLocallyFenced(p.db.GetId(), out.PrimaryServerId, standbyRow.spec.GetFailoverGeneration()) {
			out.ReasonCode = "failover_primary_locally_fenced"
			out.BlockingServerId = out.PrimaryServerId
			out.BlockingServerName = out.PrimaryServerName
			out.Reason = out.PrimaryServerName + " was stopped and locally disarmed. Promote the replica to restore writes."
			return out
		}
		out.ReasonCode = "failover_restore_mismatch"
		if out.BlockingServerName != "" {
			out.Reason = out.BlockingServerName + " already moved ahead of this backup, so automatic failover is suspended."
		} else {
			out.Reason = "A database server already moved ahead of this backup, so automatic failover is suspended."
		}
		return out
	}

	// Populate live lease, witness, and coordinator state from monotonic memory.
	now := h.failover.nowMono()
	var (
		promoting          bool
		vetoedForPromotion bool
		activeChangeID     string
		countingDown       bool
		countdownRemMs     int64
		countdownWallEnd   time.Time
		pauseCode          string
		pauseMsg           string
		blockingChangeID   string
		blockingServerID   string
		blockingServerName string
	)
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
				inOutage := !st.countdownStartedAt.IsZero() || st.promoting
				out.WitnessOk = st.lastWitness.GetInRecovery() && repState != "stopped" && repState != "target_fenced" && (repState != "broken" || inOutage)
				if !out.LeaseValid && st.lastWitness.GetLastGrantAgeMs() >= 0 && time.Duration(st.lastWitness.GetLastGrantAgeMs())*time.Millisecond < failoverLeaseWindow {
					out.LeaseValid = true
					out.LeaseRemainingMs = (failoverLeaseWindow - time.Duration(st.lastWitness.GetLastGrantAgeMs())*time.Millisecond).Milliseconds()
					out.LeaseRenewedBy = "standby"
				}
			}
			if st.promoting && (st.promotingGen == 0 || st.promotingGen == out.Generation) {
				promoting = true
				activeChangeID = st.activeChangeID
			}
			vetoedForPromotion = st.vetoedForPromotion
			if !st.countdownStartedAt.IsZero() {
				countingDown = true
				countdownRemMs = max(0, st.countdownDeadline.Sub(now).Milliseconds())
				countdownWallEnd = st.countdownWallEnd
			}
			pauseCode = st.pauseReasonCode
			pauseMsg = st.pauseReason
			blockingChangeID = st.blockingChangeID
			blockingServerID = st.blockingServerID
			blockingServerName = st.blockingServerName
		}
		h.failover.mu.Unlock()
	}

	if promoting {
		if h.setReplicaRelayDrainStatus(ctx, out, activeChangeID, out.StandbyServerId) {
			return out
		}
		out.State = "promoting"
		out.ActiveChangeId = activeChangeID
		out.ReasonCode = "failover_promoting"
		out.Reason = fmt.Sprintf("Promoting %s and updating linked apps.", out.StandbyServerName)
		return out
	}
	if countingDown && !isFailoverRetry(pauseCode) {
		out.State = "counting_down"
		out.CountdownRemainingMs = countdownRemMs
		if !countdownWallEnd.IsZero() {
			out.CountdownDeadline = timestamppb.New(countdownWallEnd)
		}
		out.CanCancel = !vetoedForPromotion
		out.ReasonCode = "failover_counting_down"
		out.Reason = fmt.Sprintf("%s is unreachable to both the control server and %s.", out.PrimaryServerName, out.StandbyServerName)
		return out
	}
	if pauseCode == "" && !storedState.CancelledOutageAt.IsZero() && storedState.CancelledPrimaryServer == out.PrimaryServerId && !out.LeaseValid {
		pauseCode = "failover_cancelled"
		pauseMsg = fmt.Sprintf("Failover cancelled for this outage on %s. Failover resumes automatically once %s reconnects.", out.PrimaryServerName, out.PrimaryServerName)
		blockingServerID = out.PrimaryServerId
		blockingServerName = out.PrimaryServerName
	}

	// Check degraded / paused conditions (including S7 sync capability downgrade).
	isSyncStatus := out.Mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC || standbyRow.spec.GetSynchronous()
	for _, pair := range [][2]string{{out.PrimaryServerId, out.PrimaryServerName}, {out.StandbyServerId, out.StandbyServerName}} {
		err := h.checkFailoverAgent(pair[0], pair[1], engine)
		if err == nil && isSyncStatus {
			err = h.checkFailoverSyncAgent(pair[0], pair[1])
		}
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
	if pauseCode != "" {
		if pauseCode == "failover_sync_stalled" || pauseCode == "failover_primary_stop_pending" {
			out.State = "degraded"
		} else {
			out.State = "paused"
		}
		out.ReasonCode = pauseCode
		out.Reason = pauseMsg
		out.CanCancel = isFailoverRetry(pauseCode) && countingDown && !vetoedForPromotion
		out.BlockingChangeId = blockingChangeID
		out.BlockingServerId = blockingServerID
		out.BlockingServerName = blockingServerName
		return out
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

// failoverInFlight reports whether the coordinator is counting down or
// promoting this database. While it is, the live state describes the database
// better than the old primary's fence, which the automatic change itself sets.
func (h *Handler) failoverInFlight(dbID string) bool {
	if h.failover == nil {
		return false
	}
	h.failover.mu.Lock()
	defer h.failover.mu.Unlock()
	st := h.failover.dbs[dbID]
	return st != nil && (st.promoting || !st.countdownStartedAt.IsZero())
}
