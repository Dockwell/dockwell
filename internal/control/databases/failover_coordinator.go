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
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const failoverAlertRuleName = "Database automatic failover"

// RunFailoverCoordinator runs the automatic database failover loop until ctx is
// cancelled (ADR 0137).
func (h *Handler) RunFailoverCoordinator(ctx context.Context) {
	if h.failover == nil {
		return
	}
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

func (h *Handler) stepFailoverCoordinator(ctx context.Context) {
	if h.db == nil || h.keeper == nil || h.failover == nil || h.replicaEngine == nil {
		return
	}
	targets, recentChanges, streamingDBs, allDBIDs, err := h.loadFailoverSnapshot(ctx)
	if err != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "database failover coordinator could not read store", slog.String("error", err.Error()))
		}
		return
	}
	h.resolveRecoveredFailoverAlerts(ctx, streamingDBs, allDBIDs)
	for i := range targets {
		if ctx.Err() != nil {
			return
		}
		h.evaluateFailoverTarget(ctx, &targets[i], recentChanges)
	}
}

func (h *Handler) loadFailoverSnapshot(ctx context.Context) ([]armedFailoverTarget, []recentChangeInfo, map[string]bool, map[string]bool, error) {
	var targets []armedFailoverTarget
	var recent []recentChangeInfo
	streamingDBs := make(map[string]bool)
	allDBIDs := make(map[string]bool)

	err := h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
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
			for i, row := range rows {
				if rejected[i] != nil {
					continue
				}
				rep, ok := decoded[i].(*spec.PostgresReplica)
				if !ok || rep.GetDatabaseId() == "" {
					continue
				}
				allDBIDs[rep.GetDatabaseId()] = true
				if rep.GetPromoted() {
					continue
				}
				if rep.GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
					continue
				}
				// Track databases that have a healthy non-promoted replica for alert resolution.
				if h.failoverStandbyStreaming(rep.GetDatabaseId(), rep.GetServer()) {
					streamingDBs[rep.GetDatabaseId()] = true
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
				if !svc.GetDatabaseFailover().GetEnabled() || !rep.GetAutomaticFailover() {
					continue
				}
				storedState, err := tx.GetDatabaseFailoverState(ctx, rep.GetDatabaseId())
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				var cordoned bool
				if hostRow, err := tx.GetResource(ctx, "server.host", rep.GetPrimaryServer(), "host"); err == nil && len(hostRow.Spec) > 0 {
					var host spec.ServerHost
					if proto.Unmarshal(hostRow.Spec, &host) == nil {
						cordoned = host.GetCordoned()
					}
				}
				targets = append(targets, armedFailoverTarget{
					scope:       row.Scope,
					replicaRow:  row,
					replica:     rep,
					serviceRow:  svcRow,
					service:     svc,
					storedState: storedState,
					primaryID:   rep.GetPrimaryServer(),
					primaryName: cmp.Or(serverNames[rep.GetPrimaryServer()], rep.GetPrimaryServer()),
					standbyID:   rep.GetServer(),
					standbyName: cmp.Or(serverNames[rep.GetServer()], rep.GetServer()),
					cordoned:    cordoned,
				})
			}
		}

		// Load recent changes to detect applying or recently finished maintenance on P.
		changes, err := tx.ListChanges(ctx, store.ChangePage{}, 50)
		if err != nil {
			return err
		}
		cutoff := h.now().Add(-24 * time.Hour)
		for i := range changes {
			ch := changes[i]
			if ch.State != store.ChangeApplying && ch.CreatedAt.Before(cutoff) && (ch.AppliedAt.IsZero() || ch.AppliedAt.Before(cutoff)) {
				continue
			}
			info := recentChangeInfo{change: ch}
			if srvs, err := tx.ChangeServers(ctx, ch.ID); err == nil {
				info.servers = srvs
			}
			if ch.State == store.ChangeApplying {
				if full, err := tx.GetChange(ctx, ch.ID); err == nil {
					info.items = full.Items
				}
			}
			recent = append(recent, info)
		}
		return nil
	})
	return targets, recent, streamingDBs, allDBIDs, err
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
		st.blockingChangeID = ""
		st.blockingServerID = ""
		st.blockingServerName = ""
	}
	h.failover.mu.Unlock()
}

