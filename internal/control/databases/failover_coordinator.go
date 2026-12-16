// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	failoverAlertRuleName        = "Database automatic failover"
	failoverWALSampleStaleWindow = 20 * time.Second
)

// RunFailoverCoordinator runs the automatic database failover loop until ctx is
// cancelled (ADR 0137). On startup it discards any stale planned automatic
// failover changes left behind by a crash between Propose and Start (C8).
func (h *Handler) RunFailoverCoordinator(ctx context.Context) {
	if h.failover == nil {
		return
	}
	if h.db != nil {
		go h.runFailoverEvidence(ctx)
	}
	h.discardStaleAutoFailoverPlans(ctx)
	tick := h.failover.tickDur()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.stepFailoverCoordinator(ctx)
		}
	}
}

// discardStaleAutoFailoverPlans discards any ChangePlanned automatic failover
// change left behind if the control server stopped between Propose and Start (C8).
func (h *Handler) discardStaleAutoFailoverPlans(ctx context.Context) {
	if h.db == nil || h.replicaEngine == nil {
		return
	}
	var staleIDs []string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		var page store.ChangePage
		for range 10 {
			changes, err := tx.ListChanges(ctx, page, 200)
			if err != nil || len(changes) == 0 {
				return err
			}
			for i := range changes {
				ch := changes[i]
				if ch.State != store.ChangePlanned || ch.Actor != revision.SystemActor || ch.ProposedVia != revision.ViaAutomatic || !isAutoFailoverChange(ch) {
					continue
				}
				full, gerr := tx.GetChange(ctx, ch.ID)
				if gerr != nil {
					continue
				}
				if slices.ContainsFunc(full.Items, func(it store.ChangeItem) bool { return it.Kind == string(pgreplica.Kind) }) {
					staleIDs = append(staleIDs, ch.ID)
				}
			}
			if len(changes) < 200 {
				return nil
			}
			last := changes[len(changes)-1]
			page = store.ChangePage{CreatedAt: last.CreatedAt, ID: last.ID}
		}
		return nil
	})
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	for _, changeID := range staleIDs {
		if ctx.Err() != nil {
			return
		}
		_ = h.replicaEngine.Discard(ctx, changeID, by)
	}
}

type armedFailoverTarget struct {
	scope       string
	replicaRow  store.Resource
	replica     *spec.PostgresReplica
	serviceRow  store.Resource
	service     *spec.Service
	storedState store.DatabaseFailoverState
	primaryID   string
	primaryName string
	standbyID   string
	standbyName string
	cordoned    bool
}

type recentChangeInfo struct {
	change  store.Change
	servers []string
	items   []store.ChangeItem
}

type unrecordedAutoFailover struct {
	dbID              string
	svcName           string
	primaryID         string
	primaryName       string
	standbyID         string
	standbyName       string
	changeID          string
	appliedAt         time.Time
	lagSec            int64
	lagBytes          int64
	lossBoundSeconds  *int64
	syncMode          bool
	outcome           string // "promoted" or "failed"
	reason            string
	promotedConfirmed bool
	changeFailed      bool
}

type failedAutoPromotion struct {
	scope            string
	dbID             string
	svcName          string
	replica          *spec.PostgresReplica
	generation       uint64
	changeID         string
	primaryID        string
	primaryName      string
	standbyID        string
	standbyName      string
	lagSec           int64
	lagBytes         int64
	lossBoundSeconds *int64
	syncMode         bool
	failoverAt       time.Time
}

type leftoverSyncPrimary struct {
	scope   string
	dbID    string
	server  string
	replica *spec.PostgresReplica
}

type leftoverSyncTarget struct {
	scope       string
	dbID        string
	svcName     string
	replicaRow  store.Resource
	replica     *spec.PostgresReplica
	primaryID   string
	primaryName string
	standbyID   string
	standbyName string
}

type relayDrainPromotion struct {
	dbID, svcName, standbyID, standbyName, changeID string
	startedAt                                       time.Time
}

type failoverSnapshot struct {
	targets             []armedFailoverTarget
	relayDrains         []relayDrainPromotion
	targetGens          map[string]uint64
	syncArmedDBs        map[string]bool
	recordedChanges     map[string]string
	recentChanges       []recentChangeInfo
	streamingDBs        map[string]bool
	allDBIDs            map[string]bool
	openAlerts          map[string]store.Alert
	unrecordedFails     []unrecordedAutoFailover
	failedPromotions    []failedAutoPromotion
	leftoverSyncs       []leftoverSyncPrimary
	leftoverSyncTargets []leftoverSyncTarget
}

func (h *Handler) hasPromotingFailover() bool {
	if h.failover == nil {
		return false
	}
	h.failover.mu.Lock()
	defer h.failover.mu.Unlock()
	for _, st := range h.failover.dbs {
		if st.promoting {
			return true
		}
	}
	return false
}

func (h *Handler) stepFailoverCoordinator(ctx context.Context) {
	if h.db == nil || h.keeper == nil || h.failover == nil || h.replicaEngine == nil {
		return
	}
	snap, err := h.loadFailoverSnapshot(ctx)
	if err != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "database failover coordinator could not read store", slog.String("error", err.Error()))
		}
		return
	}
	promoting := h.hasPromotingFailover()
	// L1: execute zero write transactions on idle ticks when nothing is armed,
	// no promotion is in flight, no failover alerts are open, no failover needs
	// recording, no leftover sync setting needs clearing, and no failed promotion
	// is awaiting late confirmation.
	if len(snap.targets) == 0 && len(snap.relayDrains) == 0 && len(snap.openAlerts) == 0 && len(snap.unrecordedFails) == 0 && len(snap.failedPromotions) == 0 && len(snap.leftoverSyncs) == 0 && len(snap.leftoverSyncTargets) == 0 && !promoting {
		return
	}
	for i := range snap.leftoverSyncs {
		if ctx.Err() != nil {
			return
		}
		h.clearLeftoverPrimarySync(ctx, &snap.leftoverSyncs[i])
	}
	monoNow := h.failover.nowMono()
	for i := range snap.leftoverSyncTargets {
		if ctx.Err() != nil {
			return
		}
		lt := &snap.leftoverSyncTargets[i]
		if h.primaryReportsLeftoverLiveSync(lt.dbID, lt.primaryID, lt.replica.GetSlot()) {
			snap.syncArmedDBs[lt.dbID] = true
			h.evaluateLeftoverSyncStall(ctx, lt, snap.recentChanges, snap.openAlerts, monoNow)
		} else {
			h.clearFailoverSyncStallState(ctx, lt.dbID)
		}
	}
	if promoting {
		h.settleInMemoryPromotions(ctx, &snap)
	}
	for i := range snap.unrecordedFails {
		if ctx.Err() != nil {
			return
		}
		h.recordAutoFailoverOutcome(ctx, &snap.unrecordedFails[i], snap.openAlerts)
	}
	for i := range snap.failedPromotions {
		if ctx.Err() != nil {
			return
		}
		h.reconcileFailedAutoPromotion(ctx, &snap.failedPromotions[i], snap.openAlerts)
	}
	h.reconcileRelayDrainAlerts(ctx, &snap)
	h.resolveRecoveredFailoverAlerts(ctx, snap.openAlerts, snap.streamingDBs, snap.allDBIDs, snap.syncArmedDBs, snap.targetGens)
	for i := range snap.targets {
		if ctx.Err() != nil {
			return
		}
		h.evaluateFailoverTarget(ctx, &snap.targets[i], snap.recentChanges, snap.openAlerts)
	}
}

func (h *Handler) loadFailoverSnapshot(ctx context.Context) (failoverSnapshot, error) {
	snap := failoverSnapshot{
		targetGens:      make(map[string]uint64),
		syncArmedDBs:    make(map[string]bool),
		recordedChanges: make(map[string]string),
		streamingDBs:    make(map[string]bool),
		allDBIDs:        make(map[string]bool),
		openAlerts:      make(map[string]store.Alert),
	}

	err := h.db.View(ctx, func(tx *store.Tx) error {
		// L1: read currently open failover alerts inside the single read transaction
		// so alert resolution and deduplication avoid needless write transactions.
		if open, err := tx.OpenAlerts(ctx); err == nil {
			for i := range open {
				if open[i].RuleID == store.DatabaseFailoverAlertRule {
					snap.openAlerts[open[i].Thing] = open[i]
				}
			}
		}

		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		var maintServerIDs []string
		maintServerSeen := make(map[string]bool)
		noteMaintServer := func(id string) {
			if id != "" && !maintServerSeen[id] {
				maintServerSeen[id] = true
				maintServerIDs = append(maintServerIDs, id)
			}
		}
		if len(rows) > 0 {
			specs := make([]store.StoredSpec, len(rows))
			for i, row := range rows {
				specs[i] = store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec}
			}
			decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, specs)
			if err != nil {
				return err
			}
			serverNames := map[string]string{}
			if srvs, err := tx.ListServers(ctx); err == nil {
				for i := range srvs {
					serverNames[srvs[i].ID] = srvs[i].Name
				}
			}
			type promotedCandidate struct {
				row store.Resource
				rep *spec.PostgresReplica
			}
			newestPromoted := make(map[string]promotedCandidate)
			for i, row := range rows {
				if rejected[i] != nil {
					continue
				}
				rep, ok := decoded[i].(*spec.PostgresReplica)
				if !ok || rep.GetDatabaseId() == "" {
					continue
				}
				dbID := rep.GetDatabaseId()
				snap.allDBIDs[dbID] = true
				if rep.GetPromoted() {
					// C1: keep ONLY the single newest promoted row per database
					// (highest generation, tie-breaking on revision and change ID)
					// so an earlier automatic failover never overwrites a newer one.
					cur, exists := newestPromoted[dbID]
					if !exists ||
						rep.GetFailoverGeneration() > cur.rep.GetFailoverGeneration() ||
						(rep.GetFailoverGeneration() == cur.rep.GetFailoverGeneration() &&
							(row.Revision > cur.row.Revision ||
								(row.Revision == cur.row.Revision && row.ChangeID > cur.row.ChangeID))) {
						newestPromoted[dbID] = promotedCandidate{row: row, rep: rep}
					}
					continue
				}
				// Track databases that have a healthy non-promoted replica for alert resolution.
				if h.failoverStandbyStreaming(dbID, rep.GetServer()) {
					snap.streamingDBs[dbID] = true
				}
				if rep.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !rep.GetAutomaticFailover() {
					continue
				}

				svcRow, err := tx.GetResource(ctx, "service", row.Scope, rep.GetService())
				if err != nil || len(svcRow.Spec) == 0 {
					continue
				}
				svcVals, svcRej, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(svcRow.ID, svcRow.Kind, svcRow.Revision), Spec: svcRow.Spec}})
				if err != nil || svcRej[0] != nil {
					continue
				}
				svc, ok := svcVals[0].(*spec.Service)
				if !ok {
					continue
				}
				desiredSync := svc.GetDatabaseFailover().GetEnabled() &&
					svc.GetDatabaseFailover().GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC &&
					rep.GetAutomaticFailover() &&
					rep.GetSynchronous()
				if rep.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !desiredSync && h.primaryReportsLeftoverLiveSync(dbID, rep.GetPrimaryServer(), rep.GetSlot()) {
					if h.replicaOnline(rep.GetPrimaryServer()) && h.primaryHasSyncCapability(rep.GetPrimaryServer()) {
						snap.leftoverSyncs = append(snap.leftoverSyncs, leftoverSyncPrimary{
							scope:   row.Scope,
							dbID:    dbID,
							server:  rep.GetPrimaryServer(),
							replica: rep,
						})
					}
					if !svc.GetDatabaseFailover().GetEnabled() || !rep.GetAutomaticFailover() {
						noteMaintServer(rep.GetServer())
						snap.leftoverSyncTargets = append(snap.leftoverSyncTargets, leftoverSyncTarget{
							scope:       row.Scope,
							dbID:        dbID,
							svcName:     rep.GetService(),
							replicaRow:  row,
							replica:     rep,
							primaryID:   rep.GetPrimaryServer(),
							primaryName: cmp.Or(serverNames[rep.GetPrimaryServer()], rep.GetPrimaryServer()),
							standbyID:   rep.GetServer(),
							standbyName: cmp.Or(serverNames[rep.GetServer()], rep.GetServer()),
						})
					}
				}
				if !svc.GetDatabaseFailover().GetEnabled() || !rep.GetAutomaticFailover() {
					continue
				}
				storedState, err := tx.GetDatabaseFailoverState(ctx, dbID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if storedState.LastChangeID != "" {
					snap.recordedChanges[dbID] = storedState.LastChangeID
				}
				var cordoned bool
				if hostRow, err := tx.GetResource(ctx, "server.host", rep.GetPrimaryServer(), "host"); err == nil && len(hostRow.Spec) > 0 {
					var host spec.ServerHost
					if proto.Unmarshal(hostRow.Spec, &host) == nil {
						cordoned = host.GetCordoned()
					}
				}
				primaryID := rep.GetPrimaryServer()
				noteMaintServer(primaryID)
				noteMaintServer(rep.GetServer())
				snap.targetGens[dbID] = rep.GetFailoverGeneration()
				if svc.GetDatabaseFailover().GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC && rep.GetSynchronous() {
					snap.syncArmedDBs[dbID] = true
				}
				snap.targets = append(snap.targets, armedFailoverTarget{
					scope:       row.Scope,
					replicaRow:  row,
					replica:     rep,
					serviceRow:  svcRow,
					service:     svc,
					storedState: storedState,
					primaryID:   primaryID,
					primaryName: cmp.Or(serverNames[primaryID], primaryID),
					standbyID:   rep.GetServer(),
					standbyName: cmp.Or(serverNames[rep.GetServer()], rep.GetServer()),
					cordoned:    cordoned,
				})
			}

			// M4 / C1 / C3: derive missing outcomes (both applied and failed after Start)
			// from ONLY the single newest promoted row per database, never re-recording
			// a change already stored or older than LastFailoverAt.
			for dbID, cand := range newestPromoted {
				storedState, stErr := tx.GetDatabaseFailoverState(ctx, dbID)
				if stErr != nil && !errors.Is(stErr, store.ErrNotFound) {
					return stErr
				}
				if storedState.LastChangeID != "" {
					snap.recordedChanges[dbID] = storedState.LastChangeID
				}
				// D3: if the newest automatic failover recorded "failed" (for example
				// pg_promote timed out while PostgreSQL finished promoting moments later)
				// and no new standby is attached yet, poll R so the state advances to
				// "promoted" and offers Rebuild once PostgreSQL exits recovery.
				if !snap.streamingDBs[dbID] && storedState.LastOutcome == "failed" &&
					cand.rep.GetFailoverGeneration() > 0 && cand.rep.GetFailoverGeneration() >= storedState.Generation &&
					(storedState.LastChangeID == "" || cand.row.ChangeID == "" || storedState.LastChangeID == cand.row.ChangeID) {
					snap.failedPromotions = append(snap.failedPromotions, failedAutoPromotion{
						scope:            cand.row.Scope,
						dbID:             dbID,
						svcName:          cand.rep.GetService(),
						replica:          cand.rep,
						generation:       cand.rep.GetFailoverGeneration(),
						changeID:         cmp.Or(storedState.LastChangeID, cand.row.ChangeID),
						primaryID:        cmp.Or(storedState.LastFromServer, cand.rep.GetPrimaryServer()),
						primaryName:      cmp.Or(storedState.LastFromName, serverNames[cand.rep.GetPrimaryServer()], cand.rep.GetPrimaryServer()),
						standbyID:        cmp.Or(storedState.LastToServer, cand.rep.GetServer()),
						standbyName:      cmp.Or(storedState.LastToName, serverNames[cand.rep.GetServer()], cand.rep.GetServer()),
						lagSec:           storedState.LastLagSeconds,
						lagBytes:         max(storedState.LastLagBytes, 0),
						lossBoundSeconds: storedState.LastLossBoundSeconds,
						syncMode:         storedState.LastSyncMode,
						failoverAt:       storedState.LastFailoverAt,
					})
				}
				if cand.row.ChangeID == "" || storedState.LastChangeID == cand.row.ChangeID &&
					(storedState.LastOutcome == "promoted" || !database.ReplicaSQL(cand.rep.GetEngine())) {
					continue
				}
				ch, chErr := tx.GetChange(ctx, cand.row.ChangeID)
				if chErr != nil {
					continue
				}
				if ch.State == store.ChangeApplying && database.ReplicaSQL(cand.rep.GetEngine()) && isAutoFailoverChange(ch) {
					snap.relayDrains = append(snap.relayDrains, relayDrainPromotion{
						dbID: dbID, svcName: cand.rep.GetService(), standbyID: cand.rep.GetServer(),
						standbyName: cmp.Or(serverNames[cand.rep.GetServer()], cand.rep.GetServer()),
						changeID:    ch.ID, startedAt: ch.CreatedAt,
					})
				}
				if ch.State == store.ChangePlanned || ch.State == store.ChangeApplying || storedState.LastChangeID == ch.ID {
					continue
				}
				rec, ok := extractUnrecordedAutoFailover(cand.rep, ch, serverNames)
				if !ok {
					continue
				}
				if !storedState.LastFailoverAt.IsZero() && !rec.appliedAt.IsZero() && rec.appliedAt.Before(storedState.LastFailoverAt) {
					continue
				}
				snap.unrecordedFails = append(snap.unrecordedFails, rec)
			}
		}

		// M10 & S3: query all applying changes (no 50-change cap) plus recent
		// maintenance fleet changes on armed primary AND standby servers directly
		// from the store so standby maintenance grace works after completion too.
		if len(snap.targets) == 0 && len(snap.leftoverSyncTargets) == 0 {
			return nil
		}
		cutoff := h.now().Add(-24 * time.Hour)
		changes, err := tx.ListApplyingAndRecentFleetChanges(
			ctx,
			maintServerIDs,
			[]string{store.FleetReboot, store.FleetInstallUpdates, store.FleetAgentUpgrade, store.FleetDockerUpgrade},
			cutoff,
		)
		if err != nil {
			return err
		}
		for i := range changes {
			ch := changes[i]
			info := recentChangeInfo{change: ch}
			if srvs, err := tx.ChangeServers(ctx, ch.ID); err == nil {
				info.servers = srvs
			}
			if ch.State == store.ChangeApplying {
				if full, err := tx.GetChange(ctx, ch.ID); err == nil {
					info.items = full.Items
				}
			}
			snap.recentChanges = append(snap.recentChanges, info)
		}
		return nil
	})
	return snap, err
}

const longRelayDrain = 3 * time.Minute

func (h *Handler) reconcileRelayDrainAlerts(ctx context.Context, snap *failoverSnapshot) {
	active := make(map[string]bool)
	for _, drain := range snap.relayDrains {
		if h.now().Sub(drain.startedAt) < longRelayDrain {
			continue
		}
		thing := "failover-relay-draining:" + drain.dbID
		change, err := h.replicaEngine.Change(ctx, drain.changeID)
		if err != nil {
			active[thing] = true
			continue
		}
		if change.State != store.ChangeApplying {
			continue
		}
		if !change.Progress.WaitingForReplicaRelay() {
			// Keep an open alert through the next drain attempt. Once the
			// replica step is finished, remaining work is unrelated.
			_, open := snap.openAlerts[thing]
			active[thing] = open && change.Progress.RunningReplicaStep()
			continue
		}
		active[thing] = true
		h.openFailoverAlert(ctx, snap.openAlerts, failoverAlertSpec{
			thing: thing, variant: "failover_relay_draining", severity: spec.AlertRule_SEVERITY_CRITICAL,
			dbID: drain.dbID, svcName: drain.svcName, serverID: drain.standbyID, serverName: drain.standbyName,
			changeID: drain.changeID, title: fmt.Sprintf("%s is still applying relay logs for %s", drain.standbyName, drain.svcName),
			detail: drain.standbyName + " is still applying received relay logs. Writes are unavailable until it finishes. Check the standby for a long transaction or a blocking lock.",
		})
	}
	for thing := range snap.openAlerts {
		if strings.HasPrefix(thing, "failover-relay-draining:") && !active[thing] {
			h.resolveFailoverAlert(ctx, snap.openAlerts, thing)
		}
	}
}

func isAutoFailoverChange(ch store.Change) bool {
	plan, _ := revision.DecodePlan(ch.Plan)
	return plan != nil && plan.SummaryMessage.GetKind() == v1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_AUTOMATIC_FAILOVER
}

func extractUnrecordedAutoFailover(rep *spec.PostgresReplica, ch store.Change, serverNames map[string]string) (unrecordedAutoFailover, bool) {
	if !isAutoFailoverChange(ch) {
		return unrecordedAutoFailover{}, false
	}
	var outcome, reason string
	switch ch.State {
	case store.ChangeApplied:
		outcome = "promoted"
	case store.ChangeFailed, store.ChangeDiscarded:
		outcome = "failed"
		reason = ch.Error
	default:
		return unrecordedAutoFailover{}, false
	}
	plan, _ := revision.DecodePlan(ch.Plan)
	var lagSec, lagBytes int64
	var lossBoundSeconds *int64
	var syncMode bool
	if plan != nil {
		for i := range plan.Notes {
			n := &plan.Notes[i]
			if n.Reason == "automatic_failover_data_loss" && len(n.Names) >= 4 {
				if v, err := strconv.ParseInt(n.Names[2], 10, 64); err == nil && v >= 0 {
					lagSec = v
				}
				if v, err := strconv.ParseInt(n.Names[3], 10, 64); err == nil && v >= 0 {
					lagBytes = v
				}
				if len(n.Names) >= 5 && n.Names[4] == "sync" {
					syncMode = true
				}
				if len(n.Names) >= 6 {
					if v, err := strconv.ParseInt(n.Names[5], 10, 64); err == nil && v >= 0 {
						lossBoundSeconds = &v
					}
				}
			}
		}
	}
	if cacheReplicaEngine(rep.GetEngine()) {
		lagSec = -1
	}
	appliedAt := ch.AppliedAt
	if appliedAt.IsZero() {
		appliedAt = ch.CreatedAt
	}
	return unrecordedAutoFailover{
		dbID:             rep.GetDatabaseId(),
		svcName:          rep.GetService(),
		primaryID:        rep.GetPrimaryServer(),
		primaryName:      cmp.Or(serverNames[rep.GetPrimaryServer()], rep.GetPrimaryServer()),
		standbyID:        rep.GetServer(),
		standbyName:      cmp.Or(serverNames[rep.GetServer()], rep.GetServer()),
		changeID:         ch.ID,
		appliedAt:        appliedAt,
		lagSec:           lagSec,
		lagBytes:         lagBytes,
		lossBoundSeconds: lossBoundSeconds,
		syncMode:         syncMode,
		outcome:          outcome,
		reason:           reason,
	}, true
}

func (h *Handler) clearPromotingState(dbID, expectedChangeID string, markHeldBack bool) {
	if h.failover == nil {
		return
	}
	h.failover.mu.Lock()
	if st := h.failover.dbs[dbID]; st != nil && (expectedChangeID == "" || st.activeChangeID == expectedChangeID) {
		st.promoting = false
		st.promotingGen = 0
		st.promotingSvcName = ""
		st.promotingPrimaryID = ""
		st.promotingPrimary = ""
		st.promotingStandbyID = ""
		st.promotingStandby = ""
		st.vetoedForPromotion = false
		st.activeChangeID = ""
		st.activeLagSec = 0
		st.activeLagBytes = 0
		st.activeLossBoundSeconds = nil
		st.activeSyncMode = false
		st.primarySilentSince = time.Time{}
		st.countdownStartedAt = time.Time{}
		st.countdownDeadline = time.Time{}
		st.countdownWallEnd = time.Time{}
		st.cancelledOutage = false
		st.heldBackOutage = markHeldBack
		if !markHeldBack {
			st.pauseReasonCode = ""
			st.pauseReason = ""
		}
	}
	h.failover.mu.Unlock()
}

// settleInMemoryPromotions tracks active automatic promotions independently of
// snap.targets (which drop a database as soon as Engine.Start commits the
// promoted replica) so st.promoting always clears once the change settles or
// the database re-arms (C2), and post-Start failures always record and alert
// without ever releasing the standby's veto (C3).
func (h *Handler) settleInMemoryPromotions(ctx context.Context, snap *failoverSnapshot) {
	type inFlight struct {
		dbID             string
		gen              uint64
		changeID         string
		svcName          string
		primaryID        string
		primary          string
		standbyID        string
		standby          string
		lagSec           int64
		lagBytes         int64
		lossBoundSeconds *int64
		syncMode         bool
	}
	var list []inFlight
	h.failover.mu.Lock()
	for dbID, st := range h.failover.dbs {
		if !st.promoting {
			continue
		}
		list = append(list, inFlight{
			dbID:             dbID,
			gen:              st.promotingGen,
			changeID:         st.activeChangeID,
			svcName:          st.promotingSvcName,
			primaryID:        st.promotingPrimaryID,
			primary:          st.promotingPrimary,
			standbyID:        st.promotingStandbyID,
			standby:          st.promotingStandby,
			lagSec:           st.activeLagSec,
			lagBytes:         st.activeLagBytes,
			lossBoundSeconds: st.activeLossBoundSeconds,
			syncMode:         st.activeSyncMode,
		})
	}
	h.failover.mu.Unlock()

	for i := range list {
		item := &list[i]
		// If the database was rebuilt and re-armed at a newer generation, drop
		// any stale in-memory promotion state immediately without recording (C2).
		if targetGen, armed := snap.targetGens[item.dbID]; armed && targetGen > item.gen {
			h.clearPromotingState(item.dbID, item.changeID, false)
			continue
		}
		if item.changeID == "" {
			h.clearPromotingState(item.dbID, "", false)
			continue
		}
		rec, err := h.replicaEngine.Change(ctx, item.changeID)
		if err != nil {
			if snap.recordedChanges[item.dbID] == item.changeID {
				h.clearPromotingState(item.dbID, item.changeID, false)
			}
			continue
		}
		if rec.State == store.ChangePlanned || rec.State == store.ChangeApplying {
			continue
		}
		outcome := "failed"
		if rec.State == store.ChangeApplied {
			outcome = "promoted"
		}
		h.clearPromotingState(item.dbID, item.changeID, outcome != "promoted")

		if snap.recordedChanges[item.dbID] == item.changeID {
			continue
		}
		// If already queued from the store snapshot, enrich its error/lag if needed.
		idx := slices.IndexFunc(snap.unrecordedFails, func(u unrecordedAutoFailover) bool {
			return u.dbID == item.dbID && u.changeID == item.changeID
		})
		if idx >= 0 {
			snap.unrecordedFails[idx].outcome = outcome
			if rec.Error != "" && snap.unrecordedFails[idx].reason == "" {
				snap.unrecordedFails[idx].reason = rec.Error
			}
			if snap.unrecordedFails[idx].lagSec == 0 && item.lagSec > 0 {
				snap.unrecordedFails[idx].lagSec = item.lagSec
			}
			if snap.unrecordedFails[idx].lagBytes == 0 && item.lagBytes > 0 {
				snap.unrecordedFails[idx].lagBytes = item.lagBytes
			}
			if item.syncMode {
				snap.unrecordedFails[idx].syncMode = true
			}
			if snap.unrecordedFails[idx].lossBoundSeconds == nil {
				snap.unrecordedFails[idx].lossBoundSeconds = item.lossBoundSeconds
			}
			continue
		}
		snap.unrecordedFails = append(snap.unrecordedFails, unrecordedAutoFailover{
			dbID:             item.dbID,
			svcName:          item.svcName,
			primaryID:        item.primaryID,
			primaryName:      item.primary,
			standbyID:        item.standbyID,
			standbyName:      item.standby,
			changeID:         item.changeID,
			appliedAt:        h.now(),
			lagSec:           item.lagSec,
			lagBytes:         item.lagBytes,
			lossBoundSeconds: item.lossBoundSeconds,
			syncMode:         item.syncMode,
			outcome:          outcome,
			reason:           rec.Error,
		})
	}
}

func (h *Handler) recordAutoFailoverOutcome(ctx context.Context, rec *unrecordedAutoFailover, openAlerts map[string]store.Alert) {
	// If the engine reports this change is still applying, wait until it settles.
	// E1: once live standby status confirms the standby exited recovery at the
	// expected generation (rec.promotedConfirmed), the outcome is "promoted"
	// whatever the change's state; never downgrade it back to "failed".
	var failureCode string
	if rec.changeID != "" && h.replicaEngine != nil {
		if chgRec, err := h.replicaEngine.Change(ctx, rec.changeID); err == nil {
			if chgRec.State == store.ChangePlanned || chgRec.State == store.ChangeApplying {
				return
			}
			if chgRec.State == store.ChangeFailed || chgRec.State == store.ChangeDiscarded {
				rec.changeFailed = true
				failureCode = chgRec.Progress.ReplicaRelayFailure()
				if !rec.promotedConfirmed {
					rec.outcome = "failed"
					if chgRec.Error != "" && rec.reason == "" {
						rec.reason = chgRec.Error
					}
				}
			}
		}
	}
	h.clearPromotingState(rec.dbID, rec.changeID, rec.outcome != "promoted")

	now := rec.appliedAt
	if now.IsZero() {
		now = h.now()
	}
	if rec.outcome == "failed" {
		// C3: NEVER release the standby's veto after Engine.Start succeeded.
		// Generation G+1 is already committed on C, and releasing R's veto on a
		// timed-out pg_promote could let P renew via R while R finishes promoting.
		reason := cmp.Or(rec.reason, "Automatic failover change did not complete.")
		var alreadyRecorded bool
		if err := h.db.Update(ctx, func(tx *store.Tx) error {
			cur, err := tx.GetDatabaseFailoverState(ctx, rec.dbID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if rec.changeID != "" && cur.LastChangeID == rec.changeID && cur.LastOutcome == "failed" {
				alreadyRecorded = true
				return nil
			}
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID:           rec.dbID,
				LastFailoverAt:       now,
				LastChangeID:         rec.changeID,
				LastFromServer:       rec.primaryID,
				LastFromName:         rec.primaryName,
				LastToServer:         rec.standbyID,
				LastToName:           rec.standbyName,
				LastLagSeconds:       rec.lagSec,
				LastLagBytes:         rec.lagBytes,
				LastLossBoundSeconds: rec.lossBoundSeconds,
				LastSyncMode:         rec.syncMode,
				LastOutcome:          "failed",
				LastReason:           reason,
				UpdatedAt:            h.now(),
			})
		}); err != nil || alreadyRecorded {
			return
		}
		h.setFailoverPause(rec.dbID, "failover_failed", reason, rec.changeID, rec.standbyID, rec.standbyName)
		h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing:      "failover-held:" + rec.dbID,
			variant:    cmp.Or(failureCode, "failover_failed"),
			severity:   spec.AlertRule_SEVERITY_CRITICAL,
			dbID:       rec.dbID,
			svcName:    rec.svcName,
			serverID:   rec.primaryID,
			serverName: rec.primaryName,
			where:      rec.standbyName,
			changeID:   rec.changeID,
			title:      fmt.Sprintf("Automatic failover for %s failed", rec.svcName),
			detail:     fmt.Sprintf("%s stopped taking writes, and automatic failover to %s did not confirm: %s Open the change or check %s.", rec.primaryName, rec.standbyName, reason, rec.standbyName),
		})
		return
	}

	if hook := h.failover.beforeRecordPromotion; hook != nil {
		hook(ctx)
	}

	var alreadyRecorded bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		cur, err := tx.GetDatabaseFailoverState(ctx, rec.dbID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if rec.changeID != "" && cur.LastChangeID == rec.changeID && cur.LastOutcome == "promoted" {
			alreadyRecorded = true
			return nil
		}
		return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
			DatabaseID:           rec.dbID,
			LastFailoverAt:       now,
			LastChangeID:         rec.changeID,
			LastFromServer:       rec.primaryID,
			LastFromName:         rec.primaryName,
			LastToServer:         rec.standbyID,
			LastToName:           rec.standbyName,
			LastLagSeconds:       rec.lagSec,
			LastLagBytes:         rec.lagBytes,
			LastLossBoundSeconds: rec.lossBoundSeconds,
			LastSyncMode:         rec.syncMode,
			LastOutcome:          "promoted",
			LastReason:           fmt.Sprintf("%s was unreachable to the control server and %s.", rec.primaryName, rec.standbyName),
			UpdatedAt:            h.now(),
		})
	}); err != nil || alreadyRecorded {
		return
	}
	// Only after the promoted outcome is durably stored do we clear the pause,
	// resolve failover-held once, and open failover-completed once (ADR 0137 E1).
	h.clearFailoverPause(rec.dbID)
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[rec.dbID]; st != nil {
			st.lastFailedProbeAt = time.Time{}
			st.lastFailedProbeChangeID = ""
		}
		h.failover.mu.Unlock()
	}
	h.resolveFailoverAlert(ctx, openAlerts, "failover-held:"+rec.dbID)
	h.resolveFailoverAlert(ctx, openAlerts, "failover-sync-stalled:"+rec.dbID)
	h.wakeFailoverMesh()
	variant := "failover_completed"
	detail := asyncFailoverLossDetail(rec.lossBoundSeconds)
	if rec.syncMode {
		variant = "failover_completed_sync"
		detail = "Synchronous replication lost zero committed writes."
	} else if rec.lagSec < 0 {
		variant = "failover_completed_cache"
	}
	detail += " Automatic failover is off until you rebuild a standby."
	if rec.changeFailed {
		detail += " Open the change to check the remaining steps."
	} else {
		detail += fmt.Sprintf(" Rebuild %s as a replica once it returns.", rec.primaryName)
	}
	h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
		thing:            "failover-completed:" + rec.dbID,
		variant:          variant,
		severity:         spec.AlertRule_SEVERITY_CRITICAL,
		dbID:             rec.dbID,
		svcName:          rec.svcName,
		serverID:         rec.primaryID,
		serverName:       rec.primaryName,
		where:            rec.standbyName,
		changeID:         rec.changeID,
		lagSecValue:      clampNonNegativeInt32(rec.lagSec),
		lossBoundSeconds: rec.lossBoundSeconds,
		changeUnfinished: rec.changeFailed,
		title:            fmt.Sprintf("%s failed over from %s to %s", rec.svcName, rec.primaryName, rec.standbyName),
		detail:           detail,
	})
}