func (h *Handler) evaluateFailoverTarget(ctx context.Context, t *armedFailoverTarget, recentChanges []recentChangeInfo) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	policy := t.service.GetDatabaseFailover()
	gen := t.replica.GetFailoverGeneration()
	waitSec := policy.GetWaitSeconds()
	if waitSec < minFailoverWaitSeconds {
		waitSec = defaultFailoverWaitSeconds
	}
	maxLagSec := policy.GetMaxLagSeconds()
	if maxLagSec < minFailoverMaxLagSeconds {
		maxLagSec = defaultFailoverMaxLagSeconds
	}
	monoNow := h.failover.nowMono()

	// 1. Track an in-flight automatic promotion change until it settles.
	var promoting bool
	var activeChangeID string
	var savedLagSec, savedLagBytes int64
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	promoting = st.promoting
	activeChangeID = st.activeChangeID
	savedLagSec = st.lastStreamingLagSec
	savedLagBytes = st.lastStreamingLagBytes
	h.failover.mu.Unlock()

	if promoting && activeChangeID != "" {
		h.pollActiveFailoverChange(ctx, t, activeChangeID, savedLagSec, savedLagBytes)
		return
	}

	// 2. M1 restore generation-mismatch check: suspend and alert if an agent holds
	// a newer generation or local fence than desired state.
	if _, mismatch := h.checkFailoverGenerationAgreement(dbID, t.primaryID, t.standbyID, t.replica, t.storedState); mismatch {
		msg := fmt.Sprintf("Restored control server holds an older failover generation for %s than its database servers. Automatic failover is suspended until desired state matches the surviving primary.", svcName)
		h.setFailoverPause(dbID, "failover_restore_mismatch", msg, "", t.standbyID, t.standbyName)
		h.openFailoverAlert(ctx, failoverAlertSpec{
			thing:       "failover-mismatch:" + dbID,
			variant:     "failover_restore_mismatch",
			severity:    spec.AlertRule_SEVERITY_CRITICAL,
			dbID:        dbID,
			svcName:     svcName,
			serverID:    t.standbyID,
			serverName:  t.standbyName,
			title:       fmt.Sprintf("Automatic failover for %s is suspended after a control-plane restore", svcName),
			detail:      msg + " Open the database to inspect the surviving primary.",
			where:       t.primaryName,
			changeID:    "",
			lagSecValue: 0,
		})
		return
	}
	h.resolveFailoverAlert(ctx, "failover-mismatch:"+dbID)

	// 3. Agent downgrade / unsupported kernel check.
	for _, pair := range [][2]string{{t.primaryID, t.primaryName}, {t.standbyID, t.standbyName}} {
		if !h.replicaOnline(pair[0]) {
			continue
		}
		if err := h.checkFailoverAgent(pair[0], pair[1]); err != nil {
			code := reasonCodeOf(err)
			if code == "failover_agent_outdated" || code == "failover_kernel_unsupported" {
				h.setFailoverPause(dbID, code, err.Error(), "", pair[0], pair[1])
				h.openFailoverAlert(ctx, failoverAlertSpec{
					thing:      "failover-downgraded:" + dbID + ":" + pair[0],
					variant:    "failover_agent_downgraded",
					severity:   spec.AlertRule_SEVERITY_CRITICAL,
					dbID:       dbID,
					svcName:    svcName,
					serverID:   pair[0],
					serverName: pair[1],
					title:      fmt.Sprintf("%s cannot enforce failover write leases for %s", pair[1], svcName),
					detail:     fmt.Sprintf("%s Automatic failover is paused so Dockwell cannot promote against an unleased primary. Upgrade the agent on %s.", err.Error(), pair[1]),
				})
				return
			}
		} else {
			h.resolveFailoverAlert(ctx, "failover-downgraded:"+dbID+":"+pair[0])
		}
	}

	// 4. Warn (do not block) if the private network tunnel between P and R fell back onto C as relay.
	if err := h.checkFailoverMesh(ctx, t.primaryID, t.standbyID, h.controlServerID()); err != nil && reasonCodeOf(err) == "failover_relayed_through_control" {
		h.openFailoverAlert(ctx, failoverAlertSpec{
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
		h.resolveFailoverAlert(ctx, "failover-relay:"+dbID)
	}

	// 5. Startup hold: max(D, 60 s) after control server start.
	holdDur := max(time.Duration(waitSec)*time.Second, h.failover.startupHoldMin())
	if monoNow.Sub(h.failover.startedAt) < holdDur {
		h.setFailoverPause(dbID, "failover_startup_hold", "Waiting for servers to reconnect after the control server started.", "", "", "")
		return
	}

	// 6. Desired run state STOPPED or PAUSED never triggers automatic failover.
	intent := resource.RunIntent(t.service)
	if intent == spec.DesiredRunState_DESIRED_RUN_STATE_STOPPED || intent == spec.DesiredRunState_DESIRED_RUN_STATE_PAUSED {
		h.setFailoverPause(dbID, "failover_desired_stopped", fmt.Sprintf("Paused while %s is intentionally stopped.", svcName), "", "", "")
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
			h.openFailoverAlert(ctx, failoverAlertSpec{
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

	// 9. Read live lease and witness telemetry under mutex.
	pOnline := h.replicaOnline(t.primaryID)
	rOnline := h.replicaOnline(t.standbyID)
	corroborateAfter := h.failover.corroborateDur()

	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
	lastGrantAt := st.lastGrantAt
	lastGrantGen := st.lastGrantGen
	lastWitness := proto.CloneOf(st.lastWitness)
	lastWitnessAt := st.lastWitnessAt
	lastWitnessServer := st.lastWitnessServer
	hasStreaming := st.hasStreamingSample
	lastLagSec := st.lastStreamingLagSec
	lastLagBytes := st.lastStreamingLagBytes
	cancelled := st.cancelledOutage
	heldBack := st.heldBackOutage

	cHealthy := pOnline && !lastGrantAt.IsZero() && lastGrantGen == gen && monoNow.Sub(lastGrantAt) < corroborateAfter
	if cHealthy {
		st.primarySilentSince = time.Time{}
		st.countdownStartedAt = time.Time{}
		st.countdownDeadline = time.Time{}
		st.countdownWallEnd = time.Time{}
		st.cancelledOutage = false
		st.heldBackOutage = false
		h.failover.mu.Unlock()
		h.resolveFailoverAlert(ctx, "failover-held:"+dbID)
		h.resolveFailoverAlert(ctx, "failover-reboot-failed:"+dbID)

		// While P is healthy, surface standby lag exceeding max_lag_seconds as paused.
		if rOnline && lastWitness != nil && lastWitnessServer == t.standbyID && monoNow.Sub(lastWitnessAt) <= failoverWitnessFreshWindow &&
			lastWitness.GetInRecovery() && lastWitness.GetReplicationState() == "streaming" && lastWitness.GetLagSeconds() > int64(maxLagSec) {
			h.setFailoverPause(dbID, "failover_lag_exceeded",
				fmt.Sprintf("Paused: %s lags by %d s (limit %d s).", t.standbyName, lastWitness.GetLagSeconds(), maxLagSec),
				"", t.standbyID, t.standbyName)
			return
		}
		h.clearFailoverPause(dbID)
		return
	}

	// Primary is disconnected or stopped renewing with C.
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
	if !witnessFresh {
		h.setFailoverPause(dbID, "failover_standby_offline",
			fmt.Sprintf("Standby %s is unreachable, so automatic failover cannot corroborate the outage.", t.standbyName),
			"", t.standbyID, t.standbyName)
		return
	}

	repState := lastWitness.GetReplicationState()
	if !lastWitness.GetInRecovery() || repState == "stopped" || repState == "broken" || repState == "target_fenced" {
		reason := fmt.Sprintf("Standby %s is not healthy in recovery (%s).", t.standbyName, cmp.Or(repState, "unknown"))
		h.holdBackFailover(ctx, t, heldBack, "failover_standby_unhealthy", reason, lastLagSec, lastLagBytes)
		return
	}

	rGrantAgeMs := lastWitness.GetLastGrantAgeMs()
	rUptimeMs := lastWitness.GetAgentUptimeMs()

	// C-P broken alone: R still sees P renewing its peer write lease over WireGuard.
	if rGrantAgeMs >= 0 && rGrantAgeMs < corroborateAfter.Milliseconds() {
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

	// If R is still actively streaming WAL from P before the 30 s lease window expires, P is still sending WAL.
	if repState == "streaming" && rGrantAgeMs >= 0 && rGrantAgeMs < failoverLeaseWindow.Milliseconds() {
		return
	}

	// 11. Enforce lag bound against last confirmed streaming reading before outage.
	if !hasStreaming {
		reason := fmt.Sprintf("Standby %s had not confirmed streaming before %s went away.", t.standbyName, t.primaryName)
		h.holdBackFailover(ctx, t, heldBack, "failover_held_back", reason, lastLagSec, lastLagBytes)
		return
	}
	if lastLagSec > int64(maxLagSec) {
		reason := fmt.Sprintf("%s lagged by %d s before the outage, above the %d s limit.", t.standbyName, lastLagSec, maxLagSec)
		h.holdBackFailover(ctx, t, heldBack, "failover_lag_exceeded", reason, lastLagSec, lastLagBytes)
		return
	}

	// 12. Start or advance the live countdown.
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
	if lastLeaseGrant.IsZero() {
		lastLeaseGrant = primarySilentSince
	}

	waitDur := time.Duration(waitSec) * time.Second
	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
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

	// 13. Countdown elapsed: execute durable veto, 35 s monotonic barrier, and automatic promotion.
	h.executeAutomaticPromotion(ctx, t, gen, lastLagSec, lastLagBytes)
}

type maintenancePause struct {
	code       string
	message    string
	changeID   string
	serverID   string
	serverName string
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
		isMaint := ch.Fleet == store.FleetReboot || ch.Fleet == store.FleetInstallUpdates || ch.Fleet == store.FleetAgentUpgrade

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

func (h *Handler) holdBackFailover(ctx context.Context, t *armedFailoverTarget, alreadyHeld bool, code, reason string, lagSec, lagBytes int64) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	h.setFailoverPause(dbID, code, reason, "", t.standbyID, t.standbyName)
	h.failover.mu.Lock()
	h.failover.dbLocked(dbID).heldBackOutage = true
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

	h.openFailoverAlert(ctx, failoverAlertSpec{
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

func (h *Handler) executeAutomaticPromotion(ctx context.Context, t *armedFailoverTarget, gen uint64, lagSec, lagBytes int64) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	monoNow := h.failover.nowMono()
	barrier := h.failover.barrierDur()

	// Step 1: refuse any further C lease renewals for generation <= gen immediately.
	h.failover.mu.Lock()
	st := h.failover.dbLocked(dbID)
	if gen > st.vetoedGen {
		st.vetoedGen = gen
	}
	lastCGrantAt := st.lastGrantAt
	lastCGrantGen := st.lastGrantGen
	h.failover.mu.Unlock()

	// Step 2: durable veto (fsync) on standby R.
	vetoRes, err := h.failoverLeaseCallResult(ctx, t.standbyID, t.scope, agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE, t.replica, "", gen, nil, "")
	if err != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, "database failover veto call failed", slog.String("database", svcName), slog.String("error", err.Error()))
		}
		return
	}

	// Step 3: enforce 35 s monotonic safety barrier on both C and R.
	var needWait time.Duration
	if cUp := monoNow.Sub(h.failover.startedAt); cUp < barrier {
		needWait = max(needWait, barrier-cUp)
	}
	if !lastCGrantAt.IsZero() && lastCGrantGen == gen {
		if cAge := monoNow.Sub(lastCGrantAt); cAge < barrier {
			needWait = max(needWait, barrier-cAge)
		}
	}
	if rUp := time.Duration(vetoRes.GetAgentUptimeMs()) * time.Millisecond; rUp < barrier {
		needWait = max(needWait, barrier-rUp)
	}
	if rAgeMs := vetoRes.GetLastGrantAgeMs(); rAgeMs >= 0 {
		if rAge := time.Duration(rAgeMs) * time.Millisecond; rAge < barrier {
			needWait = max(needWait, barrier-rAge)
		}
	}
	if needWait > 0 {
		h.failover.mu.Lock()
		st = h.failover.dbLocked(dbID)
		st.countdownDeadline = monoNow.Add(needWait)
		st.countdownWallEnd = h.now().Add(needWait)
		h.failover.mu.Unlock()
		return
	}

	// Step 4: record bumped high-water mark gen+1 before committing promotion.
	nextGen := max(t.storedState.Generation, gen) + 1
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.AdoptDatabaseFailoverGeneration(ctx, dbID, nextGen, h.now())
		return err
	})

	// Step 5: re-read fresh DB placement and standby live status, then propose and start via internal/revision.
	db, err := h.replicaDatabase(ctx, dbID, "", "")
	if err != nil {
		h.holdBackFailover(ctx, t, false, "failover_failed", "Could not read database state for automatic failover.", lagSec, lagBytes)
		return
	}
	repRow, err := h.findReplica(ctx, db, t.standbyID)
	if err != nil || repRow.spec.GetPromoted() || !repRow.spec.GetAutomaticFailover() {
		return
	}
	state, err := h.replicaCall(ctx, t.standbyID, db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, repRow.spec, "")
	if err != nil || !state.GetInRecovery() || state.GetAddress() == "" {
		h.holdBackFailover(ctx, t, false, "failover_standby_unhealthy", fmt.Sprintf("Standby %s did not confirm it is ready in recovery.", t.standbyName), lagSec, lagBytes)
		return
	}

	next := proto.CloneOf(repRow.spec)
	next.Promoted = true
	next.PrimaryAway = true
	next.ReplicaAddress = state.GetAddress()
	next.AutomaticFailover = false
	next.FailoverLeaseKey = nil
	next.FailoverGeneration = nextGen
	next.StaleConfirm = true

	edits, notes, err := h.promotionEdits(ctx, db, repRow, next, state.GetAddress())
	if err != nil {
		h.holdBackFailover(ctx, t, false, "failover_failed", err.Error(), lagSec, lagBytes)
		return
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: db.ref.Scope, Name: repRow.row.Name}
	edits = append([]revision.Edit{{Ref: ref, Spec: next, Base: repRow.row.Revision, Servers: []string{next.GetServer()}}}, edits...)

	notes = append([]revision.Note{
		{
			Reason:  "automatic_failover_trigger",
			Ref:     ref,
			Names:   []string{t.primaryName, t.standbyName},
			Message: fmt.Sprintf("%s stopped renewing its write lease to both the control server and %s. Generation %d was durably vetoed after the 35 s lease barrier.", t.primaryName, t.standbyName, gen),
		},
		{
			Reason:  "automatic_failover_data_loss",
			Ref:     db.ref,
			Names:   []string{t.primaryName, t.standbyName},
			Message: fmt.Sprintf("Asynchronous failover: last observed replication lag was %d s. Writes not yet shipped to %s before %s stopped may have been lost. Automatic failover is now turned off until you rebuild %s as a replica.", lagSec, t.standbyName, t.primaryName, t.primaryName),
		},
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
			return // Another change holds the lock; retry on next tick.
		}
		h.holdBackFailover(ctx, t, false, "failover_failed", fmt.Sprintf("Could not plan automatic failover: %v", err), lagSec, lagBytes)
		return
	}

	if err := h.replicaEngine.Start(ctx, plan.Change, by); err != nil && !errors.Is(err, revision.ErrPending) {
		_ = h.replicaEngine.Discard(ctx, plan.Change, by)
		h.holdBackFailover(ctx, t, false, "failover_failed", fmt.Sprintf("Could not start automatic failover change %s: %v", plan.Change, err), lagSec, lagBytes)
		return
	}

	h.failover.mu.Lock()
	st = h.failover.dbLocked(dbID)
	st.promoting = true
	st.activeChangeID = plan.Change
	st.countdownStartedAt = time.Time{}
	st.countdownDeadline = time.Time{}
	st.countdownWallEnd = time.Time{}
	h.failover.mu.Unlock()
	h.resolveFailoverAlert(ctx, "failover-held:"+dbID)

	// Check immediately in case the engine applied synchronously in a test.
	h.pollActiveFailoverChange(ctx, t, plan.Change, lagSec, lagBytes)
}

func (h *Handler) pollActiveFailoverChange(ctx context.Context, t *armedFailoverTarget, changeID string, lagSec, lagBytes int64) {
	dbID := t.replica.GetDatabaseId()
	svcName := t.replica.GetService()
	rec, err := h.replicaEngine.Change(ctx, changeID)
	if err != nil {
		return
	}
	switch rec.State {
	case store.ChangePlanned, store.ChangeApplying:
		return
	case store.ChangeApplied:
		h.failover.mu.Lock()
		st := h.failover.dbLocked(dbID)
		st.promoting = false
		st.activeChangeID = ""
		st.primarySilentSince = time.Time{}
		st.countdownStartedAt = time.Time{}
		st.countdownDeadline = time.Time{}
		st.countdownWallEnd = time.Time{}
		st.cancelledOutage = false
		st.heldBackOutage = false
		st.pauseReasonCode = ""
		st.pauseReason = ""
		h.failover.mu.Unlock()

		now := h.now()
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID:     dbID,
				LastFailoverAt: now,
				LastChangeID:   changeID,
				LastFromServer: t.primaryID,
				LastFromName:   t.primaryName,
				LastToServer:   t.standbyID,
				LastToName:     t.standbyName,
				LastLagSeconds: lagSec,
				LastLagBytes:   lagBytes,
				LastOutcome:    "promoted",
				LastReason:     fmt.Sprintf("%s was unreachable to the control server and %s.", t.primaryName, t.standbyName),
				UpdatedAt:      now,
			})
		})
		h.wakeFailoverMesh()
		h.openFailoverAlert(ctx, failoverAlertSpec{
			thing:       "failover-completed:" + dbID,
			variant:     "failover_completed",
			severity:    spec.AlertRule_SEVERITY_CRITICAL,
			dbID:        dbID,
			svcName:     svcName,
			serverID:    t.primaryID,
			serverName:  t.primaryName,
			where:       t.standbyName,
			changeID:    changeID,
			lagSecValue: clampNonNegativeInt32(lagSec),
			title:       fmt.Sprintf("%s failed over from %s to %s", svcName, t.primaryName, t.standbyName),
			detail:      fmt.Sprintf("Last observed replication lag was %d s, so up to ~%d s of recent writes may have been lost. Automatic failover is now turned off with no replica. Rebuild %s as a replica once it returns.", lagSec, lagSec+10, t.primaryName),
		})
	default:
		// Failed or discarded.
		h.failover.mu.Lock()
		st := h.failover.dbLocked(dbID)
		st.promoting = false
		st.activeChangeID = ""
		st.heldBackOutage = true
		h.failover.mu.Unlock()

		reason := cmp.Or(rec.Error, "Automatic failover change did not complete.")
		now := h.now()
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.SaveDatabaseFailoverOutcome(ctx, store.DatabaseFailoverState{
				DatabaseID:     dbID,
				LastFailoverAt: now,
				LastChangeID:   changeID,
				LastFromServer: t.primaryID,
				LastFromName:   t.primaryName,
				LastToServer:   t.standbyID,
				LastToName:     t.standbyName,
				LastLagSeconds: lagSec,
				LastLagBytes:   lagBytes,
				LastOutcome:    "failed",
				LastReason:     reason,
				UpdatedAt:      now,
			})
		})
		h.setFailoverPause(dbID, "failover_failed", reason, changeID, t.standbyID, t.standbyName)
		h.openFailoverAlert(ctx, failoverAlertSpec{
			thing:      "failover-held:" + dbID,
			variant:    "failover_failed",
			severity:   spec.AlertRule_SEVERITY_CRITICAL,
			dbID:       dbID,
			svcName:    svcName,
			serverID:   t.primaryID,
			serverName: t.primaryName,
			where:      t.standbyName,
			changeID:   changeID,
			title:      fmt.Sprintf("Automatic failover for %s failed", svcName),
			detail:     fmt.Sprintf("Automatic failover from %s to %s failed: %s Writes are failing until %s recovers or you review Promote replica.", t.primaryName, t.standbyName, reason, t.primaryName),
		})
	}
}