// reconcileFailedAutoPromotion checks whether a standby whose automatic
// promotion timed out during apply (for example pg_promote waiting on replay)
// finished exiting recovery on its own. Once confirmed writable at the expected
// generation, it advances stored state to "promoted" once, resolves
// failover-held once, and opens failover-completed once (ADR 0137 D3, E1).
func (h *Handler) reconcileFailedAutoPromotion(ctx context.Context, fp *failedAutoPromotion, openAlerts map[string]store.Alert) {
	if fp.standbyID == "" || !h.replicaOnline(fp.standbyID) || !fp.replica.GetPromoted() || fp.generation == 0 {
		return
	}
	if h.failover != nil {
		monoNow := h.failover.nowMono()
		h.failover.mu.Lock()
		dbSt := h.failover.dbLocked(fp.dbID)
		if !dbSt.lastFailedProbeAt.IsZero() && dbSt.lastFailedProbeChangeID == fp.changeID &&
			monoNow.Sub(dbSt.lastFailedProbeAt) < h.failover.failedProbeDur() {
			h.failover.mu.Unlock()
			return
		}
		dbSt.lastFailedProbeAt = monoNow
		dbSt.lastFailedProbeChangeID = fp.changeID
		h.failover.mu.Unlock()
	}
	st, err := h.replicaCall(ctx, fp.standbyID, fp.scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, fp.replica, "")
	if err != nil || st == nil {
		return
	}
	if st.GetInRecovery() || st.GetAddress() == "" || st.GetState() == "stopped" || st.GetState() == "target_fenced" {
		return
	}
	at := fp.failoverAt
	if at.IsZero() {
		at = h.now()
	}
	h.recordAutoFailoverOutcome(ctx, &unrecordedAutoFailover{
		dbID:              fp.dbID,
		svcName:           fp.svcName,
		primaryID:         fp.primaryID,
		primaryName:       fp.primaryName,
		standbyID:         fp.standbyID,
		standbyName:       fp.standbyName,
		changeID:          fp.changeID,
		appliedAt:         at,
		lagSec:            fp.lagSec,
		lagBytes:          fp.lagBytes,
		lossBoundSeconds:  fp.lossBoundSeconds,
		syncMode:          fp.syncMode,
		outcome:           "promoted",
		promotedConfirmed: true,
	}, openAlerts)
}

func (h *Handler) failoverStandbyStreaming(dbID, standbyID string) bool {
	if h.failover == nil {
		return false
	}
	now := h.failover.nowMono()
	h.failover.mu.Lock()
	defer h.failover.mu.Unlock()
	st := h.failover.dbs[dbID]
	if st == nil || st.lastWitness == nil || st.lastWitnessServer != standbyID {
		return false
	}
	return now.Sub(st.lastWitnessAt) <= failoverWitnessFreshWindow &&
		st.lastWitness.GetInRecovery() &&
		st.lastWitness.GetReplicationState() == "streaming"
}

func (h *Handler) setFailoverPause(dbID, code, reason, changeID, serverID, serverName string) {
	if h.failover == nil {
		return
	}
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	st.countdownStartedAt = time.Time{}
	st.countdownDeadline = time.Time{}
	st.countdownWallEnd = time.Time{}
	st.pauseReasonCode = code
	st.pauseReason = reason
	st.retryCause, st.retryCount = "", 0
	st.blockingChangeID = changeID
	st.blockingServerID = serverID
	st.blockingServerName = serverName
	h.failover.mu.Unlock()
}

func (h *Handler) clearFailoverPause(dbID string) {
	if h.failover == nil {
		return
	}
	h.failover.mu.Lock()
	if st := h.failover.dbs[dbID]; st != nil {
		st.pauseReasonCode = ""
		st.pauseReason = ""
		st.retryCause, st.retryCount = "", 0
		st.blockingChangeID = ""
		st.blockingServerID = ""
		st.blockingServerName = ""
	}
	h.failover.mu.Unlock()
}

const (
	failoverRetryChange        = "failover_retry_change"
	failoverRetryPrimary       = "failover_retry_primary"
	failoverRetryStandby       = "failover_retry_standby"
	failoverRetryStandbyUpdate = "failover_retry_standby_update"
	failoverRetryAlertLimit    = 3
)

func isFailoverRetry(code string) bool {
	switch code {
	case failoverRetryChange, failoverRetryPrimary, failoverRetryStandby, failoverRetryStandbyUpdate:
		return true
	}
	return false
}

func (h *Handler) pauseFailoverRetry(ctx context.Context, t *armedFailoverTarget, openAlerts map[string]store.Alert, code, changeID string, delay time.Duration, vetoReleaseFailed bool) {
	dbID, svcName := t.replica.GetDatabaseId(), t.replica.GetService()
	serverID, serverName := t.standbyID, t.standbyName
	var reason string
	switch code {
	case failoverRetryChange:
		reason = "Waiting for another change to finish."
		serverID, serverName = "", ""
	case failoverRetryPrimary:
		reason = fmt.Sprintf("Waiting for %s to stop taking writes.", t.primaryName)
		serverID, serverName = t.primaryID, t.primaryName
	case failoverRetryStandby:
		reason = fmt.Sprintf("Waiting for %s to stop granting %s write access.", t.standbyName, t.primaryName)
	case failoverRetryStandbyUpdate:
		reason = fmt.Sprintf("Waiting for a fresh update from %s.", t.standbyName)
	}

	shouldAlert := vetoReleaseFailed
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	if !st.cancelledOutage {
		if st.retryCause != code {
			st.retryCause, st.retryCount = code, 0
		}
		st.retryCount = min(st.retryCount+1, failoverRetryAlertLimit)
		shouldAlert = shouldAlert || st.retryCount == failoverRetryAlertLimit
		st.pauseReasonCode, st.pauseReason = code, reason
		st.blockingChangeID, st.blockingServerID, st.blockingServerName = changeID, serverID, serverName
		delay = max(delay, database.FailoverRenewInterval)
		st.countdownDeadline = h.failover.nowMono().Add(delay)
		st.countdownWallEnd = h.now().Add(delay)
	}
	h.failover.mu.Unlock()

	if !shouldAlert {
		return
	}
	alert := failoverAlertSpec{
		thing: "failover-held:" + dbID, variant: "failover_held_back", severity: spec.AlertRule_SEVERITY_CRITICAL,
		dbID: dbID, svcName: svcName, serverID: t.primaryID, serverName: t.primaryName, where: t.standbyName,
		changeID: changeID, retryReason: code,
		title:  fmt.Sprintf("Automatic failover for %s was held back", svcName),
		detail: fmt.Sprintf("%s Writes on %s are unavailable while Dockwell retries.", reason, svcName),
	}
	// A failed veto release takes precedence over the repeated-retry warning.
	if vetoReleaseFailed {
		alert.variant = "failover_failed"
		alert.retryReason = ""
		alert.title = fmt.Sprintf("Automatic failover for %s failed", svcName)
		alert.detail = fmt.Sprintf("Automatic failover is waiting for another change to finish, so %s cannot take writes.", svcName)
	}
	h.openFailoverAlert(ctx, openAlerts, alert)
}

func parsePostgresLSN(raw string) (uint64, bool) {
	hiStr, loStr, ok := strings.Cut(strings.TrimSpace(raw), "/")
	if !ok || hiStr == "" || loStr == "" {
		return 0, false
	}
	hi, err1 := strconv.ParseUint(hiStr, 16, 32)
	lo, err2 := strconv.ParseUint(loStr, 16, 32)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return (hi << 32) | lo, true
}

type committedLagInput struct {
	maxLagSec       uint32
	lastGrantAt     time.Time
	lastAliveAt     time.Time
	unsavedGrantAge time.Duration
	healthyPrimary  bool
}

// A restarted coordinator assumes grants could have continued up to startup.
// Count that uncertainty as lag as well as aging the saved readings against it.
func (in committedLagInput) throughRecoveredGrants(startedAt, witnessAt time.Time, peerGrantAgeMS, peerUptimeMS int64) committedLagInput {
	controlGrant := startedAt
	if in.lastGrantAt.After(controlGrant) {
		controlGrant = in.lastGrantAt
	}
	latestGrant := latestFailoverGrant(controlGrant, witnessAt, peerGrantAgeMS, peerUptimeMS)
	in.unsavedGrantAge = latestGrant.Sub(in.lastGrantAt)
	in.lastGrantAt, in.lastAliveAt = controlGrant, latestGrant
	return in
}

// evaluateStreamingConfirmation enforces H1 (standby was confirmed streaming
// before the primary went quiet) in BOTH asynchronous and synchronous modes.
func evaluateStreamingConfirmation(primaryName, standbyName string, hasStreaming bool, lastStreamingAt time.Time, in committedLagInput) (int64, string, string, bool) {
	if !hasStreaming {
		return 0, "failover_held_back",
			fmt.Sprintf("Standby %s had not confirmed streaming before %s went away.", standbyName, primaryName), false
	}
	streamStaleLimit := max(time.Duration(in.maxLagSec)*time.Second, failoverWALSampleStaleWindow)
	if !in.lastAliveAt.IsZero() && !lastStreamingAt.IsZero() && in.lastAliveAt.Sub(lastStreamingAt) > streamStaleLimit {
		stoppedAgo := int64(in.lastAliveAt.Sub(lastStreamingAt).Seconds())
		if in.unsavedGrantAge > 0 {
			return stoppedAgo, "failover_standby_unhealthy",
				fmt.Sprintf("Dockwell could not confirm that %s was still receiving writes from %s before the control server restarted.", standbyName, primaryName), false
		}
		return stoppedAgo, "failover_standby_unhealthy",
			fmt.Sprintf("Standby %s stopped streaming %d s before %s went away.", standbyName, stoppedAgo, primaryName), false
	}
	return 0, "", "", true
}

// isConfirmedSynchronous reports whether PostgreSQL on the primary freshly and
// continuously confirmed this standby as its synchronous standby (sync_state='sync',
// state='streaming', live synchronous_standby_names naming the slot, caught up
// past the mode switch) right up to the outage (ADR 0137 Slice 2, S1).
func isConfirmedSynchronous(isSync bool, syncConfirmedSince, lastSyncConfirmedAt, lastGrantAt, lastAliveAt time.Time) bool {
	if !isSync || syncConfirmedSince.IsZero() || lastSyncConfirmedAt.IsZero() {
		return false
	}
	if !lastAliveAt.IsZero() && syncConfirmedSince.After(lastAliveAt) {
		return false
	}
	if !lastGrantAt.IsZero() && lastGrantAt.Sub(lastSyncConfirmedAt) > failoverWALSampleStaleWindow {
		return false
	}
	if !lastAliveAt.IsZero() && lastAliveAt.Sub(lastSyncConfirmedAt) > failoverWALSampleStaleWindow {
		return false
	}
	return true
}

// evaluatePostgresFailoverLag uses the first unreceived primary sample to date
// the lag that is known to exist. The previous covered sample dates possible
// loss, which can be older by a full sampling interval.
func evaluatePostgresFailoverLag(t *armedFailoverTarget, in committedLagInput, telemetry engineLagTelemetry, received string) (lagSec, lagBytes int64, code, reason string, ok bool) {
	if telemetry.generation != t.replica.GetFailoverGeneration() || len(telemetry.wal) == 0 {
		return 0, 0, "failover_lag_unknown", fmt.Sprintf("Primary %s had not reported its committed WAL position yet.", t.primaryName), false
	}
	head := telemetry.wal[len(telemetry.wal)-1]
	if age := in.lastGrantAt.Sub(head.at); age > failoverWALSampleStaleWindow {
		if in.unsavedGrantAge > 0 {
			return int64(age.Seconds()), 0, "failover_lag_unknown",
				fmt.Sprintf("Dockwell could not confirm recent writes on %s from the saved replication readings.", t.primaryName), false
		}
		return int64(age.Seconds()), 0, "failover_lag_unknown",
			fmt.Sprintf("Primary %s's committed WAL report was %d s old at its last renewal.", t.primaryName, int64(age.Seconds())), false
	}
	if age := in.lastAliveAt.Sub(head.at); age > max(time.Duration(in.maxLagSec)*time.Second, failoverReportingIntervalSec*time.Second) {
		return int64(age.Seconds()), 0, "failover_lag_exceeded",
			fmt.Sprintf("Primary %s's last committed WAL report is %d s old, above the %d s limit.", t.primaryName, int64(age.Seconds()), in.maxLagSec), false
	}
	receivedLSN, valid := parsePostgresLSN(received)
	if !valid {
		return 0, 0, "failover_lag_unknown", fmt.Sprintf("Standby %s had not reported its received WAL position.", t.standbyName), false
	}
	lag := in.unsavedGrantAge
	haveCoverage := true
	if receivedLSN < head.lsn {
		lagBytes = int64(min(head.lsn-receivedLSN, 1<<63-1))
		firstMissing := telemetry.wal[0].at
		haveCoverage = false
		for i := len(telemetry.wal) - 2; i >= 0; i-- {
			if telemetry.wal[i].lsn <= receivedLSN {
				firstMissing = telemetry.wal[i+1].at
				haveCoverage = true
				break
			}
		}
		lag += head.at.Sub(firstMissing)
	}
	lagSec = int64((lag + time.Second - 1) / time.Second)
	// During startup the first paired sample can be slightly ahead of the
	// standby, before there is older coverage on record. Require coverage
	// before promotion and pause a healthy primary only for measured lag.
	if (haveCoverage || in.healthyPrimary) && lagSec <= int64(in.maxLagSec) {
		return lagSec, lagBytes, "", "", true
	}
	return lagSec, lagBytes, "failover_lag_exceeded",
		fmt.Sprintf("%s could not confirm receiving %s's committed writes within %d s.", t.standbyName, t.primaryName, in.maxLagSec), false
}

func (h *Handler) evaluateFailoverTarget(ctx context.Context, t *armedFailoverTarget, recentChanges []recentChangeInfo, openAlerts map[string]store.Alert) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	policy := t.service.GetDatabaseFailover()
	gen := t.replica.GetFailoverGeneration()
	isSync := policy.GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC && t.replica.GetSynchronous()
	waitSec := policy.GetWaitSeconds()
	if waitSec < minFailoverWaitSeconds {
		waitSec = defaultFailoverWaitSeconds
	}
	maxLagSec := policy.GetMaxLagSeconds()
	if maxLagSec < minFailoverMaxLagSeconds {
		maxLagSec = defaultFailoverMaxLagSeconds
	}
	monoNow := h.failover.nowMono()

	// 1. Wait while an automatic promotion for this generation is still applying.
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	promoting := st.promoting && (st.promotingGen == 0 || st.promotingGen == t.replica.GetFailoverGeneration())
	h.failover.mu.Unlock()
	if promoting {
		return
	}

	// 2. M1 restore generation-mismatch check: suspend and alert if a database
	// server moved ahead of this restored backup (M7 names blocking server).
	if _, mismatch, blockingID := h.checkFailoverGenerationAgreement(dbID, t.primaryID, t.standbyID, t.replica, t.storedState); mismatch {
		blockingID = cmp.Or(blockingID, t.standbyID)
		blockingName := t.standbyName
		if blockingID == t.primaryID {
			blockingName = t.primaryName
		} else if blockingID != t.standbyID {
			blockingName = h.replicaServerName(ctx, blockingID)
		}
		msg := fmt.Sprintf("%s already moved ahead of this backup for %s, so automatic failover is suspended until desired state matches the surviving primary.", blockingName, svcName)
		h.setFailoverPause(dbID, "failover_restore_mismatch", msg, "", blockingID, blockingName)
		h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing:      "failover-mismatch:" + dbID,
			variant:    "failover_restore_mismatch",
			severity:   spec.AlertRule_SEVERITY_CRITICAL,
			dbID:       dbID,
			svcName:    svcName,
			serverID:   blockingID,
			serverName: blockingName,
			title:      fmt.Sprintf("Automatic failover for %s is suspended after a control-plane restore", svcName),
			detail:     msg,
			where:      t.primaryName,
		})
		return
	}
	h.resolveFailoverAlert(ctx, openAlerts, "failover-mismatch:"+dbID)

	// 3. Agent downgrade / unsupported kernel check (including S7 sync capability downgrade).
	for _, pair := range [][2]string{{t.primaryID, t.primaryName}, {t.standbyID, t.standbyName}} {
		if !h.replicaOnline(pair[0]) {
			continue
		}
		err := h.checkFailoverAgent(pair[0], pair[1], t.replica.GetEngine())
		syncMissing := false
		if err == nil && isSync {
			err = h.checkFailoverSyncAgent(pair[0], pair[1])
			syncMissing = err != nil
		}
		if err != nil {
			code := reasonCodeOf(err)
			if code == "failover_agent_outdated" || code == "failover_kernel_unsupported" {
				h.setFailoverPause(dbID, code, err.Error(), "", pair[0], pair[1])
				title := fmt.Sprintf("%s cannot enforce failover write leases for %s", pair[1], svcName)
				detail := fmt.Sprintf("%s Automatic failover is paused so Dockwell cannot promote against an unleased primary. Upgrade the agent on %s.", err.Error(), pair[1])
				if syncMissing {
					title = fmt.Sprintf("%s cannot run synchronous failover for %s", pair[1], svcName)
					detail = fmt.Sprintf("%s Automatic failover is paused until %s's agent is updated.", err.Error(), pair[1])
				}
				h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
					thing:      "failover-downgraded:" + dbID + ":" + pair[0],
					variant:    "failover_agent_downgraded",
					severity:   spec.AlertRule_SEVERITY_CRITICAL,
					dbID:       dbID,
					svcName:    svcName,
					serverID:   pair[0],
					serverName: pair[1],
					title:      title,
					detail:     detail,
				})
				return
			}
		} else {
			h.resolveFailoverAlert(ctx, openAlerts, "failover-downgraded:"+dbID+":"+pair[0])
		}
	}

	// 4. Warn (do not block) if the private network tunnel between P and R fell back onto C as relay.
	if err := h.checkFailoverMesh(ctx, t.primaryID, t.standbyID, h.controlServerID()); err != nil && reasonCodeOf(err) == "failover_relayed_through_control" {
		h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing:      "failover-relay:" + dbID,
			variant:    "failover_relayed_through_control",
			severity:   spec.AlertRule_SEVERITY_WARNING,
			dbID:       dbID,
			svcName:    svcName,
			serverID:   t.primaryID,
			serverName: t.primaryName,
			where:      t.standbyName,
			title:      fmt.Sprintf("%s and %s are relayed through the control server", t.primaryName, t.standbyName),
			detail:     fmt.Sprintf("The private network path between %s and %s currently relays through the control server, so a control-server outage could break peer lease renewal for %s. Restore a direct private network path on Servers.", t.primaryName, t.standbyName, svcName),
		})
	} else {
		h.resolveFailoverAlert(ctx, openAlerts, "failover-relay:"+dbID)
	}

	// 5. Startup hold: max(D, 60 s) after control server start.
	if err := h.restorePrimaryEvidence(ctx, t); err != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "could not read database failover evidence", "database", dbID, "error", err)
		}
		return
	}
	if h.failover.startupHoldRemaining(monoNow, waitSec) > 0 {
		h.setFailoverPause(dbID, "failover_startup_hold", "Waiting for servers to reconnect after the control server started.", "", "", "")
		return
	}

	// 6. Desired run state STOPPED or PAUSED never triggers automatic failover.
	intent := resource.RunIntent(t.service)
	if intent == spec.DesiredRunState_DESIRED_RUN_STATE_STOPPED || intent == spec.DesiredRunState_DESIRED_RUN_STATE_PAUSED {
		h.setFailoverPause(dbID, "failover_desired_stopped", fmt.Sprintf("Paused while %s is intentionally stopped.", svcName), "", "", "")
		return
	}

	// 6b. S2 & S3: evaluate synchronous write stalls from the primary's view
	// BEFORE primary cordon / primary maintenance returns so a cordoned primary
	// never hides a live stall, while suppressing alerts during planned
	// maintenance on the standby's server plus a 60 s grace window.
	if h.evaluateSyncStall(ctx, t, isSync, gen, recentChanges, openAlerts, monoNow) {
		return
	}

	// 7. Cordoned primary server suppresses automatic failover.
	if t.cordoned {
		h.setFailoverPause(dbID, "failover_primary_cordoned", fmt.Sprintf("Paused while %s is cordoned.", t.primaryName), "", t.primaryID, t.primaryName)
		return
	}

	// 8. Applying maintenance, post-reboot/upgrade grace, failed reboot, or active DB change.
	if pause := h.checkFailoverMaintenanceSuppression(t, recentChanges, monoNow); pause != nil {
		h.setFailoverPause(dbID, pause.code, pause.message, pause.changeID, pause.serverID, pause.serverName)
		if pause.code == "failover_reboot_failed" {
			h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
				thing:      "failover-reboot-failed:" + dbID,
				variant:    "failover_reboot_failed",
				severity:   spec.AlertRule_SEVERITY_CRITICAL,
				dbID:       dbID,
				svcName:    svcName,
				serverID:   t.primaryID,
				serverName: t.primaryName,
				where:      t.standbyName,
				changeID:   pause.changeID,
				title:      fmt.Sprintf("Automatic failover for %s paused after a failed reboot on %s", svcName, t.primaryName),
				detail:     fmt.Sprintf("%s did not return from its planned reboot. Automatic failover stays paused so it does not fire during recovery. Recover %s or review Promote replica on %s.", t.primaryName, t.primaryName, t.standbyName),
			})
		}
		return
	}

	// 9. Read live lease, WAL telemetry, and witness state under mutex.
	pOnline := h.replicaOnline(t.primaryID)
	rOnline := h.replicaOnline(t.standbyID)
	corroborateAfter := h.failover.corroborateDur()

	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
	lastGrantAt := st.lastGrantAt
	lastGrantGen := st.lastGrantGen
	recovered := st.recoveredEvidence
	recoveredSyncFlush := st.recoveredSyncFlushLSN
	missingPrimaryEvidence := recovered == nil && st.evidenceLoaded && lastGrantAt.IsZero()
	primaryStopPendingAt := st.primaryStopPendingAt
	peerStopPendingAt := st.peerStopPendingAt
	lastWitness := proto.CloneOf(st.lastWitness)
	lastWitnessAt := st.lastWitnessAt
	lastWitnessServer := st.lastWitnessServer
	hasStreaming := st.hasStreamingSample
	lastStreamingAt := st.lastStreamingAt
	cachedReceivedLSN := st.lastReceivedLSN
	engineLag := st.engineLag.snapshot()
	syncConfirmedSince := st.syncConfirmedSince
	lastSyncConfirmedAt := st.lastSyncConfirmedAt
	cancelled := st.cancelledOutage || (!t.storedState.CancelledOutageAt.IsZero() && t.storedState.CancelledPrimaryServer == t.primaryID)
	heldBack := st.heldBackOutage

	cHealthy := pOnline && !lastGrantAt.IsZero() && lastGrantGen == gen && monoNow.Sub(lastGrantAt) < corroborateAfter
	if cHealthy {
		st.primarySilentSince = time.Time{}
		st.countdownStartedAt = time.Time{}
		st.countdownDeadline = time.Time{}
		st.countdownWallEnd = time.Time{}
		st.vetoedForPromotion = false
		st.cancelledOutage = false
		st.heldBackOutage = false
		h.failover.mu.Unlock()
		if !t.storedState.CancelledOutageAt.IsZero() {
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				return tx.ClearDatabaseFailoverCancelled(ctx, dbID, h.now())
			})
		}
		h.resolveFailoverAlert(ctx, openAlerts, "failover-held:"+dbID)
		h.resolveFailoverAlert(ctx, openAlerts, "failover-reboot-failed:"+dbID)
		if !primaryStopPendingAt.IsZero() {
			h.reportPrimaryStopPending(ctx, t, primaryStopPendingAt, monoNow, openAlerts)
			return
		}
		h.resolveFailoverAlert(ctx, openAlerts, "failover-stop-pending:"+dbID)

		if isSync {
			h.clearFailoverPause(dbID)
			return
		}

		statusAt := witnessStatusAt(lastWitness, lastWitnessAt)
		postgres := t.replica.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED
		currentWitness := rOnline && lastWitnessServer == t.standbyID && lastWitness.GetGeneration() == gen
		if currentWitness && lastWitness.GetInRecovery() && lastWitness.GetReplicationState() == "streaming" {
			// Replay delay adds recovery time even if the WAL is safely received.
			if postgres && monoNow.Sub(witnessStatusAtForFailover(lastWitness, lastWitnessAt, t.replica.GetEngine())) <= failoverWitnessFreshWindow &&
				lastWitness.GetLagSeconds() > int64(maxLagSec) {
				h.setFailoverPause(dbID, "failover_replay_lag",
					fmt.Sprintf("%s is taking longer than %d s to apply received writes.", t.standbyName, maxLagSec), "", t.standbyID, t.standbyName)
				return
			}
			if paired := engineLag.through(statusAt); !paired.at.IsZero() && monoNow.Sub(statusAt) <= failoverWitnessFreshWindow {
				_, _, code, reason, ok := evaluateAsyncFailoverLag(t, committedLagInput{maxLagSec: maxLagSec, lastAliveAt: statusAt, healthyPrimary: true}, paired,
					lastWitness.ReceivedGtids, lastWitness.GetReceivedLsn(), lastWitness.GetCacheReplId())
				if !ok {
					h.setFailoverPause(dbID, code, reason, "", t.standbyID, t.standbyName)
					return
				}
			}
		}
		if postgres && currentWitness && hasUndatedStandbyStatus(lastWitness) {
			h.setFailoverPause(dbID, "failover_lag_unknown",
				fmt.Sprintf("Dockwell could not confirm replication lag to %s.", t.standbyName), "", t.standbyID, t.standbyName)
			return
		}
		h.clearFailoverPause(dbID)
		return
	}

	// Primary is disconnected or stopped renewing with C; clear any healthy-primary sync stall timer.
	st.syncStandbyDisconnectedSince = time.Time{}
	st.syncStalled = false
	if st.primarySilentSince.IsZero() {
		st.primarySilentSince = monoNow
	}
	primarySilentSince := st.primarySilentSince
	h.failover.mu.Unlock()

	// If operator explicitly cancelled failover for this outage, keep paused until P returns.
	if cancelled {
		h.setFailoverPause(dbID, "failover_cancelled",
			fmt.Sprintf("Failover cancelled for this outage on %s. Failover resumes automatically once %s reconnects.", t.primaryName, t.primaryName),
			"", t.primaryID, t.primaryName)
		return
	}

	cSilentFor := monoNow.Sub(primarySilentSince)
	if !lastGrantAt.IsZero() && lastGrantGen == gen {
		cSilentFor = monoNow.Sub(lastGrantAt)
	}
	if cSilentFor < corroborateAfter {
		// Wait until at least 10 s (two missed renewals) before corroborating.
		return
	}

	// 10. Witness corroboration from R.
	witnessFresh := rOnline && lastWitness != nil && lastWitnessServer == t.standbyID && monoNow.Sub(lastWitnessAt) <= failoverWitnessFreshWindow
	if recovered != nil || t.replica.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		witnessFresh = witnessFresh && lastWitness.GetGeneration() == gen
	}
	if !witnessFresh {
		h.setFailoverPause(dbID, "failover_standby_offline",
			fmt.Sprintf("Standby %s is unreachable, so automatic failover cannot corroborate the outage.", t.standbyName),
			"", t.standbyID, t.standbyName)
		return
	}

	rGrantAgeMs := lastWitness.GetLastGrantAgeMs()
	rUptimeMs := lastWitness.GetAgentUptimeMs()

	// C-P broken alone: R still sees P renewing its peer write lease over WireGuard.
	if rGrantAgeMs >= 0 && rGrantAgeMs < corroborateAfter.Milliseconds() {
		if lastWitness.GetPrimaryStopPending() && !peerStopPendingAt.IsZero() {
			h.reportPrimaryStopPending(ctx, t, peerStopPendingAt, monoNow, openAlerts)
			return
		}
		h.resolveFailoverAlert(ctx, openAlerts, "failover-stop-pending:"+dbID)
		h.setFailoverPause(dbID, "failover_primary_renewing_via_standby",
			fmt.Sprintf("%s is unreachable from the control server but is still renewing its write lease with %s.", t.primaryName, t.standbyName),
			"", t.primaryID, t.primaryName)
		return
	}

	// R must either have observed >= 10 s since its last grant to P, or have been up >= 10 s with no grant.
	rSilentConfirmed := (rGrantAgeMs >= corroborateAfter.Milliseconds()) || (rGrantAgeMs < 0 && rUptimeMs >= corroborateAfter.Milliseconds())
	if !rSilentConfirmed {
		return
	}

	// H3: if R is still actively streaming WAL from P before the 30 s lease window
	// expires, OR if R restarted (rGrantAgeMs < 0) while still streaming from P,
	// P is alive and sending WAL; never start a countdown or veto a live primary.
	repState := lastWitness.GetReplicationState()
	if repState == "streaming" && (rGrantAgeMs < 0 || rGrantAgeMs < failoverLeaseWindow.Milliseconds()) {
		h.setFailoverPause(dbID, "failover_primary_renewing_via_standby",
			fmt.Sprintf("%s is unreachable from the control server but %s is still streaming from it.", t.primaryName, t.standbyName),
			"", t.primaryID, t.primaryName)
		return
	}

	// Compute the latest instant P was confirmed alive on either C or R.
	lastLeaseGrant := time.Time{}
	if !lastGrantAt.IsZero() && lastGrantGen == gen {
		lastLeaseGrant = lastGrantAt
	}
	if rGrantAgeMs >= 0 {
		rGrantAt := lastWitnessAt.Add(-time.Duration(rGrantAgeMs) * time.Millisecond)
		if lastLeaseGrant.IsZero() || rGrantAt.After(lastLeaseGrant) {
			lastLeaseGrant = rGrantAt
		}
	}
	lastAliveAt := lastLeaseGrant
	if lastLeaseGrant.IsZero() {
		lastLeaseGrant = primarySilentSince
	}

	statusAt := witnessStatusAtForFailover(lastWitness, lastWitnessAt, t.replica.GetEngine())
	if statusAt.IsZero() || statusAt.Before(primarySilentSince) || statusAt.Before(lastAliveAt) {
		if monoNow.Sub(primarySilentSince) >= database.FailoverWitnessStatusDeadline {
			h.holdBackFailover(ctx, t, heldBack, "failover_standby_unhealthy",
				fmt.Sprintf("Dockwell could not confirm that replication is ready on %s.", t.standbyName), 0, 0, openAlerts)
		} else {
			h.setFailoverPause(dbID, "failover_standby_status_wait", fmt.Sprintf("Waiting for a replication update from %s.", t.standbyName), "", t.standbyID, t.standbyName)
		}
		return
	}

	// H1: once P goes silent, R's walreceiver dropping turns its state into
	// "broken" (or "catching_up" on a newly started standby). That is the normal
	// outage path, not an unhealthy standby; only stopped, target_fenced, or
	// not-in-recovery are unhealthy here (pre-outage health is checked below).
	if !lastWitness.GetInRecovery() || repState == "stopped" || repState == "target_fenced" {
		reason := fmt.Sprintf("Standby %s is not healthy in recovery (%s).", t.standbyName, cmp.Or(repState, "unknown"))
		h.holdBackFailover(ctx, t, heldBack, "failover_standby_unhealthy", reason, 0, 0, openAlerts)
		return
	}

	if missingPrimaryEvidence || (recovered != nil && *recovered != t.evidenceKey()) {
		h.holdBackFailover(ctx, t, heldBack, "failover_lag_unknown",
			t.primaryName+"'s last replication sample is missing or too old to bound write loss.", 0, 0, openAlerts)
		return
	}

	// 11. S1: enforce H1 pre-outage streaming confirmation in BOTH async and sync
	// modes. Skip the H2 lag bound ONLY when PostgreSQL itself freshly and
	// continuously confirmed this standby as synchronous from before the outage;
	// otherwise apply async rules including the lag bound.
	receivedLSN := cmp.Or(lastWitness.GetReceivedLsn(), cachedReceivedLSN)
	lagInput := committedLagInput{maxLagSec: maxLagSec, lastGrantAt: lastGrantAt, lastAliveAt: lastAliveAt}
	if recovered != nil {
		isSync = isSync && recoveredSyncCovers(recoveredSyncFlush, receivedLSN)
		lagInput = lagInput.throughRecoveredGrants(h.failover.startedAt, lastWitnessAt, rGrantAgeMs, rUptimeMs)
	}
	syncConfirmed := isConfirmedSynchronous(isSync, syncConfirmedSince, lastSyncConfirmedAt, lagInput.lastGrantAt, lagInput.lastAliveAt)
	if stoppedAgo, streamCode, streamReason, streamOK := evaluateStreamingConfirmation(
		t.primaryName, t.standbyName, hasStreaming, lastStreamingAt, lagInput,
	); !streamOK {
		if isSync && !syncConfirmed {
			streamReason = fmt.Sprintf("%s was not yet the confirmed synchronous standby. %s", t.standbyName, streamReason)
		}
		h.holdBackFailover(ctx, t, heldBack, streamCode, streamReason, stoppedAgo, 0, openAlerts)
		return
	}
	if !syncConfirmed {
		if recovered != nil && engineLag.timedCoverage(t.replica.GetEngine(), receivedLSN, lastWitness.ReceivedGtids, lastWitness.GetCacheReplId()).IsZero() {
			h.holdBackFailover(ctx, t, heldBack, "failover_lag_unknown",
				fmt.Sprintf("Dockwell could not tell when %s last received the primary's writes.", t.standbyName), 0, 0, openAlerts)
			return
		}
		lagSec, lagBytes, lagCode, lagReason, lagOK := evaluateAsyncFailoverLag(t,
			lagInput,
			engineLag, lastWitness.ReceivedGtids, receivedLSN, lastWitness.GetCacheReplId())
		if !lagOK {
			if isSync {
				lagReason = fmt.Sprintf("%s was not yet the confirmed synchronous standby. %s", t.standbyName, lagReason)
			}
			h.holdBackFailover(ctx, t, heldBack, lagCode, lagReason, lagSec, lagBytes, openAlerts)
			return
		}
	}

	// 12. Start or advance the live countdown.
	waitDur := time.Duration(waitSec) * time.Second
	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
	if isFailoverRetry(st.pauseReasonCode) && monoNow.Before(st.countdownDeadline) {
		h.failover.mu.Unlock()
		return
	}
	st.pauseReasonCode = ""
	st.pauseReason = ""
	st.blockingChangeID = ""
	st.blockingServerID = ""
	st.blockingServerName = ""
	if st.countdownStartedAt.IsZero() {
		deadline := lastLeaseGrant.Add(waitDur)
		st.countdownStartedAt = monoNow
		st.countdownDeadline = deadline
	}
	deadline := st.countdownDeadline
	if monoNow.Before(deadline) {
		st.countdownWallEnd = h.now().Add(deadline.Sub(monoNow))
		h.failover.mu.Unlock()
		return
	}
	h.failover.mu.Unlock()

	// 13. Countdown elapsed: run all pre-veto checks, then veto, verify barrier, and promote.
	h.executeAutomaticPromotion(ctx, t, gen, maxLagSec, lastAliveAt, lastWitness, lastWitnessAt, openAlerts)
}