type failoverAlertSpec struct {
	thing       string
	variant     string
	severity    spec.AlertRule_Severity
	dbID        string
	svcName     string
	serverID    string
	serverName  string
	where       string
	changeID    string
	lagSecValue int32
	title       string
	detail      string
}

func (h *Handler) openFailoverAlert(ctx context.Context, a failoverAlertSpec) {
	if h.db == nil {
		return
	}
	factsJSON, err := json.Marshal(alerts.Facts{
		Variant: a.variant,
		Server:  a.serverName,
		Where:   a.where,
		Value:   a.lagSecValue,
		Change:  a.changeID,
	})
	if err != nil {
		return
	}
	now := h.now()
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		existing, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, a.thing)
		if err == nil {
			if existing.Title == a.title && existing.Detail == a.detail {
				return nil
			}
			if err := tx.ResolveAlert(ctx, existing.ID, now, "superseded", false); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.OpenAlert(ctx, store.Alert{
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
		})
	})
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

func (h *Handler) resolveFailoverAlert(ctx context.Context, thing string) {
	if h.db == nil {
		return
	}
	now := h.now()
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		existing, err := tx.OpenAlertFor(ctx, store.DatabaseFailoverAlertRule, thing)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
		return tx.ResolveAlert(ctx, existing.ID, now, "recovered", false)
	})
}