type maintenancePause struct {
	code       string
	message    string
	changeID   string
	serverID   string
	serverName string
}

// evaluateSyncStall evaluates PostgreSQL synchronous write stalls from the
// primary's view (S2) before primary cordon/maintenance returns (S3), holding
// the alert during planned maintenance on the standby's server plus a 60 s
// post-maintenance grace window. It returns true if a stall is actively open
// and owns the database's degraded state.
func (h *Handler) evaluateSyncStall(
	ctx context.Context,
	t *armedFailoverTarget,
	isSync bool,
	gen uint64,
	recent []recentChangeInfo,
	openAlerts map[string]store.Alert,
	monoNow time.Time,
) bool {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	if !isSync {
		h.failover.mu.Lock()
		if st := h.failover.dbs[dbID]; st != nil {
			st.syncStandbyDisconnectedSince = time.Time{}
			st.syncStalled = false
		}
		h.failover.mu.Unlock()
		h.resolveFailoverAlert(ctx, openAlerts, "failover-sync-stalled:"+dbID)
		return false
	}

	pOnline := h.replicaOnline(t.primaryID)
	rOnline := h.replicaOnline(t.standbyID)
	corroborateAfter := h.failover.corroborateDur()
	standbyMaintHeld := h.checkStandbyMaintenanceSuppression(t, recent, monoNow)

	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	lastGrantAt := st.lastGrantAt
	lastGrantGen := st.lastGrantGen
	cHealthy := pOnline && !lastGrantAt.IsZero() && lastGrantGen == gen && monoNow.Sub(lastGrantAt) < corroborateAfter
	if !cHealthy {
		st.syncStandbyDisconnectedSince = time.Time{}
		st.syncStalled = false
		h.failover.mu.Unlock()
		return false
	}

	primaryWALAt := st.lastPrimaryWALAt
	replicaFlushLSN := st.lastReplicaFlushLSN
	primarySyncState := st.lastPrimarySyncState
	primaryReplicaState := st.lastPrimaryReplicaState
	primaryLiveSyncNames := st.lastPrimaryLiveSyncNames
	primarySyncSampled := st.lastPrimarySyncSampled
	lastWitness := proto.CloneOf(st.lastWitness)
	lastWitnessAt := st.lastWitnessAt
	lastWitnessServer := st.lastWitnessServer

	var standbySyncMissing bool
	primaryWALFresh := !primaryWALAt.IsZero() && monoNow.Sub(primaryWALAt) <= failoverWALSampleStaleWindow
	if primaryWALFresh {
		// T1: decide stall from the standby being absent from pg_stat_replication,
		// not streaming, or not sync. Normal SyncRep waiters on a busy healthy
		// synchronous database never trigger a stall alert alone.
		switch {
		case primarySyncSampled:
			if database.IsDockwellSyncStandby(primaryLiveSyncNames, t.replica.GetSlot()) {
				standbySyncMissing = primaryReplicaState != "streaming" || primarySyncState != "sync" || replicaFlushLSN == ""
			}
		case primarySyncState != "" || primaryReplicaState != "" || primaryLiveSyncNames != "":
			standbySyncMissing = primaryReplicaState != "streaming" || primarySyncState != "sync" || replicaFlushLSN == ""
		default:
			standbySyncMissing = replicaFlushLSN == ""
		}
	} else {
		// Primary WAL sample is stale or absent; fall back to standby witness.
		standbyStreaming := rOnline && lastWitness != nil && lastWitnessServer == t.standbyID &&
			monoNow.Sub(lastWitnessAt) <= failoverWitnessFreshWindow &&
			lastWitness.GetInRecovery() && lastWitness.GetReplicationState() == "streaming"
		standbySyncMissing = !standbyStreaming
	}

	var syncStalledNow bool
	if standbySyncMissing {
		if st.syncStandbyDisconnectedSince.IsZero() {
			st.syncStandbyDisconnectedSince = monoNow
		}
		if !standbyMaintHeld && monoNow.Sub(st.syncStandbyDisconnectedSince) >= h.failover.syncStallDur() {
			st.syncStalled = true
			syncStalledNow = true
		} else if standbyMaintHeld {
			st.syncStalled = false
		}
	} else {
		st.syncStandbyDisconnectedSince = time.Time{}
		st.syncStalled = false
	}
	wasStallPause := st.pauseReasonCode == "failover_sync_stalled"
	h.failover.mu.Unlock()

	if syncStalledNow {
		msg := t.standbyName + " disconnected"
		h.setFailoverPause(dbID, "failover_sync_stalled", msg, "", t.standbyID, t.standbyName)
		h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing:      "failover-sync-stalled:" + dbID,
			variant:    "failover_sync_stalled",
			severity:   spec.AlertRule_SEVERITY_CRITICAL,
			dbID:       dbID,
			svcName:    svcName,
			serverID:   t.standbyID,
			serverName: t.standbyName,
			where:      t.primaryName,
			title:      fmt.Sprintf("Writes on %s are waiting on synchronous standby %s", svcName, t.standbyName),
			detail:     fmt.Sprintf("%s has been away for 30 s, so writes on %s wait.", t.standbyName, svcName),
		})
		return true
	}
	h.resolveFailoverAlert(ctx, openAlerts, "failover-sync-stalled:"+dbID)
	if wasStallPause {
		h.clearFailoverPause(dbID)
	}
	return false
}

func (h *Handler) primaryReportsLeftoverLiveSync(dbID, primaryID, slot string) bool {
	if dbID == "" || primaryID == "" {
		return false
	}
	var hasAdoptedState bool
	if h.failover != nil {
		h.failover.mu.Lock()
		st := h.failover.dbs[dbID]
		if st != nil {
			if database.IsDockwellSyncStandby(st.lastPrimaryLiveSyncNames, slot) {
				h.failover.mu.Unlock()
				return true
			}
			if ag, seen := st.agentStates[primaryID]; seen {
				hasAdoptedState = true
				if ag != nil && database.IsDockwellSyncStandby(ag.GetLiveSyncStandbyNames(), slot) {
					h.failover.mu.Unlock()
					return true
				}
			}
		}
		h.failover.mu.Unlock()
	}
	if !hasAdoptedState && h.agents != nil {
		if sess, ok := h.agents.Session(primaryID); ok {
			for _, ag := range sess.DatabaseFailoverStates() {
				if ag.GetDatabaseId() == dbID && database.IsDockwellSyncStandby(ag.GetLiveSyncStandbyNames(), slot) {
					return true
				}
			}
		}
	}
	return false
}

func (h *Handler) primaryHasLeftoverLiveSync(dbID, primaryID, slot string) bool {
	if !h.replicaOnline(primaryID) || !h.primaryHasSyncCapability(primaryID) {
		return false
	}
	return h.primaryReportsLeftoverLiveSync(dbID, primaryID, slot)
}

// evaluateLeftoverSyncStall monitors a disarmed PostgreSQL primary that still
// reports a live Dockwell synchronous_standby_names setting (for example after
// a Turn off fallback against an older agent, or when an automatic clear failed)
// and raises the critical stall alert with Resume writes without standby if the
// standby stays absent for 30 s (ADR 0137 Slice 2, T2).
func (h *Handler) evaluateLeftoverSyncStall(
	ctx context.Context,
	lt *leftoverSyncTarget,
	recent []recentChangeInfo,
	openAlerts map[string]store.Alert,
	monoNow time.Time,
) {
	if lt == nil || !h.replicaOnline(lt.primaryID) {
		return
	}
	targetView := &armedFailoverTarget{
		scope:       lt.scope,
		replicaRow:  lt.replicaRow,
		replica:     lt.replica,
		primaryID:   lt.primaryID,
		primaryName: lt.primaryName,
		standbyID:   lt.standbyID,
		standbyName: lt.standbyName,
	}
	standbyMaintHeld := h.checkStandbyMaintenanceSuppression(targetView, recent, monoNow)
	rOnline := h.replicaOnline(lt.standbyID)

	h.failover.mu.Lock()
	st := h.failover.dbLocked(lt.dbID)
	primaryWALAt := st.lastPrimaryWALAt
	replicaFlushLSN := st.lastReplicaFlushLSN
	primarySyncState := st.lastPrimarySyncState
	primaryReplicaState := st.lastPrimaryReplicaState
	primarySyncSampled := st.lastPrimarySyncSampled
	lastWitness := proto.CloneOf(st.lastWitness)
	lastWitnessAt := st.lastWitnessAt
	lastWitnessServer := st.lastWitnessServer
	lastLeftoverProbeAt := st.lastLeftoverProbeAt
	lastLeftoverStandbyOK := st.lastLeftoverStandbyOK
	h.failover.mu.Unlock()

	var standbySyncMissing bool
	if !rOnline {
		// On a disarmed database, neither primary nor standby sends periodic
		// lease or witness traffic. If the standby server is offline, do not
		// trust a stale pre-disarm WAL sample; treat the standby as missing
		// immediately so the 30 s stall timer starts right away (T2).
		standbySyncMissing = true
	} else {
		primaryWALFresh := !primaryWALAt.IsZero() && monoNow.Sub(primaryWALAt) <= failoverWALSampleStaleWindow
		witnessFresh := lastWitness != nil && lastWitnessServer == lt.standbyID &&
			monoNow.Sub(lastWitnessAt) <= failoverWitnessFreshWindow
		switch {
		case primaryWALFresh && primarySyncSampled:
			standbySyncMissing = primaryReplicaState != "streaming" || primarySyncState != "sync" || replicaFlushLSN == ""
		case primaryWALFresh:
			standbySyncMissing = replicaFlushLSN == ""
		case witnessFresh:
			standbySyncMissing = !lastWitness.GetInRecovery() || lastWitness.GetReplicationState() != "streaming"
		default:
			standbyOK := lastLeftoverStandbyOK
			if lastLeftoverProbeAt.IsZero() || monoNow.Sub(lastLeftoverProbeAt) >= time.Duration(failoverReportingIntervalSec)*time.Second {
				res, err := h.replicaCall(ctx, lt.standbyID, lt.scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, lt.replica, "")
				standbyOK = err == nil && res != nil && res.GetInRecovery() && res.GetState() == "streaming"
				h.failover.mu.Lock()
				st = h.failover.dbLocked(lt.dbID)
				st.lastLeftoverProbeAt = monoNow
				st.lastLeftoverStandbyOK = standbyOK
				h.failover.mu.Unlock()
			}
			standbySyncMissing = !standbyOK
		}
	}

	h.failover.mu.Lock()
	st = h.failover.dbLocked(lt.dbID)
	var syncStalledNow bool
	if standbySyncMissing {
		if st.syncStandbyDisconnectedSince.IsZero() {
			st.syncStandbyDisconnectedSince = monoNow
		}
		if !standbyMaintHeld && monoNow.Sub(st.syncStandbyDisconnectedSince) >= h.failover.syncStallDur() {
			st.syncStalled = true
			syncStalledNow = true
		} else if standbyMaintHeld {
			st.syncStalled = false
		}
	} else {
		st.syncStandbyDisconnectedSince = time.Time{}
		st.syncStalled = false
	}
	wasStallPause := st.pauseReasonCode == "failover_sync_stalled"
	h.failover.mu.Unlock()

	if syncStalledNow {
		msg := lt.standbyName + " disconnected"
		h.setFailoverPause(lt.dbID, "failover_sync_stalled", msg, "", lt.standbyID, lt.standbyName)
		h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing:      "failover-sync-stalled:" + lt.dbID,
			variant:    "failover_sync_stalled",
			severity:   spec.AlertRule_SEVERITY_CRITICAL,
			dbID:       lt.dbID,
			svcName:    lt.svcName,
			serverID:   lt.standbyID,
			serverName: lt.standbyName,
			where:      lt.primaryName,
			title:      fmt.Sprintf("Writes on %s are waiting on synchronous standby %s", lt.svcName, lt.standbyName),
			detail:     fmt.Sprintf("%s has been away for 30 s, so writes on %s wait.", lt.standbyName, lt.svcName),
		})
		return
	}
	h.resolveFailoverAlert(ctx, openAlerts, "failover-sync-stalled:"+lt.dbID)
	if wasStallPause {
		h.clearFailoverPause(lt.dbID)
	}
}

func (h *Handler) clearLeftoverPrimarySync(ctx context.Context, item *leftoverSyncPrimary) {
	if item == nil || item.replica == nil || !h.replicaOnline(item.server) || !h.primaryHasSyncCapability(item.server) {
		return
	}
	if _, err := h.failoverSetSyncCall(ctx, item.server, item.scope, item.replica, false); err != nil {
		if !errors.Is(err, agentapi.ErrOlderAgent) && h.logger != nil {
			h.logger.WarnContext(ctx, "can't clear leftover primary synchronous setting", slog.String("database", item.replica.GetService()), slog.String("error", err.Error()))
		}
		return
	}
	if h.failover != nil {
		h.failover.mu.Lock()
		if st := h.failover.dbs[item.dbID]; st != nil {
			st.lastPrimaryLiveSyncNames = ""
			st.lastLeftoverProbeAt = time.Time{}
			st.lastLeftoverStandbyOK = false
			if ag := st.agentStates[item.server]; ag != nil {
				ag.LiveSyncStandbyNames = ""
			}
		}
		h.failover.mu.Unlock()
	}
}

// checkStandbyMaintenanceSuppression reports whether a planned Reboot,
// InstallUpdates, AgentUpgrade, or active database/replica change holds the
// standby's server (or is within the 60 s post-maintenance grace window; S3).
func (h *Handler) checkStandbyMaintenanceSuppression(t *armedFailoverTarget, recent []recentChangeInfo, monoNow time.Time) bool {
	grace := h.failover.maintGraceDur()
	now := h.now()
	for i := range recent {
		info := &recent[i]
		ch := info.change
		touchesStandby := slices.Contains(info.servers, t.standbyID)
		isMaint := ch.Fleet == store.FleetReboot || ch.Fleet == store.FleetInstallUpdates || ch.Fleet == store.FleetAgentUpgrade || ch.Fleet == store.FleetDockerUpgrade
		if ch.State == store.ChangeApplying {
			if touchesStandby && isMaint {
				h.failover.mu.Lock()
				h.failover.maintGraceUntil[t.standbyID] = monoNow.Add(grace)
				h.failover.mu.Unlock()
				return true
			}
			for j := range info.items {
				item := &info.items[j]
				if (item.Kind == "service" && item.Scope == t.scope && item.Name == t.replica.GetService()) ||
					(item.Kind == string(pgreplica.Kind) && item.Scope == t.scope && item.Name == t.replicaRow.Name) {
					return true
				}
			}
			continue
		}
		if touchesStandby && isMaint && ch.State == store.ChangeApplied && !ch.AppliedAt.IsZero() && now.Sub(ch.AppliedAt) < grace {
			return true
		}
	}
	h.failover.mu.Lock()
	graceUntil := h.failover.maintGraceUntil[t.standbyID]
	h.failover.mu.Unlock()
	return !graceUntil.IsZero() && monoNow.Before(graceUntil)
}

func (h *Handler) checkFailoverMaintenanceSuppression(t *armedFailoverTarget, recent []recentChangeInfo, monoNow time.Time) *maintenancePause {
	grace := h.failover.maintGraceDur()
	now := h.now()
	var latestAppliedMaint time.Time
	var latestFailedReboot *store.Change

	for i := range recent {
		info := &recent[i]
		ch := info.change
		touchesPrimary := slices.Contains(info.servers, t.primaryID)
		isMaint := ch.Fleet == store.FleetReboot || ch.Fleet == store.FleetInstallUpdates || ch.Fleet == store.FleetAgentUpgrade || ch.Fleet == store.FleetDockerUpgrade

		if ch.State == store.ChangeApplying {
			if touchesPrimary && isMaint {
				h.failover.mu.Lock()
				h.failover.maintGraceUntil[t.primaryID] = monoNow.Add(grace)
				h.failover.mu.Unlock()
				what := "maintenance"
				switch ch.Fleet {
				case store.FleetReboot:
					what = "reboot"
				case store.FleetInstallUpdates:
					what = "updates"
				case store.FleetDockerUpgrade:
					what = "Docker upgrade"
				case store.FleetAgentUpgrade:
					what = "agent upgrade"
				}
				return &maintenancePause{
					code:       "failover_primary_maintenance",
					message:    fmt.Sprintf("Paused during %s on %s.", what, t.primaryName),
					changeID:   ch.ID,
					serverID:   t.primaryID,
					serverName: t.primaryName,
				}
			}
			for j := range info.items {
				item := &info.items[j]
				if (item.Kind == "service" && item.Scope == t.scope && item.Name == t.replica.GetService()) ||
					(item.Kind == string(pgreplica.Kind) && item.Scope == t.scope && item.Name == t.replicaRow.Name) ||
					(item.Kind == "server.host" && item.Scope == t.primaryID && item.Name == "host") {
					return &maintenancePause{
						code:       "failover_change_applying",
						message:    fmt.Sprintf("Paused while change %s is applying.", ch.ID),
						changeID:   ch.ID,
						serverID:   t.primaryID,
						serverName: t.primaryName,
					}
				}
			}
			continue
		}

		if touchesPrimary && isMaint && ch.State == store.ChangeApplied && !ch.AppliedAt.IsZero() {
			if ch.AppliedAt.After(latestAppliedMaint) {
				latestAppliedMaint = ch.AppliedAt
			}
			if now.Sub(ch.AppliedAt) < grace {
				return &maintenancePause{
					code:       "failover_post_maintenance_grace",
					message:    fmt.Sprintf("Waiting %d s after maintenance on %s.", int(grace.Seconds()), t.primaryName),
					changeID:   ch.ID,
					serverID:   t.primaryID,
					serverName: t.primaryName,
				}
			}
		}

		if touchesPrimary && ch.Fleet == store.FleetReboot && ch.State == store.ChangeFailed && latestFailedReboot == nil {
			copyCh := ch
			latestFailedReboot = &copyCh
		}
	}

	h.failover.mu.Lock()
	graceUntil := h.failover.maintGraceUntil[t.primaryID]
	h.failover.mu.Unlock()
	if !graceUntil.IsZero() && monoNow.Before(graceUntil) {
		return &maintenancePause{
			code:       "failover_post_maintenance_grace",
			message:    fmt.Sprintf("Waiting %d s after maintenance on %s.", int(grace.Seconds()), t.primaryName),
			serverID:   t.primaryID,
			serverName: t.primaryName,
		}
	}

	if latestFailedReboot != nil && !h.replicaOnline(t.primaryID) && latestFailedReboot.CreatedAt.After(latestAppliedMaint) {
		return &maintenancePause{
			code:       "failover_reboot_failed",
			message:    fmt.Sprintf("Paused after a failed reboot on %s. Recover %s or promote %s manually.", t.primaryName, t.primaryName, t.standbyName),
			changeID:   latestFailedReboot.ID,
			serverID:   t.primaryID,
			serverName: t.primaryName,
		}
	}
	return nil
}

func (h *Handler) reportPrimaryStopPending(ctx context.Context, t *armedFailoverTarget, since, now time.Time, openAlerts map[string]store.Alert) {
	dbID := t.replica.GetDatabaseId()
	reason := fmt.Sprintf("%s cannot confirm its old database process stopped, so writes fail and automatic failover waits. Check Docker on %s.", t.primaryName, t.primaryName)
	h.setFailoverPause(dbID, "failover_primary_stop_pending", reason, "", t.primaryID, t.primaryName)
	if now.Sub(since) >= failoverWitnessFreshWindow {
		h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
			thing: "failover-stop-pending:" + dbID, variant: "failover_primary_stop_pending", severity: spec.AlertRule_SEVERITY_CRITICAL,
			dbID: dbID, svcName: t.replica.GetService(), serverID: t.primaryID, serverName: t.primaryName,
			title: t.primaryName + " cannot confirm its database stopped", detail: reason,
		})
	}
}

func (h *Handler) holdBackFailover(ctx context.Context, t *armedFailoverTarget, alreadyHeld bool, code, reason string, lagSec, lagBytes int64, openAlerts map[string]store.Alert) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	h.setFailoverPause(dbID, code, reason, "", t.standbyID, t.standbyName)
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	st.heldBackOutage = true
	st.countdownStartedAt = time.Time{}
	st.countdownDeadline = time.Time{}
	st.countdownWallEnd = time.Time{}
	h.failover.mu.Unlock()

	if !alreadyHeld {
		now := h.now()
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID:     dbID,
				LastFailoverAt: now,
				LastFromServer: t.primaryID,
				LastFromName:   t.primaryName,
				LastToServer:   t.standbyID,
				LastToName:     t.standbyName,
				LastLagSeconds: lagSec,
				LastLagBytes:   lagBytes,
				LastOutcome:    "held_back",
				LastReason:     reason,
				UpdatedAt:      now,
			})
		})
	}

	h.openFailoverAlert(ctx, openAlerts, failoverAlertSpec{
		thing:       "failover-held:" + dbID,
		variant:     "failover_held_back",
		severity:    spec.AlertRule_SEVERITY_CRITICAL,
		dbID:        dbID,
		svcName:     svcName,
		serverID:    t.primaryID,
		serverName:  t.primaryName,
		where:       t.standbyName,
		lagSecValue: clampNonNegativeInt32(lagSec),
		title:       fmt.Sprintf("Automatic failover for %s was held back", svcName),
		detail:      fmt.Sprintf("%s is unreachable, and automatic failover to %s was held back: %s Writes are failing until %s recovers or you review Promote replica.", t.primaryName, t.standbyName, reason, t.primaryName),
	})
}

func (h *Handler) barrierRemaining(monoNow, lastCGrantAt time.Time, lastCGrantGen, gen uint64, rUptimeMs, rGrantAgeMs int64, barrier time.Duration) time.Duration {
	var needWait time.Duration
	if cUp := monoNow.Sub(h.failover.startedAt); cUp < barrier {
		needWait = max(needWait, barrier-cUp)
	}
	if !lastCGrantAt.IsZero() && lastCGrantGen == gen {
		if cAge := monoNow.Sub(lastCGrantAt); cAge < barrier {
			needWait = max(needWait, barrier-cAge)
		}
	}
	if rUp := time.Duration(rUptimeMs) * time.Millisecond; rUp < barrier {
		needWait = max(needWait, barrier-rUp)
	}
	if rGrantAgeMs >= 0 {
		if rAge := time.Duration(rGrantAgeMs) * time.Millisecond; rAge < barrier {
			needWait = max(needWait, barrier-rAge)
		}
	}
	return needWait
}

func (h *Handler) executeAutomaticPromotion(
	ctx context.Context,
	t *armedFailoverTarget,
	gen uint64,
	maxLagSec uint32,
	lastAliveAt time.Time,
	lastWitness *agentv1.DatabaseWitnessReport,
	lastWitnessAt time.Time,
	openAlerts map[string]store.Alert,
) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	isSync := t.service.GetDatabaseFailover().GetMode() == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC && t.replica.GetSynchronous()
	monoNow := h.failover.nowMono()
	barrier := h.failover.barrierDur()

	// Phase 1 (H3): pre-veto 35 s barrier check on both C and R's witness before
	// issuing any veto so a barrier wait never fences a returning primary.
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	preCGrantAt := st.lastGrantAt
	preCGrantGen := st.lastGrantGen
	recovered := st.recoveredEvidence
	recoveredSyncFlush := st.recoveredSyncFlushLSN
	hasStreaming := st.hasStreamingSample
	lastStreamingAt := st.lastStreamingAt
	engineLag := st.engineLag.snapshot()
	cachedReceivedLSN := st.lastReceivedLSN
	syncConfirmedSince := st.syncConfirmedSince
	lastSyncConfirmedAt := st.lastSyncConfirmedAt
	h.failover.mu.Unlock()

	if preWait := h.barrierRemaining(
		monoNow, preCGrantAt, preCGrantGen, gen,
		lastWitness.GetAgentUptimeMs(), lastWitness.GetLastGrantAgeMs(), barrier,
	); preWait > 0 {
		h.failover.mu.Lock()
		st = h.failover.dbLocked(dbID)
		st.countdownDeadline = monoNow.Add(preWait)
		st.countdownWallEnd = h.now().Add(preWait)
		h.failover.mu.Unlock()
		return
	}

	// Phase 2 (H3): run every check that can fail BEFORE the veto: read DB and
	// replica state, query live standby OPERATION_STATUS, re-check H2 lag bound
	// against live ReceivedLsn, build promotionEdits (including link cutover),
	// and Propose the change.
	db, err := h.replicaDatabase(ctx, dbID, "", "")
	if err != nil {
		h.holdBackFailover(ctx, t, false, "failover_failed", "Could not read database state for automatic failover.", 0, 0, openAlerts)
		return
	}
	repRow, err := h.findReplica(ctx, db, t.standbyID)
	if err != nil || repRow.spec.GetPromoted() || !repRow.spec.GetAutomaticFailover() {
		return
	}
	if recovered != nil && (repRow.row.Revision != recovered.CopyRevision || repRow.row.ChangeID != recovered.CopyChange ||
		db.revision != recovered.ServiceRevision) {
		return
	}
	state, err := h.replicaCall(ctx, t.standbyID, db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, repRow.spec, "")
	if err != nil || !state.GetInRecovery() || state.GetAddress() == "" || state.GetState() == "stopped" || state.GetState() == "target_fenced" {
		h.holdBackFailover(ctx, t, false, "failover_standby_unhealthy", fmt.Sprintf("Standby %s did not confirm it is ready in recovery.", t.standbyName), 0, 0, openAlerts)
		return
	}
	receivedLSN := state.GetReceivedLsn()
	if t.replica.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		receivedLSN = cmp.Or(receivedLSN, lastWitness.GetReceivedLsn(), cachedReceivedLSN)
	}
	if state.GetReceivedLsn() != "" {
		h.failover.mu.Lock()
		h.failover.dbLocked(dbID).lastReceivedLSN = state.GetReceivedLsn()
		h.failover.mu.Unlock()
	}
	var lagSec, lagBytes int64
	lagInput := committedLagInput{maxLagSec: maxLagSec, lastGrantAt: preCGrantAt, lastAliveAt: lastAliveAt}
	if recovered != nil {
		isSync = isSync && recoveredSyncCovers(recoveredSyncFlush, receivedLSN)
		lagInput = lagInput.throughRecoveredGrants(h.failover.startedAt, lastWitnessAt, lastWitness.GetLastGrantAgeMs(), lastWitness.GetAgentUptimeMs())
	}
	syncConfirmed := isConfirmedSynchronous(isSync, syncConfirmedSince, lastSyncConfirmedAt, lagInput.lastGrantAt, lagInput.lastAliveAt)
	sampleAt := engineLag.timedCoverage(t.replica.GetEngine(), receivedLSN, state.ReceivedGtids, state.GetCacheReplId())
	if recovered != nil && !syncConfirmed && sampleAt.IsZero() {
		h.holdBackFailover(ctx, t, false, "failover_lag_unknown",
			fmt.Sprintf("Dockwell could not tell when %s last received the primary's writes.", t.standbyName), 0, 0, openAlerts)
		return
	}
	if stoppedAgo, streamCode, streamReason, streamOK := evaluateStreamingConfirmation(
		t.primaryName, t.standbyName, hasStreaming, lastStreamingAt, lagInput,
	); !streamOK {
		if isSync && !syncConfirmed {
			streamReason = fmt.Sprintf("%s was not yet the confirmed synchronous standby. %s", t.standbyName, streamReason)
		}
		h.holdBackFailover(ctx, t, false, streamCode, streamReason, stoppedAgo, 0, openAlerts)
		return
	}
	if !syncConfirmed {
		var lagCode, lagReason string
		var lagOK bool
		lagSec, lagBytes, lagCode, lagReason, lagOK = evaluateAsyncFailoverLag(t,
			lagInput,
			engineLag, state.ReceivedGtids, receivedLSN, state.GetCacheReplId())
		if !lagOK {
			if isSync {
				lagReason = fmt.Sprintf("%s was not yet the confirmed synchronous standby. %s", t.standbyName, lagReason)
			}
			h.holdBackFailover(ctx, t, false, lagCode, lagReason, lagSec, lagBytes, openAlerts)
			return
		}
	}

	// H4: compute nextGen for the promoted replica spec without pre-bumping
	// database_failover_state. Engine.commit writes nextGen atomically with the
	// revision commit so any pre-commit failure leaves stored generation untouched.
	nextGen := max(t.storedState.Generation, gen) + 1
	next := proto.CloneOf(repRow.spec)
	next.Promoted = true
	next.PrimaryAway = true
	next.ReplicaAddress = state.GetAddress()
	next.AutomaticFailover = false
	next.Synchronous = false
	next.FailoverLeaseKey = nil
	next.FailoverGeneration = nextGen
	next.StaleConfirm = true

	edits, notes, err := h.promotionEdits(ctx, db, repRow, next, state.GetAddress())
	if err != nil {
		h.holdBackFailover(ctx, t, false, "failover_failed", err.Error(), lagSec, lagBytes, openAlerts)
		return
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: db.ref.Scope, Name: repRow.row.Name}
	edits = append([]revision.Edit{{Ref: ref, Spec: next, Base: repRow.row.Revision, Servers: []string{next.GetServer()}}}, edits...)

	cache := cacheReplicaEngine(next.GetEngine())
	var lossBoundSeconds *int64
	if !syncConfirmed && !sampleAt.IsZero() {
		controlGrant := h.failover.startedAt
		if preCGrantGen == gen && !preCGrantAt.IsZero() && (recovered == nil || preCGrantAt.After(controlGrant)) {
			controlGrant = preCGrantAt
		}
		latestGrant := latestFailoverGrant(controlGrant, lastWitnessAt, lastWitness.GetLastGrantAgeMs(), lastWitness.GetAgentUptimeMs())
		// Allow for a different reply latency when the veto confirms the peer's age.
		lossBoundSeconds = new(failoverLossBoundSeconds(sampleAt, latestGrant.Add(database.FailoverRenewTimeout)))
	}
	mode := "async"
	if cache {
		mode = "cache"
	}
	bound := ""
	if lossBoundSeconds != nil {
		bound = strconv.FormatInt(*lossBoundSeconds, 10)
	}
	dataLossNote := revision.Note{
		Reason:  "automatic_failover_data_loss",
		Ref:     db.ref,
		Names:   []string{t.primaryName, t.standbyName, strconv.FormatInt(lagSec, 10), strconv.FormatInt(lagBytes, 10), mode, bound},
		Message: fmt.Sprintf("%s Automatic failover is off until you rebuild %s as a replica.", asyncFailoverLossDetail(lossBoundSeconds), t.primaryName),
	}
	if cache {
		lagSec = -1
	}
	if syncConfirmed {
		dataLossNote = revision.Note{
			Reason:  "automatic_failover_data_loss",
			Ref:     db.ref,
			Names:   []string{t.primaryName, t.standbyName, "0", "0", "sync"},
			Message: fmt.Sprintf("Synchronous failover: zero committed writes were lost when %s stopped. Automatic failover is now turned off until you rebuild %s as a standby.", t.primaryName, t.primaryName),
		}
	}
	notes = append([]revision.Note{
		{
			Reason:  "automatic_failover_trigger",
			Ref:     ref,
			Names:   []string{t.primaryName, t.standbyName},
			Message: fmt.Sprintf("%s stopped renewing its write lease to both the control server and %s. Generation %d was durably vetoed after the 35 s lease barrier.", t.primaryName, t.standbyName, gen),
		},
		dataLossNote,
	}, notes...)

	summaryMsg := changesummary.New(changesummary.AutomaticFailover, map[string]string{
		"database": db.ref.Name,
		"from":     t.primaryName,
		"to":       t.standbyName,
	})
	summary := changesummary.English(summaryMsg)
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}

	plan, err := h.replicaEngine.Propose(ctx, revision.Proposal{
		Summary:        summary,
		SummaryMessage: summaryMsg,
		Actor:          by.Actor,
		Via:            by.Via,
		Edits:          edits,
		Notes:          notes,
		Records:        h.recordReplicaPlan(by, ref, summary),
	})
	if err != nil {
		if errors.Is(err, revision.ErrBusy) {
			changeID := revision.BlockingChangeID(err)
			if changeID == "" {
				changeID = h.replicaApplyingChange(ctx, t.replicaRow.ID)
			}
			h.pauseFailoverRetry(ctx, t, openAlerts, failoverRetryChange, changeID, 0, false)
			return
		}
		h.holdBackFailover(ctx, t, false, "failover_failed", fmt.Sprintf("Could not plan automatic failover: %v", err), lagSec, lagBytes, openAlerts)
		return
	}

	// Phase 3 (H3 + H6): atomically verify neither cancel nor a fresh C grant
	// arrived during planning, then lock in C's in-memory veto and hide Cancel.
	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
	monoNowVeto := h.failover.nowMono()
	if st.cancelledOutage {
		h.failover.mu.Unlock()
		_ = h.replicaEngine.Discard(ctx, plan.Change, by)
		return
	}
	if !st.lastGrantAt.IsZero() && st.lastGrantGen == gen && monoNowVeto.Sub(st.lastGrantAt) < barrier {
		rem := barrier - monoNowVeto.Sub(st.lastGrantAt)
		h.failover.mu.Unlock()
		_ = h.replicaEngine.Discard(ctx, plan.Change, by)
		h.pauseFailoverRetry(ctx, t, openAlerts, failoverRetryPrimary, "", rem, false)
		return
	}
	if gen > st.vetoedGen {
		st.vetoedGen = gen
	}
	st.vetoedForPromotion = true
	lastCGrantAt := st.lastGrantAt
	lastCGrantGen := st.lastGrantGen
	h.failover.mu.Unlock()

	releaseVetoes := func(releaseStandby bool) bool {
		h.releaseLocalFailoverVeto(dbID, gen)
		h.failover.mu.Lock()
		if s := h.failover.dbs[dbID]; s != nil {
			s.vetoedForPromotion = false
		}
		h.failover.mu.Unlock()
		if !releaseStandby {
			return true
		}
		_, relErr := h.failoverLeaseCallResult(ctx, t.standbyID, t.scope, agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, t.replica, "", gen, nil, "", true)
		if relErr != nil && h.logger != nil {
			h.logger.WarnContext(ctx, "database failover standby veto release failed", slog.String("database", svcName), slog.String("error", relErr.Error()))
		}
		return relErr == nil
	}

	// Durable veto (fsync) on standby R.
	vetoRes, err := h.failoverLeaseCallResult(ctx, t.standbyID, t.scope, agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, t.replica, "", gen, nil, "", false)
	if err != nil {
		_ = h.replicaEngine.Discard(ctx, plan.Change, by)
		releaseVetoes(false)
		h.pauseFailoverRetry(ctx, t, openAlerts, failoverRetryStandby, "", 0, false)
		if h.logger != nil {
			h.logger.WarnContext(ctx, "database failover veto call failed", slog.String("database", svcName), slog.String("error", err.Error()))
		}
		return
	}

	// Post-veto barrier re-check against both C's atomic snapshot and R's veto reply.
	monoNowPost := h.failover.nowMono()
	postWait := h.barrierRemaining(
		monoNowPost, lastCGrantAt, lastCGrantGen, gen,
		vetoRes.GetAgentUptimeMs(), vetoRes.GetLastGrantAgeMs(), barrier,
	)
	controlGrant := h.failover.startedAt
	if lastCGrantGen == gen && !lastCGrantAt.IsZero() && (recovered == nil || lastCGrantAt.After(controlGrant)) {
		controlGrant = lastCGrantAt
	}
	latestGrant := latestFailoverGrant(controlGrant, monoNowPost, vetoRes.GetLastGrantAgeMs(), vetoRes.GetAgentUptimeMs())
	// The veto may reveal a grant the witness had not yet reported when the plan was proposed.
	boundStale := lossBoundSeconds != nil && failoverLossBoundSeconds(sampleAt, latestGrant) > *lossBoundSeconds
	syncStale := false
	if recovered != nil && syncConfirmed {
		h.failover.mu.Lock()
		st := h.failover.dbLocked(dbID)
		syncStale = !isConfirmedSynchronous(true, st.syncConfirmedSince, st.lastSyncConfirmedAt, lastCGrantAt, latestGrant)
		h.failover.mu.Unlock()
	}
	lagStale := false
	if recovered != nil && !syncConfirmed && latestGrant.After(lagInput.lastAliveAt) {
		current := committedLagInput{maxLagSec: maxLagSec, lastGrantAt: preCGrantAt}
		current = current.throughRecoveredGrants(controlGrant, monoNowPost, vetoRes.GetLastGrantAgeMs(), vetoRes.GetAgentUptimeMs())
		_, _, _, streamOK := evaluateStreamingConfirmation(t.primaryName, t.standbyName, hasStreaming, lastStreamingAt, current)
		_, _, _, _, lagOK := evaluateAsyncFailoverLag(t, current, engineLag, state.ReceivedGtids, receivedLSN, state.GetCacheReplId())
		lagStale = !streamOK || !lagOK
	}
	if postWait > 0 || boundStale || syncStale || lagStale {
		_ = h.replicaEngine.Discard(ctx, plan.Change, by)
		if releaseVetoes(true) {
			h.pauseFailoverRetry(ctx, t, openAlerts, failoverRetryStandbyUpdate, "", postWait, false)
			return
		}
		h.holdBackFailover(ctx, t, false, "failover_failed",
			fmt.Sprintf("Primary %s is fenced. The standby's lease evidence changed and its veto could not be released. Review Promote replica on %s.", t.primaryName, t.standbyName),
			lagSec, lagBytes, openAlerts)
		return
	}

	// Phase 4: Start the proposed change. If Start fails (including ErrBusy),
	// discard the plan and release the veto on C and R so P can resume or the
	// next tick can retry cleanly without triggering a restore mismatch (H3 + H4).
	// Exception (C7): if ErrBusy happened because another applying change (such as
	// a person's Promote replica) already holds this replica, do NOT release the veto.
	if err := h.replicaEngine.Start(ctx, plan.Change, by); err != nil && !errors.Is(err, revision.ErrPending) {
		_ = h.replicaEngine.Discard(ctx, plan.Change, by)
		busy := errors.Is(err, revision.ErrBusy)
		if busy {
			if changeID := h.replicaApplyingChange(ctx, t.replicaRow.ID); changeID != "" {
				h.failover.mu.Lock()
				if s := h.failover.dbs[dbID]; s != nil {
					s.vetoedForPromotion = false
				}
				h.failover.mu.Unlock()
				h.pauseFailoverRetry(ctx, t, openAlerts, failoverRetryChange, changeID, 0, false)
				return
			}
		}
		released := releaseVetoes(true)
		if busy {
			changeID := revision.BlockingChangeID(err)
			h.pauseFailoverRetry(ctx, t, openAlerts, failoverRetryChange, changeID, 0, !released)
			return
		}
		msg := fmt.Sprintf("Could not start automatic failover change %s: %v", plan.Change, err)
		if !released {
			msg = fmt.Sprintf("Primary %s is fenced, and automatic failover could not start change %s: %v Review Promote replica on %s.", t.primaryName, plan.Change, err, t.standbyName)
		}
		h.holdBackFailover(ctx, t, false, "failover_failed", msg, lagSec, lagBytes, openAlerts)
		return
	}

	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
	st.promoting = true
	st.promotingGen = gen
	st.promotingSvcName = svcName
	st.promotingPrimaryID = t.primaryID
	st.promotingPrimary = t.primaryName
	st.promotingStandbyID = t.standbyID
	st.promotingStandby = t.standbyName
	st.activeChangeID = plan.Change
	st.activeLagSec = lagSec
	st.activeLagBytes = lagBytes
	st.activeLossBoundSeconds = lossBoundSeconds
	st.activeSyncMode = syncConfirmed
	st.retryCause, st.retryCount = "", 0
	st.countdownStartedAt = time.Time{}
	st.countdownDeadline = time.Time{}
	st.countdownWallEnd = time.Time{}
	h.failover.mu.Unlock()
	h.resolveFailoverAlert(ctx, openAlerts, "failover-held:"+dbID)

	// Settle immediately in case the engine finished synchronously in a test.
	immediate := failoverSnapshot{
		targetGens:      map[string]uint64{dbID: gen},
		recordedChanges: map[string]string{},
		openAlerts:      openAlerts,
	}
	h.settleInMemoryPromotions(ctx, &immediate)
	for i := range immediate.unrecordedFails {
		h.recordAutoFailoverOutcome(ctx, &immediate.unrecordedFails[i], openAlerts)
	}
}