func (h *Handler) resolveRecoveredFailoverAlerts(ctx context.Context, streamingDBs, allDBIDs map[string]bool) {
	if h.db == nil {
		return
	}
	now := h.now()
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		open, err := tx.OpenAlerts(ctx)
		if err != nil {
			return err
		}
		for i := range open {
			a := &open[i]
			if a.RuleID != store.DatabaseFailoverAlertRule {
				continue
			}
			if dbID, ok := strings.CutPrefix(a.Thing, "failover-completed:"); ok {
				if streamingDBs[dbID] || !allDBIDs[dbID] {
					if err := tx.ResolveAlert(ctx, a.ID, now, "recovered", false); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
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
	if st != nil && st.promoting {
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
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.RecordEvent(ctx, store.Event{
				ID:      id.New(id.Event),
				At:      h.now(),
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
	status := h.buildFailoverStatus(ctx, p, engine, rows, nil, meshEnabled)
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
	if engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return nil, replicaProblem("failover_engine_unsupported", "Automatic failover rebuild currently supports PostgreSQL")
	}

	rows, err := h.replicas(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	var retired *replicaStoreRow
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
	if retired == nil {
		return nil, replicaProblem("failover_no_retired_primary", "There is no retired primary server to rebuild as a replica")
	}

	targetID := retired.spec.GetPrimaryServer()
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
	if fence := h.fenceOutcome(ctx, retired.spec); fence.State != "fenced" {
		return nil, replicaProblem("failover_old_primary_not_fenced", fmt.Sprintf("Wait for Dockwell to finish fencing the old primary data on %s before rebuilding it as a replica", targetName))
	}

	candidates, enabled, err := h.replicaCandidates(ctx, p)
	if err != nil {
		return nil, h.fail(ctx, err)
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
		return nil, replicaProblem("replica_unpinned_image", "The primary has no supported pinned PostgreSQL image. Deploy a supported official image by digest before rebuilding a replica")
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

	source, err := h.replicaCall(ctx, primaryID, p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, replica, "")
	if err != nil {
		return nil, replicaProblem("replica_primary_unready", fmt.Sprintf("The primary cannot start replication. %s", err))
	}
	if source.GetMajor() != replica.GetMajor() || source.GetImage() != image {
		return nil, replicaProblem("replica_version_mismatch", "The primary's running image differs from the reviewed image. Deploy the intended database major and try again")
	}
	if !source.GetReviewsWalRetention() {
		return nil, replicaAgentOutdated(primaryID, primaryName)
	}
	replica.PrimaryAddress, replica.PrimaryContainer, replica.Port = source.GetAddress(), source.GetContainer(), source.GetPort()
	replica.PrimaryVolume, replica.PrimaryVolumeCreated = source.GetPrimaryVolume(), source.GetPrimaryVolumeCreated()
	if replica.PrimaryVolume == "" {
		return nil, replicaProblem("replica_primary_unready", "The primary did not report a managed volume. Check its storage and update its agent")
	}
	replica.WalLimitMib = source.GetWalLimitMib()
	if replica.WalLimitMib == 0 || source.CurrentRetention == nil {
		return nil, replicaProblem("replica_primary_unready", "The primary did not report a bounded WAL budget. Check its storage and update its agent")
	}
	reviewedCap := source.GetCurrentRetention()
	replica.ReviewedWalCapMib = &reviewedCap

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
			Message: fmt.Sprintf("Seed a fresh standby on %s from %s into a new volume. The fenced old data volume on %s is kept for 7 days.", targetName, primaryName, targetName),
		},
		postgresRetentionNote(ref, primaryName, source),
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
		if err := h.checkFailoverAgent(primaryID, primaryName); err != nil {
			return nil, err
		}
		if err := h.checkFailoverAgent(targetID, targetName); err != nil {
			return nil, err
		}

		storedState, recentOutage, autoReboot, err := h.failoverPreflightDB(ctx, p.db.GetId(), primaryID, targetID)
		if err != nil {
			return nil, h.fail(ctx, err)
		}
		maxAgentGen, mismatch := h.checkFailoverGenerationAgreement(p.db.GetId(), primaryID, targetID, nil, storedState)
		if mismatch {
			return nil, replicaProblem("failover_restore_mismatch", "An agent holds a newer failover generation or local fence for this database than this control server's record")
		}

		savedPolicy := p.spec.GetDatabaseFailover()
		mode := m.GetMode()
		if mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED {
			mode = savedPolicy.GetMode()
		}
		if mode == spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_UNSPECIFIED {
			mode = spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC
		}
		if mode != spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC {
			return nil, replicaProblem("failover_mode_unsupported", "Synchronous automatic failover is planned in a later update. Choose asynchronous failover")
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

		nextGen := max(storedState.Generation, maxRepGen, maxAgentGen) + 1
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, h.fail(ctx, err)
		}
		replica.AutomaticFailover = true
		replica.FailoverGeneration = nextGen
		replica.FailoverLeaseKey = key

		nextSvc := proto.CloneOf(p.spec)
		nextSvc.Revisions = nil
		nextSvc.DatabaseFailover = &spec.DatabaseFailover{
			Enabled:       true,
			Mode:          mode,
			WaitSeconds:   waitSec,
			MaxLagSeconds: maxLagSec,
		}
		extra = append(extra, revision.Edit{
			Ref:                  p.ref,
			Spec:                 nextSvc,
			Base:                 p.revision,
			Servers:              []string{primaryID},
			SetsDatabaseFailover: true,
		})

		notes = append(notes,
			revision.Note{
				Reason:  "database_failover_async",
				Ref:     p.ref,
				Message: fmt.Sprintf("Asynchronous failover can lose up to %d s of uncommitted or unshipped writes if %s stops suddenly. Failing over does not re-arm automatically.", maxLagSec, primaryName),
			},
			revision.Note{
				Reason:  "database_failover_agent_stop",
				Ref:     p.ref,
				Message: fmt.Sprintf("Stopping or uninstalling the Dockwell agent on %s stops renewing the write lease, so %s stops taking connections after 30 s. Turn off automatic failover before stopping the agent.", primaryName, p.ref.Name),
			},
		)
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