// replicaApplyingChange returns the applying change that touches replicaResourceID (for example, a manual Promote replica racing with
// automatic failover between Propose and Start; ADR 0137 C7).
func (h *Handler) replicaApplyingChange(ctx context.Context, replicaResourceID string) string {
	if h.db == nil || replicaResourceID == "" {
		return ""
	}
	var changeID string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		applying, err := tx.ListApplyingAndRecentFleetChanges(ctx, nil, nil, time.Time{})
		if err != nil {
			return err
		}
		for i := range applying {
			if applying[i].State != store.ChangeApplying {
				continue
			}
			full, err := tx.GetChange(ctx, applying[i].ID)
			if err != nil {
				continue
			}
			for j := range full.Items {
				if full.Items[j].ResourceID == replicaResourceID {
					changeID = full.ID
					return nil
				}
			}
		}
		return nil
	})
	return changeID
}

type failoverAlertSpec struct {
	thing            string
	variant          string
	severity         spec.AlertRule_Severity
	dbID             string
	svcName          string
	serverID         string
	serverName       string
	where            string
	changeID         string
	lagSecValue      int32
	lossBoundSeconds *int64
	changeUnfinished bool
	retryReason      string
	title            string
	detail           string
}

func (h *Handler) openFailoverAlert(ctx context.Context, openAlerts map[string]store.Alert, a failoverAlertSpec) {
	if h.db == nil {
		return
	}
	// Avoid opening a write transaction when an identical alert is already open.
	matches := func(existing store.Alert) bool {
		return existing.Title == a.title && existing.Detail == a.detail &&
			(a.retryReason == "" || alerts.ReadFacts(existing.Facts).Change == a.changeID)
	}
	if existing, ok := openAlerts[a.thing]; ok && matches(existing) {
		return
	}
	factsJSON, err := json.Marshal(alerts.Facts{
		Variant:                  a.variant,
		Server:                   a.serverName,
		Where:                    a.where,
		Value:                    a.lagSecValue,
		LossBoundSeconds:         a.lossBoundSeconds,
		FailoverChangeUnfinished: a.changeUnfinished,
		FailoverRetryReason:      a.retryReason,
		Change:                   a.changeID,
	})
	if err != nil {
		return
	}
	now := h.now()
	created := store.Alert{
		ID:          id.New(id.Alert),
		RuleID:      store.DatabaseFailoverAlertRule,
		RuleName:    failoverAlertRuleName,
		Thing:       a.thing,
		Condition:   int32(spec.AlertRule_CONDITION_DATABASE_FAILOVER),
		Severity:    int32(a.severity),
		ServerID:    a.serverID,
		SubjectID:   a.dbID,
		SubjectName: a.svcName,
		Title:       a.title,
		Detail:      a.detail,
		Path:        "/databases/" + a.dbID + "#replicas",
		Facts:       string(factsJSON),
		OpenedAt:    now,
	}
	var opened store.Alert
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		// Open and cancel serialize through the store, including when an
		// in-flight attempt finishes after cancellation.
		if a.variant == "failover_held_back" {
			state, err := tx.GetDatabaseFailoverState(ctx, a.dbID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if !state.CancelledOutageAt.IsZero() && state.CancelledPrimaryServer == a.serverID {
				return nil
			}
		}
		existing, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, a.thing)
		if err == nil {
			if matches(existing) {
				opened = existing
				return nil
			}
			if err := tx.ResolveAlert(ctx, existing.ID, now, "superseded", false); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		opened = created
		return tx.OpenAlert(ctx, created)
	}); err == nil && openAlerts != nil && opened.ID != "" {
		openAlerts[a.thing] = opened
	}
}

func clampNonNegativeInt32(v int64) int32 {
	if v <= 0 {
		return 0
	}
	if v >= math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(v)
}

func (h *Handler) resolveFailoverAlert(ctx context.Context, openAlerts map[string]store.Alert, thing string) {
	if h.db == nil {
		return
	}
	// L1: skip write transaction completely when this alert is not currently open.
	if openAlerts != nil {
		if _, open := openAlerts[thing]; !open {
			return
		}
	}
	now := h.now()
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		existing, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, thing)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
		return tx.ResolveAlert(ctx, existing.ID, now, "recovered", false)
	}); err == nil && openAlerts != nil {
		delete(openAlerts, thing)
	}
}

func (h *Handler) resolveRecoveredFailoverAlerts(ctx context.Context, openAlerts map[string]store.Alert, streamingDBs, allDBIDs, syncArmedDBs map[string]bool, targetGens map[string]uint64) {
	if h.db == nil || len(openAlerts) == 0 {
		return
	}
	var toResolve []store.Alert
	for thing := range openAlerts {
		if dbID, ok := strings.CutPrefix(thing, "failover-held:"); ok {
			if _, armed := targetGens[dbID]; !armed && alerts.ReadFacts(openAlerts[thing].Facts).Variant == "failover_held_back" {
				toResolve = append(toResolve, openAlerts[thing])
			}
			continue
		}
		if dbID, ok := strings.CutPrefix(thing, "failover-completed:"); ok {
			if streamingDBs[dbID] || !allDBIDs[dbID] {
				toResolve = append(toResolve, openAlerts[thing])
			}
			continue
		}
		if dbID, ok := strings.CutPrefix(thing, "failover-stop-pending:"); ok {
			if _, armed := targetGens[dbID]; !armed {
				toResolve = append(toResolve, openAlerts[thing])
			}
			continue
		}
		if dbID, ok := strings.CutPrefix(thing, "failover-sync-stalled:"); ok {
			if !syncArmedDBs[dbID] {
				toResolve = append(toResolve, openAlerts[thing])
			}
		}
	}
	// L1: open a write transaction only when at least one alert actually resolves.
	if len(toResolve) == 0 {
		return
	}
	now := h.now()
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		for i := range toResolve {
			if err := tx.ResolveAlert(ctx, toResolve[i].ID, now, "recovered", false); err != nil {
				return err
			}
		}
		return nil
	}); err == nil {
		for i := range toResolve {
			delete(openAlerts, toResolve[i].Thing)
		}
	}
}

// CancelDatabaseFailover aborts an active automatic failover countdown and
// pauses automatic failover for the current outage (ADR 0137).
func (h *Handler) CancelDatabaseFailover(ctx context.Context, req *connect.Request[v1.CancelDatabaseFailoverRequest]) (*connect.Response[v1.CancelDatabaseFailoverResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if h.failover == nil {
		return nil, replicaProblem("failover_not_counting_down", "No automatic failover countdown is running for "+p.ref.Name)
	}

	primaryID := ""
	primaryName := ""
	if len(p.servers) == 1 {
		primaryID = p.servers[0].ID
		primaryName = p.servers[0].Name
	}

	h.failover.mu.Lock()
	st := h.failover.dbs[p.db.GetId()]
	if st != nil && (st.promoting || st.vetoedForPromotion) {
		h.failover.mu.Unlock()
		return nil, replicaProblem("failover_already_promoting", "Automatic failover has already started promoting the standby and cannot be cancelled")
	}
	if st == nil || st.countdownStartedAt.IsZero() {
		h.failover.mu.Unlock()
		return nil, replicaProblem("failover_not_counting_down", "No automatic failover countdown is running for "+p.ref.Name)
	}
	st.countdownStartedAt = time.Time{}
	st.countdownDeadline = time.Time{}
	st.countdownWallEnd = time.Time{}
	st.cancelledOutage = true
	st.retryCause, st.retryCount = "", 0
	st.blockingChangeID = ""
	st.pauseReasonCode = "failover_cancelled"
	st.pauseReason = fmt.Sprintf("Failover cancelled for this outage on %s. Failover resumes automatically once %s reconnects.", cmp.Or(primaryName, primaryID), cmp.Or(primaryName, primaryID))
	st.blockingServerID = primaryID
	st.blockingServerName = primaryName
	h.failover.mu.Unlock()

	actor := revision.SystemActor
	surface := store.SurfaceAPI
	if principal, ok := authapi.PrincipalFrom(ctx); ok {
		actor = principal.Actor()
		if client, ok := authapi.ClientFrom(ctx); ok {
			surface = client.Surface(principal)
		}
	}
	if h.db != nil {
		now := h.now()
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			// M4: persist the outage cancellation so a control-plane restart
			// during the same outage does not re-trigger automatic failover.
			if err := tx.SetDatabaseFailoverCancelled(ctx, p.db.GetId(), primaryID, now); err != nil {
				return err
			}
			held, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, "failover-held:"+p.db.GetId())
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err == nil && alerts.ReadFacts(held.Facts).Variant == "failover_held_back" {
				if err := tx.ResolveAlert(ctx, held.ID, now, "cancelled", true); err != nil {
					return err
				}
			}
			return tx.RecordEvent(ctx, store.Event{
				ID:      id.New(id.Event),
				At:      now,
				Actor:   actor,
				Action:  "database_failover.cancel",
				Subject: p.db.GetId(),
				Target:  primaryID,
				Detail:  "Cancelled automatic failover countdown for " + p.ref.Name,
				Surface: surface,
			})
		})
	}

	rows, _ := h.replicas(ctx, p)
	_, meshEnabled, _ := h.replicaCandidates(ctx, p)
	engine, _ := database.ReplicaEngine(p.db.GetEngine())
	status := h.buildFailoverStatus(ctx, p, engine, rows, nil, meshEnabled, false)
	return connect.NewResponse(&v1.CancelDatabaseFailoverResponse{Failover: status}), nil
}

// RebuildDatabaseReplica plans seeding a retired primary server as a fresh
// standby on a new volume, optionally re-arming automatic failover in the same
// passkey-reviewed plan (ADR 0137).
func (h *Handler) RebuildDatabaseReplica(ctx context.Context, req *connect.Request[v1.RebuildDatabaseReplicaRequest]) (*connect.Response[v1.RebuildDatabaseReplicaResponse], error) {
	m := req.Msg
	p, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	if h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan database replica rebuilds. Check its fleet mesh")
	}
	planner, ok := h.changes.(replicaPlanner)
	if !ok {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan database replica rebuilds. Check its fleet mesh")
	}

	engine, supported := database.ReplicaEngine(p.db.GetEngine())
	if !supported || len(p.servers) != 1 {
		return nil, replicaProblem("needs_database_primary", "Rebuilding a replica needs a single managed primary database")
	}

	rows, err := h.replicas(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	var retired *replicaStoreRow
	var latestPromoted *replicaStoreRow
	var activeStandbys []replicaStoreRow
	var maxRepGen uint64
	for i := range rows {
		if rows[i].spec.GetFailoverGeneration() > maxRepGen {
			maxRepGen = rows[i].spec.GetFailoverGeneration()
		}
		if !rows[i].spec.GetPromoted() {
			activeStandbys = append(activeStandbys, rows[i])
			continue
		}
		if latestPromoted == nil || rows[i].row.Revision > latestPromoted.row.Revision {
			latestPromoted = &rows[i]
		}
		srv := rows[i].spec.GetPrimaryServer()
		srvName := h.replicaServerName(ctx, srv)
		if m.GetServer() != "" {
			if srv == m.GetServer() || srvName == m.GetServer() {
				if retired == nil || rows[i].row.Revision > retired.row.Revision {
					retired = &rows[i]
				}
			}
		} else if retired == nil || rows[i].row.Revision > retired.row.Revision {
			retired = &rows[i]
		}
	}
	candidates, enabled, err := h.replicaCandidates(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	replacingRemoved := false
	targetID := ""
	if retired == nil && latestPromoted != nil && m.GetServer() != "" && h.primaryServerRevoked(ctx, latestPromoted.spec.GetPrimaryServer()) {
		// D1: when the retired primary's server was removed from the fleet, allow
		// rebuilding a fresh replica onto a surviving replacement server.
		if idx := slices.IndexFunc(candidates, func(c *v1.DatabaseReplica) bool {
			return c.GetServerId() == m.GetServer() || c.GetServerName() == m.GetServer()
		}); idx >= 0 {
			retired = latestPromoted
			targetID = candidates[idx].GetServerId()
			replacingRemoved = true
		}
	}
	if retired == nil {
		return nil, replicaProblem("failover_no_retired_primary", "There is no retired primary server to rebuild as a replica")
	}

	if targetID == "" {
		targetID = retired.spec.GetPrimaryServer()
	}
	targetName := h.replicaServerName(ctx, targetID)
	primaryID := p.servers[0].ID
	primaryName := p.servers[0].Name

	if targetID == primaryID {
		return nil, replicaProblem("same_server", targetName+" is already the current primary")
	}
	if slices.ContainsFunc(activeStandbys, func(r replicaStoreRow) bool { return r.spec.GetServer() == targetID }) {
		return nil, replicaProblem("replica_exists", targetName+" already has an active standby for "+p.ref.Name)
	}
	if !h.replicaOnline(targetID) {
		return nil, replicaProblem("failover_agent_offline", targetName+" is offline. Reconnect its agent before rebuilding it as a replica")
	}
	if !replacingRemoved {
		if fence := h.fenceOutcome(ctx, retired.spec); fence.State != "fenced" {
			return nil, replicaProblem("failover_old_primary_not_fenced", fmt.Sprintf("Wait for Dockwell to finish fencing the old primary data on %s before rebuilding it as a replica", targetName))
		}
	}

	if !enabled {
		return nil, replicaProblem("mesh_off", "The primary has no private network. Enable the private network on Servers first")
	}
	if !slices.ContainsFunc(candidates, func(c *v1.DatabaseReplica) bool { return c.GetServerId() == targetID }) {
		return nil, h.replicaTargetProblem(ctx, p.ref.Scope, targetID)
	}

	image := p.spec.GetApp().GetImage()
	major := database.Major(image)
	if !pgreplica.SupportsMajor(engine, major) || !strings.Contains(image, "@sha256:") {
		return nil, replicaProblem("replica_unpinned_image", fmt.Sprintf("The primary has no supported pinned %s image. Deploy a supported official image by digest before rebuilding a replica", pgreplica.Name(engine)))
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
		DatabaseId:    p.db.GetId(),
		Service:       p.ref.Name,
		Server:        targetID,
		PrimaryServer: primaryID,
		Image:         image,
		Major:         uint32(major), //nolint:gosec // supported majors range from 14 to 18.
		FirstUser:     cmp.Or(p.firstUser, "postgres"),
		Engine:        engine,
		Slot:          "dw_rep_" + hex.EncodeToString(serial[:]),
		Password:      password,
	}

	if engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		replica.FirstUser = cmp.Or(p.firstUser, "default")
		replica.SourcePassword, err = h.replicaSourcePassword(ctx, p)
		if err != nil {
			return nil, err
		}
	}

	// Inspect primary (also checking pg_db_role_setting synchronous_commit overrides
	// when rebuilding with synchronous automatic failover enabled; S5).
	inspectReplica := proto.CloneOf(replica)
	if m.GetRearmFailover() {
		savedPolicy := p.spec.GetDatabaseFailover()
		checkMode := m.GetMode()
		if checkMode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED {
			checkMode = savedPolicy.GetMode()
		}
		if engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && checkMode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_SYNC {
			inspectReplica.Synchronous = true
		}
	}
	source, err := h.replicaCall(ctx, primaryID, p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, inspectReplica, "")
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

	repName := replicaName(p.db.GetId(), targetID, replica.GetPrimaryVolume())
	if slices.ContainsFunc(rows, func(r replicaStoreRow) bool { return r.row.Name == repName }) {
		sum := sha256.Sum256([]byte(p.db.GetId() + "\x00" + targetID + "\x00" + replica.GetSlot()))
		repName = "replica-" + hex.EncodeToString(sum[:12])
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: p.ref.Scope, Name: repName}

	notes := []revision.Note{
		{
			Reason:  "database_failover_rebuild",
			Ref:     ref,
			Names:   []string{targetName, primaryName},
			Message: fmt.Sprintf("Seed a fresh standby on %s from %s into a new volume.", targetName, primaryName),
		},
	}
	if h.agents != nil {
		oldVolume := retired.spec.GetPrimaryVolume()
		if replacingRemoved {
			oldVolume = ""
		}
		storage, err := h.rebuildStorage(ctx, ref, primaryID, targetID, primaryName, targetName, replica.GetPrimaryVolume(), oldVolume)
		if err != nil {
			return nil, err
		}
		notes = append(notes, storage)
	}
	seedNotes, err := replicaSeedSettings(ref, replica, source, primaryName, targetName)
	if err != nil {
		return nil, err
	}
	notes = append(notes, seedNotes...)
	if engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !source.GetReplicationConfigured() {
		return nil, replicaProblem("replica_primary_unready", "The primary's replication settings changed. Restore replication settings before rebuilding a replica")
	}

	var extra []revision.Edit
	if m.GetRearmFailover() {
		if len(activeStandbys) > 0 {
			return nil, replicaProblem("failover_single_standby", "Automatic failover currently supports one standby. Remove extra replicas before re-arming")
		}
		ctrlID := h.controlServerID()
		if ctrlID == "" || ctrlID == primaryID || ctrlID == targetID {
			return nil, replicaProblem("failover_needs_three_servers", "Automatic failover needs the control server, primary and standby on three separate servers")
		}
		if err := h.checkFailoverMesh(ctx, primaryID, targetID, ctrlID); err != nil {
			return nil, err
		}
		if err := h.checkFailoverAgent(primaryID, primaryName, engine); err != nil {
			return nil, err
		}
		if err := h.checkFailoverAgent(targetID, targetName, engine); err != nil {
			return nil, err
		}

		storedState, recentOutage, autoReboot, err := h.failoverPreflightDB(ctx, p.db.GetId(), primaryID, targetID)
		if err != nil {
			return nil, h.fail(ctx, err)
		}
		maxAgentGen, mismatch, blockingID := h.checkFailoverGenerationAgreement(p.db.GetId(), primaryID, targetID, nil, storedState)
		if mismatch {
			who := "A database server"
			if blockingID != "" {
				who = h.replicaServerName(ctx, blockingID)
			}
			return nil, replicaProblem("failover_restore_mismatch", who+" already moved ahead of this restored backup. Reconcile the surviving primary before rebuilding with automatic failover")
		}

		// M11: dry-run link cutover, upgrade legacy links to private names, and
		// surface reach/placement notes before re-arming.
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
				_, dryNotes, derr := h.repointReplicaLinks(ctx, tx, p, replica, "10.112.0.2")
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

		savedPolicy := p.spec.GetDatabaseFailover()
		mode := m.GetMode()
		if mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED {
			mode = savedPolicy.GetMode()
		}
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
		if wantSync {
			if err := h.checkFailoverSyncAgent(primaryID, primaryName); err != nil {
				return nil, err
			}
			if err := h.checkFailoverSyncAgent(targetID, targetName); err != nil {
				return nil, err
			}
		}
		waitSec := m.GetWaitSeconds()
		if waitSec == 0 {
			waitSec = savedPolicy.GetWaitSeconds()
		}
		if waitSec == 0 {
			waitSec = defaultFailoverWaitSeconds
		}
		if waitSec < minFailoverWaitSeconds || waitSec > maxFailoverWaitSeconds {
			return nil, replicaProblem("failover_invalid_bounds", fmt.Sprintf("Wait time must be between %d and %d seconds", minFailoverWaitSeconds, maxFailoverWaitSeconds))
		}
		maxLagSec := m.GetMaxLagSeconds()
		if maxLagSec == 0 {
			maxLagSec = savedPolicy.GetMaxLagSeconds()
		}
		if maxLagSec == 0 {
			maxLagSec = defaultFailoverMaxLagSeconds
		}
		if maxLagSec < minFailoverMaxLagSeconds || maxLagSec > maxFailoverMaxLagSeconds {
			return nil, replicaProblem("failover_invalid_bounds", fmt.Sprintf("Max replication lag must be between %d and %d seconds", minFailoverMaxLagSeconds, maxFailoverMaxLagSeconds))
		}

		var maxLagBytes int64
		if cacheReplicaEngine(engine) {
			if err := cacheFailoverPrerequisites(p, replica, source); err != nil {
				return nil, err
			}
			maxLagBytes, err = cacheFailoverBounds(cmp.Or(m.GetMaxLagBytes(), savedPolicy.GetMaxLagBytes()), replica.GetRetention())
			if err != nil {
				return nil, err
			}
			maxLagSec = 0
		}

		nextGen := max(storedState.Generation, maxRepGen, maxAgentGen) + 1
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, h.fail(ctx, err)
		}
		replica.AutomaticFailover = true
		replica.Synchronous = wantSync
		replica.FailoverGeneration = nextGen
		replica.FailoverLeaseKey = key

		nextSvc := proto.CloneOf(p.spec)
		nextSvc.Revisions = nil
		nextSvc.DatabaseFailover = &spec.DatabaseFailover{
			Enabled:       true,
			Mode:          mode,
			WaitSeconds:   waitSec,
			MaxLagSeconds: maxLagSec,
			MaxLagBytes:   maxLagBytes,
		}
		extra = append(extra, revision.Edit{
			Ref:                  p.ref,
			Spec:                 nextSvc,
			Base:                 p.revision,
			Servers:              []string{primaryID},
			SetsDatabaseFailover: true,
		})
		extra = append(extra, linkUpgradeEdits...)

		if wantSync {
			notes = append(notes, revision.Note{
				Reason:  "database_failover_sync",
				Ref:     p.ref,
				Message: fmt.Sprintf("No committed writes are lost once %s confirms synchronous replication, but every write waits on it and stalls if it disconnects.", targetName),
			})
			if rttNote := h.failoverSyncRTTNote(p.ref, primaryID, primaryName, targetID, targetName); rttNote != nil {
				notes = append(notes, *rttNote)
			}
			if ovNote := failoverSyncCommitOverrideNote(p.ref, source.GetSyncCommitOverrides()); ovNote != nil {
				notes = append(notes, *ovNote)
			}
		} else {
			notes = append(notes, asyncFailoverNote(p.ref, engine, maxLagSec))
		}
		notes = append(notes,
			revision.Note{
				Reason:  "database_failover_agent_stop",
				Ref:     p.ref,
				Message: fmt.Sprintf("Stopping or uninstalling the Dockwell agent on %s stops renewing the write lease, so %s stops taking connections after 30 s. Turn off automatic failover before stopping the agent.", primaryName, p.ref.Name),
			},
		)
		notes = append(notes, linkArmNotes...)
		if recentOutage {
			notes = append(notes, revision.Note{
				Reason:  "database_failover_recent_outage",
				Ref:     p.ref,
				Message: targetName + " went down or failed over in the last 24 hours. Make sure it is stable before relying on it for automatic failover.",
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

	summaryMsg := changesummary.New(changesummary.RebuildDatabaseReplica, map[string]string{
		"database": p.ref.Name,
		"server":   targetName,
	})
	summary := changesummary.English(summaryMsg)
	edit := revision.Edit{
		Ref:        ref,
		Spec:       replica,
		MustCreate: true,
		Servers:    []string{targetID},
	}
	change, err := planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{
			Summary:        summary,
			SummaryMessage: summaryMsg,
			Actor:          by.Actor,
			Via:            by.Via,
			Edits:          append([]revision.Edit{edit}, extra...),
			Notes:          notes,
			Records:        h.recordReplicaPlan(by, ref, summary),
		})
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.RebuildDatabaseReplicaResponse{Change: change}), nil
}

func (h *Handler) rebuildStorage(ctx context.Context, ref resource.Ref, primaryID, targetID, primary, target, from, old string) (revision.Note, error) {
	source, sourceOK := h.agents.Session(primaryID)
	standby, standbyOK := h.agents.Session(targetID)
	if !sourceOK || !standbyOK {
		return revision.Note{}, replicaProblem("failover_agent_offline", "Reconnect both servers to check whether the standby will fit")
	}
	ctx, cancel := context.WithTimeout(ctx, agentapi.DiskUseTimeout)
	defer cancel()
	group, wait := errgroup.WithContext(ctx)
	var sourceUse, targetUse *v1.ServerDiskUse
	for _, server := range []struct {
		session *agentapi.Session
		name    string
		use     **v1.ServerDiskUse
	}{{source, primary, &sourceUse}, {standby, target, &targetUse}} {
		group.Go(func() error {
			use, err := measuredRebuildDisk(wait, server.session)
			if err != nil {
				return replicaProblem("failover_disk_unread", fmt.Sprintf("Dockwell couldn't measure the Docker disk on %s. Check Docker on that server and try again", server.name))
			}
			*server.use = use
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return revision.Note{}, err
	}
	return rebuildStorageNote(ref, target, from, old, sourceUse, targetUse)
}

func measuredRebuildDisk(ctx context.Context, s *agentapi.Session) (*v1.ServerDiskUse, error) {
	for {
		use, err := s.DiskUse(ctx)
		if err != nil || use.GetTime() != nil {
			return use, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func rebuildStorageNote(ref resource.Ref, target, from, old string, source, standby *v1.ServerDiskUse) (revision.Note, error) {
	volumeBytes := func(use *v1.ServerDiskUse, name string) (int64, bool) {
		for _, v := range use.GetVolumeUse() {
			if v.GetName() == name {
				return v.GetSizeBytes(), true
			}
		}
		return -1, false
	}
	seed, _ := volumeBytes(source, from)
	kept, hasCopy := volumeBytes(standby, old)
	if seed < 0 || hasCopy && kept < 0 || standby.GetSizeBytes() == 0 || standby.GetUsedBytes() > standby.GetSizeBytes() {
		return revision.Note{}, replicaProblem("failover_disk_unread", "Dockwell couldn't measure how much room the standby needs. Wait for the disk readings on both servers and try again")
	}
	free := standby.GetSizeBytes() - standby.GetUsedBytes()
	// The seed writes a full dataset beside the old copy. Leave room for
	// growth during the copy, WAL, the standby's first writes and blocks
	// that the filesystem may reserve for root.
	dataset := uint64(max(seed, kept))
	need := dataset + max(dataset/10, standby.GetSizeBytes()/20, 128<<20)
	size := func(n uint64) string {
		return human.Size(int64(min(n, math.MaxInt64)))
	}
	if free < need {
		err := authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("%s has %s free and the standby needs about %s. Free space on %s and try again", target, size(free), size(need), target), "failover_disk_full")
		err.Meta().Set("Dockwell-Free-Bytes", strconv.FormatUint(free, 10))
		err.Meta().Set("Dockwell-Need-Bytes", strconv.FormatUint(need, 10))
		return revision.Note{}, err
	}
	note := revision.Note{
		Reason: "database_failover_rebuild_space", Ref: ref,
		Names:   []string{target, strconv.FormatUint(free, 10), strconv.FormatUint(need, 10)},
		Message: fmt.Sprintf("%s has %s free. The new standby needs about %s.", target, size(free), size(need)),
	}
	if hasCopy {
		note.Names = append(note.Names, strconv.FormatInt(kept, 10))
		note.Message += fmt.Sprintf(" The old primary's data stays on %s and takes up %s.", target, human.Size(kept))
	}
	return note, nil
}
