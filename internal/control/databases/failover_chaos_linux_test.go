// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/store"
)

type chaosCase struct {
	name string
	run  func(*chaosStand)
}

const postgresAsyncCoverage = "async-wal-coverage"

var chaosCases = []chaosCase{
	{"partitions", (*chaosStand).partitions},
	{"flapping", (*chaosStand).flapping},
	{"agent-armed", (*chaosStand).crashArmed},
	{"agent-renewing", (*chaosStand).crashRenewing},
	{"agent-fencing", (*chaosStand).crashFencing},
	{"agent-promoting", (*chaosStand).crashPromoting},
	{"control-outage", (*chaosStand).restartAfterPrimaryCut},
	{"control-countdown", (*chaosStand).restartCountdown},
	{"control-revision", (*chaosStand).restartRevision},
	{"control-committed", (*chaosStand).restartCommitted},
	{"rebuild", (*chaosStand).recoverAndRebuild},
	{"over-lag", (*chaosStand).holdExcessLag},
}

func TestDatabaseFailoverChaos(t *testing.T) {
	profile := os.Getenv("CHAOS_FAILOVER")
	if profile == "" {
		t.Skip("set CHAOS_FAILOVER=pr or nightly on the disposable Docker runner")
	}
	if profile != "pr" && profile != "nightly" {
		t.Fatalf("invalid chaos failover profile %q", profile)
	}
	if os.Getenv("DOCKWELL_TEST") != "1" || os.Getenv("CHAOS_HOST_FAULTS") != "1" || os.Geteuid() != 0 {
		t.Fatal("database failover chaos needs DOCKWELL_TEST=1, CHAOS_HOST_FAULTS=1 and root on the disposable Docker runner")
	}
	if os.Getenv("DOCKWELL_TEST_DOCKER") == "" {
		t.Fatal("database failover chaos needs DOCKWELL_TEST_DOCKER on a real Docker host")
	}
	only := os.Getenv("CHAOS_FAILOVER_ONLY")
	if only == "profile" {
		only = ""
	}
	count := 0
	for engineIndex, engine := range chaosEngines {
		var selected []chaosCase
		scenarios := chaosCases
		if engine.postgres() {
			scenarios = append(slices.Clone(scenarios),
				chaosCase{postgresAsyncCoverage, (*chaosStand).postgresAsyncCoverage},
				chaosCase{"control-other-boot", (*chaosStand).restartWithOtherBootEvidence},
			)
		}
		for _, scenario := range scenarios {
			name := engine.name + "/" + scenario.name
			if only != "" && !strings.HasPrefix(name, only) && !strings.HasPrefix(scenario.name, only) {
				continue
			}
			if only == "" && profile == "pr" && !slices.Contains([]string{
				"postgres/partitions", "postgres/control-outage", "postgres/control-countdown", "postgres/control-revision", "postgres/rebuild", "mysql/over-lag", "valkey/agent-promoting",
			}, name) {
				continue
			}
			selected = append(selected, scenario)
		}
		count += len(selected)
		if len(selected) == 0 {
			continue
		}
		t.Run(engine.name, func(t *testing.T) {
			t.Parallel()
			for _, scenario := range selected {
				t.Run(scenario.name, func(t *testing.T) {
					lagSeconds := uint32(chaosLagSeconds)
					if scenario.name == postgresAsyncCoverage {
						lagSeconds = 60
					}
					if scenario.name == "control-outage" {
						lagSeconds = defaultFailoverMaxLagSeconds
					}
					synchronous := engine.postgres() && scenario.name != "over-lag" && scenario.name != postgresAsyncCoverage && scenario.name != "control-outage"
					s := newChaosStand(t, engine, engineIndex, synchronous, lagSeconds)
					scenario.run(s)
				})
			}
		})
	}
	if count == 0 {
		t.Fatalf("CHAOS_FAILOVER_ONLY %q selected no scenarios", only)
	}
}

func (s *chaosStand) keepPrimaryFor(duration time.Duration, allowStall bool) {
	s.t.Helper()
	end := time.Now().Add(duration)
	old := s.replica.PrimaryAddress
	before := s.observation().lastAcknowledged(old)
	lastACK, progressedAt := before, time.Now()
	s.wait("primary-only side of partition for "+duration.String(), duration+5*time.Second, func() bool {
		o := s.observation()
		if o.Decision.Countdown || o.Decision.Promoting || len(o.Changes) != 0 {
			s.t.Fatalf("a partition with a majority started failover: %+v %+v", o.Decision, o.Changes)
		}
		if ack := o.lastAcknowledged(old); ack > lastACK {
			lastACK, progressedAt = ack, time.Now()
		}
		if !allowStall && time.Since(progressedAt) > 10*time.Second {
			s.t.Fatalf("primary stopped acknowledging writes during a partition with a majority: %+v", o.Probe)
		}
		if !time.Now().Before(end) {
			if !allowStall && o.lastAcknowledged(old) <= before {
				s.t.Fatalf("primary made no committed write during the partition: %+v", o.Probe)
			}
			return true
		}
		return false
	})
}

func (s *chaosStand) waitPrimaryWrites() {
	s.t.Helper()
	p := s.replica.PrimaryAddress
	before := s.observation().lastAcknowledged(p)
	s.wait("old primary resumes committing and both grantors confirm fresh evidence", 45*time.Second, func() bool {
		o := s.observation()
		const fresh = (7 * time.Second) / time.Millisecond
		d := o.Decision
		return o.lastAcknowledged(p) > before && o.Leases[chaosPrimary].Valid &&
			d.GrantAgeMS >= 0 && d.GrantAgeMS < int64(fresh) && d.WitnessAgeMS >= 0 && d.WitnessAgeMS < int64(fresh) &&
			d.PeerGrantAgeMS >= 0 && d.PeerGrantAgeMS < int64(fresh) &&
			((!s.syncMode && d.TimedCoverage) || (s.syncMode && d.Sync && d.SyncConfirmedAgeMS >= 0 && d.SyncConfirmedAgeMS < int64(fresh)))
	})
	if len(s.observation().Changes) != 0 {
		s.t.Fatalf("primary recovered through an unexpected revision: %+v", s.observation().Changes)
	}
}

func (s *chaosStand) partitions() {
	s.stage("cut only primary to control for longer than the 30 second lease and 45 second wait")
	s.links(false, true, true)
	s.keepPrimaryFor(49*time.Second, false)
	s.requireCut(true, false)
	s.links(true, true, true)
	s.waitPrimaryWrites()

	s.stage("isolate the replica while the primary retains the control-plane grant")
	s.links(true, false, false)
	s.keepPrimaryFor(49*time.Second, s.syncMode)
	s.requireCut(false, true)
	if s.syncMode {
		s.wait("critical synchronous stall with Resume writes without standby", 70*time.Second, func() bool {
			return s.observation().hasCriticalAlert("failover_sync_stalled")
		})
		if o := s.observation(); len(o.Probe) == 0 || o.Probe[0].OK {
			s.t.Fatalf("synchronous writes acknowledged while the replica was isolated: %+v", o.Probe)
		}
	}
	s.links(true, true, true)
	s.waitPrimaryWrites()

	s.stage("isolate control from both database agents")
	s.links(false, false, true)
	s.keepPrimaryFor(49*time.Second, false)
	s.requireCut(true, true)
	before := s.observation().Decision
	s.links(true, true, true)
	// A grant can arrive before the reconnect Hello that clears the old
	// synchronous confirmation. Wait for both Hellos before using sync again.
	s.wait("control adopts both agents after the cut", 20*time.Second, func() bool {
		d := s.observation().Decision
		return d.PrimaryHellos > before.PrimaryHellos && d.StandbyHellos > before.StandbyHellos
	})
	s.waitPrimaryWrites()
	s.stage("cut the primary off from both grantors")
	s.isolatePrimary()
	s.wait("the isolated primary stops before promotion", 40*time.Second, func() bool {
		old, err := s.docker.InspectContainer(s.t.Context(), s.replica.PrimaryContainer)
		return err == nil && !old.State.Running && s.observation().Leases[chaosPrimary].Expired
	})
	s.expectPromotion()
}

func (s *chaosStand) requireCut(controlPrimary, controlReplica bool) {
	s.t.Helper()
	o := s.observation()
	d := o.Decision
	const stale = failoverCorroborateAfter / time.Millisecond
	if !o.Leases[chaosPrimary].Valid ||
		(controlPrimary && d.GrantAgeMS < int64(stale)) ||
		(controlReplica && d.WitnessAgeMS < int64(stale)) ||
		(!controlPrimary && (d.GrantAgeMS < 0 || d.GrantAgeMS >= int64(stale))) ||
		(!controlReplica && (d.WitnessAgeMS < 0 || d.WitnessAgeMS >= int64(stale) ||
			d.PeerGrantAgeMS < 0 || d.PeerGrantAgeMS >= int64(stale))) {
		s.t.Fatalf("control link cut was not corroborated by lease traffic: %+v, primary lease %+v", d, o.Leases[chaosPrimary])
	}
}

func (s *chaosStand) flapping() {
	s.stage("heal the primary links before its 30 second lease expires")
	s.isolatePrimary()
	start := time.Now()
	s.wait("short isolation ends before the lease expires", 22*time.Second, func() bool {
		o := s.observation()
		if o.Decision.Promoting || len(o.Changes) != 0 {
			s.t.Fatalf("short isolation started promotion: %+v %+v", o.Decision, o.Changes)
		}
		return time.Since(start) >= 20*time.Second
	})
	s.links(true, true, true)
	s.waitPrimaryWrites()

	s.stage("let the old lease fence, then heal before the 45 second failover wait expires")
	s.isolatePrimary()
	s.wait("old lease self-fences before the wait expires", 32*time.Second, func() bool {
		// The write probe can spend seconds timing out on the fenced endpoint.
		// Read the lease directly so probe latency cannot delay healing the links.
		var lease chaosLeaseState
		if !s.readJSON(s.t.Context(), chaosPrimary, "/lease", &lease) || !lease.Expired {
			return false
		}
		s.event("lease_expired", lease)
		return true
	})
	if len(s.observation().Changes) != 0 {
		s.t.Fatal("failover committed before the old lease expired")
	}
	s.links(true, true, true)
	s.waitPrimaryWrites()

	s.stage("let the recovered replication link report fresh primary and standby positions")
	// A fresh grant can precede a new position sample after the old primary
	// restarts. Complete a reporting interval with the writer still active
	// before testing the next outage against the lag bound.
	s.keepPrimaryFor(time.Duration(failoverReportingIntervalSec+2)*time.Second, false)

	s.stage("the next outage outlasts the failover wait")
	s.isolatePrimary()
	s.expectPromotion()
}

func (s *chaosStand) crashArmed() {
	s.stage("SIGKILL an armed primary agent, then restart it within the current lease")
	s.kill(chaosPrimary)
	s.restart(chaosPrimary)
	s.waitPrimaryWrites()
	s.keepPrimaryFor(33*time.Second, false)
}

func (s *chaosStand) crashRenewing() {
	s.stage("SIGKILL after the control grant but before the primary applies that renewal")
	s.armGate(chaosPrimary, "renew")
	s.awaitGate(chaosPrimary, "renew", 10*time.Second)
	endpoint := net.JoinHostPort(s.replica.PrimaryAddress, strconv.FormatUint(uint64(s.engine.port), 10))
	dialer := net.Dialer{Timeout: 650 * time.Millisecond}
	connect := func() error {
		conn, err := dialer.DialContext(s.t.Context(), "tcp4", endpoint)
		if err == nil {
			_ = conn.Close()
		}
		return err
	}
	if err := connect(); err != nil {
		s.t.Fatalf("primary TCP endpoint must be reachable before the kill: %v", err)
	}
	killedAt := time.Now()
	s.killAtGate(chaosPrimary, "renew")
	// Prove the host-facing nftables backstop with connection attempts. A
	// database query can time out for reasons unrelated to the lease.
	connectedLate, consecutiveTimeouts := false, 0
	s.wait("the primary remains running but the kernel expires its lease", 39*time.Second, func() bool {
		if time.Since(killedAt) < 20*time.Second {
			return false
		}
		started := time.Since(killedAt)
		err := connect()
		if err == nil {
			s.event("kernel_expiry_connect", map[string]any{"since_kill_ms": started.Milliseconds(), "connected": true})
			connectedLate = true
			consecutiveTimeouts = 0
			return false
		}
		s.event("kernel_expiry_connect", map[string]any{"since_kill_ms": started.Milliseconds(), "error": err.Error()})
		var networkErr net.Error
		if !connectedLate || !errors.As(err, &networkErr) || !networkErr.Timeout() {
			consecutiveTimeouts = 0
			return false
		}
		consecutiveTimeouts++
		c, err := s.docker.InspectContainer(s.t.Context(), s.replica.PrimaryContainer)
		if err != nil || !c.State.Running {
			s.t.Fatalf("the primary container must stay running through kernel lease expiry: %v", err)
		}
		return consecutiveTimeouts >= 3
	})
	s.restart(chaosPrimary)
	s.waitPrimaryWrites()
}

func (s *chaosStand) crashFencing() {
	s.stage("SIGKILL the fencing primary agent after dropping the active kernel element")
	s.armGate(chaosPrimary, "fence")
	s.isolatePrimary()
	s.awaitGate(chaosPrimary, "fence", 34*time.Second)
	s.killAtGate(chaosPrimary, "fence")
	s.expectPromotion()
	s.links(true, true, true)
	s.restart(chaosPrimary)
	s.waitOldPrimaryFenced()
}

func (s *chaosStand) crashPromoting() {
	s.stage("SIGKILL the replica agent after promoting Docker data, before it returns the result")
	s.armGate(chaosReplica, "promote-reply")
	s.isolatePrimary()
	s.awaitGate(chaosReplica, "promote-reply", 110*time.Second)
	hellos := s.observation().Decision.StandbyHellos
	s.killAtGate(chaosReplica, "promote-reply")
	s.restart(chaosReplica)
	s.wait("control plane receives the replacement standby agent's Hello", 20*time.Second, func() bool {
		return s.observation().Decision.StandbyHellos > hellos
	})
	s.expectPromotion()
}

func (s *chaosStand) restartAfterPrimaryCut() {
	clock, bootID := failoverBootClock()
	s.wait("a fresh checkpoint covering writes received by the standby", 40*time.Second, func() bool {
		var evidence savedPrimaryEvidence
		ctx := s.t.Context()
		err := s.db.View(ctx, func(tx *store.Tx) error {
			raw, err := tx.DatabaseFailoverEvidence(ctx, chaosDatabase)
			if err != nil {
				return err
			}
			return json.Unmarshal([]byte(raw), &evidence)
		})
		if err != nil || evidence.Boot != bootID || len(evidence.Positions) == 0 {
			return false
		}
		now := clock()
		head := evidence.Positions[len(evidence.Positions)-1]
		return now.Sub(evidence.GrantAt) <= 2*time.Second && now.Sub(head.At) <= 10*time.Second &&
			now.Sub(evidence.StreamingAt) <= 10*time.Second && s.observation().Decision.TimedCoverage
	})
	s.stage("SIGKILL the control plane immediately after cutting primary links")
	s.isolatePrimary()
	s.kill(chaosControl)
	s.restart(chaosControl)
	s.verifyStartupHold()
	s.expectMissingWrites = true
	s.expectPromotion()
}

func (s *chaosStand) restartCountdown() {
	s.stopControlDuringCountdown()
	s.restart(chaosControl)
	s.verifyStartupHold()
	s.wait("restarted control plane holds when replication evidence predates the possible last grant", 65*time.Second, func() bool {
		o := s.observation()
		if o.Decision.Countdown || o.Decision.Promoting || len(o.Changes) != 0 {
			s.t.Fatalf("control plane attempted a promotion with a stale checkpoint: %+v %+v", o.Decision, o.Changes)
		}
		return o.Decision.Held && o.hasCriticalAlert("failover_held_back")
	})
}

func (s *chaosStand) restartWithOtherBootEvidence() {
	s.stopControlDuringCountdown()
	ctx := s.t.Context()
	if err := s.db.Update(ctx, func(tx *store.Tx) error {
		raw, err := tx.DatabaseFailoverEvidence(ctx, chaosDatabase)
		if err != nil {
			return err
		}
		var saved savedPrimaryEvidence
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			return err
		}
		saved.Boot = "previous-boot"
		encoded, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		return tx.SaveDatabaseFailoverEvidence(ctx, chaosDatabase, string(encoded))
	}); err != nil {
		s.t.Fatal(err)
	}
	s.restart(chaosControl)
	s.verifyStartupHold()
	s.wait("restarted control plane holds failover when primary evidence is from another boot", 65*time.Second, func() bool {
		o := s.observation()
		if o.Decision.Countdown || o.Decision.Promoting || len(o.Changes) != 0 {
			s.t.Fatalf("control plane attempted a promotion with evidence from another boot: %+v %+v", o.Decision, o.Changes)
		}
		return o.Decision.Held && o.Decision.Pause == "failover_lag_unknown" && o.hasCriticalAlert("failover_held_back")
	})
}

func (s *chaosStand) stopControlDuringCountdown() {
	s.stage("SIGKILL the control plane during the failover countdown")
	s.isolatePrimary()
	s.wait("live failover countdown with replication evidence too old for restart", 44*time.Second, func() bool {
		var live chaosCoordinatorState
		return s.readJSON(s.t.Context(), chaosControl, "/decision", &live) && live.Countdown && !live.Promoting &&
			live.GrantAgeMS > failoverWALSampleStaleWindow.Milliseconds()
	})
	s.kill(chaosControl)
}

func (s *chaosStand) verifyStartupHold() {
	s.t.Helper()
	var sawHold bool
	s.wait("restarted control plane observes its startup hold", failoverStartupMinHold+10*time.Second, func() bool {
		changes, _ := s.durableEvidence(s.t.Context())
		var live chaosCoordinatorState
		if !s.readJSON(s.t.Context(), chaosControl, "/decision", &live) {
			return false
		}
		if live.StartupHoldMS == 0 {
			if !sawHold {
				s.t.Fatal("the restarted control plane did not report an active startup hold")
			}
			return true
		}
		sawHold = true
		if live.Countdown || live.Promoting || len(changes) != 0 {
			s.t.Fatalf("control plane started a promotion with %d ms of startup hold left: %+v %+v", live.StartupHoldMS, live, changes)
		}
		return false
	})
}

func (s *chaosStand) restartRevision() {
	s.stage("SIGKILL the control plane after committing the promotion revision, before dispatching PROMOTE")
	s.armGate(chaosControl, "revision")
	s.isolatePrimary()
	s.awaitGate(chaosControl, "revision", 110*time.Second)
	changes, _ := s.durableEvidence(s.t.Context())
	if !chaosHasChangeState(changes, store.ChangeApplying) {
		s.t.Fatalf("promotion must be recorded as applying for Engine.Resume: %+v", changes)
	}
	s.killAtGate(chaosControl, "revision")
	s.restart(chaosControl)
	s.expectPromotion()
}

func (s *chaosStand) restartCommitted() {
	s.stage("SIGKILL the control plane after the change applies and before it records the outcome")
	s.armGate(chaosControl, "outcome")
	s.isolatePrimary()
	s.awaitGate(chaosControl, "outcome", 110*time.Second)
	changes, alerts := s.durableEvidence(s.t.Context())
	record, err := s.readLagBound()
	if err != nil || !chaosHasChangeState(changes, store.ChangeApplied) || record.LastChangeID != "" ||
		slices.ContainsFunc(alerts, func(a chaosAlert) bool { return a.Variant == "failover_completed" }) {
		s.t.Fatalf("expected an applied change without a completion outcome or alert: changes=%+v record=%+v alerts=%+v err=%v", changes, record, alerts, err)
	}
	s.killAtGate(chaosControl, "outcome")
	s.restart(chaosControl)
	s.expectPromotion()
}

func (s *chaosStand) isolatePrimary() {
	s.links(false, true, false)
}

func (s *chaosStand) promotionApplied() bool {
	return chaosHasChangeState(s.observation().Changes, store.ChangeApplied)
}

func chaosHasChangeState(changes []chaosChange, state string) bool {
	return slices.ContainsFunc(changes, func(ch chaosChange) bool {
		return ch.State == state && ch.AutomaticFailover
	})
}

func (o chaosEvidence) hasCriticalAlert(variant string) bool {
	return slices.ContainsFunc(o.Alerts, func(a chaosAlert) bool {
		return a.Variant == variant && a.Subject == chaosDatabase && a.Severity == int32(spec.AlertRule_SEVERITY_CRITICAL)
	})
}

func (s *chaosStand) newPrimaryWritable() bool {
	o := s.observation()
	for _, w := range o.Probe {
		if w.Address == s.replica.ReplicaAddress && w.OK {
			return true
		}
	}
	return false
}

func (s *chaosStand) expectPromotion() {
	s.t.Helper()
	s.expectPromotionWithMode(s.syncMode)
}

func (s *chaosStand) expectPromotionWithMode(wantSync bool) {
	s.t.Helper()
	s.wait("automatic promotion finishes with writes on the replica only", 115*time.Second, func() bool {
		return s.promotionApplied() && s.newPrimaryWritable()
	})
	s.verifyPromotion(wantSync)
}

func (s *chaosStand) verifyPromotion(wantSync bool) {
	s.t.Helper()
	var record store.DatabaseFailoverState
	s.wait("durable failover outcome", 75*time.Second, func() bool {
		record, _ = s.readLagBound()
		return record.LastOutcome == "promoted" && record.LastToServer == chaosReplica
	})
	if record.Generation != s.replica.GetFailoverGeneration()+1 {
		s.t.Fatalf("unexpected promotion generation %d: %+v", record.Generation, record)
	}
	if record.LastSyncMode != wantSync {
		s.t.Fatalf("expected synchronous promotion=%v, got %+v", wantSync, record)
	}
	if !record.LastSyncMode && (record.LastLagSeconds > int64(s.maxLagSeconds) || record.LastLagBytes > chaosLagBytes && s.engine.cache()) {
		s.t.Fatalf("promotion breached the reviewed lag bound: %+v", record)
	}
	if err := s.db.View(s.t.Context(), func(tx *store.Tx) error {
		retired, err := tx.DatabaseRetiredCopy(s.t.Context(), "vol_primary")
		if err != nil {
			return err
		}
		if retired.DatabaseID != chaosDatabase || retired.ServerID != chaosPrimary || retired.Slot != s.replica.GetSlot() {
			return fmt.Errorf("retired copy belongs to the wrong placement: %+v", retired)
		}
		evidence, err := tx.DatabaseFailoverEvidence(s.t.Context(), chaosDatabase)
		if err != nil {
			return err
		}
		if evidence != "" {
			return errors.New("promotion kept the old write evidence")
		}
		return nil
	}); err != nil {
		s.t.Fatal(err)
	}
	s.checkAcknowledgedWrites(record.LastLossBoundSeconds, record.LastSyncMode)
	s.event("promotion", record)
}

func (s *chaosStand) postgresAsyncCoverage() {
	s.stage("cut PostgreSQL replication while the control server still grants writes")
	s.links(true, true, false)
	s.keepPrimaryFor(21*time.Second, false)
	s.stage("isolate the primary and promote using an older covered WAL sample")
	s.expectMissingWrites = true
	s.isolatePrimary()
	s.expectPromotion()
	if row, err := s.readLagBound(); err != nil || row.LastLagBytes <= 0 {
		s.t.Fatalf("expected the lag check to use an older covered WAL sample, got %+v, %v", row, err)
	}
}

func (s *chaosStand) waitOldPrimaryFenced() {
	s.t.Helper()
	s.wait("old primary stays fenced when its server returns", 40*time.Second, func() bool {
		_, err := s.docker.InspectContainer(s.t.Context(), s.replica.PrimaryContainer)
		if !docker.IsNotFound(err) {
			return false
		}
		return s.db.View(s.t.Context(), func(tx *store.Tx) error {
			receipt, err := tx.GetSetting(s.t.Context(), replicaFenceKey(s.replica))
			if err == nil && string(receipt) != "fenced" {
				return store.ErrNotFound
			}
			return err
		}) == nil
	})
}

func (s *chaosStand) recoverAndRebuild() {
	s.stage("lose a server with no workloads")
	ctx := s.t.Context()
	if err := s.db.Update(ctx, func(tx *store.Tx) error {
		return tx.CreateServer(ctx, store.Server{ID: chaosEmpty, Name: "empty", CertSerial: chaosEmpty, CreatedAt: time.Now(), CertNotAfter: time.Now()})
	}); err != nil {
		s.t.Fatal(err)
	}
	removed := &v1.Change{}
	s.controlRPC("/remove-empty", nil, removed)
	before := s.observation().lastAcknowledged(s.replica.PrimaryAddress)
	s.wait("the empty server is removed while the primary commits", 15*time.Second, func() bool {
		o := s.observation()
		ch, found := findChaosChange(o.Changes, removed.GetId())
		return found && ch.State == store.ChangeApplied && o.lastAcknowledged(s.replica.PrimaryAddress) > before
	})

	s.stage("lose the primary server and promote")
	s.isolatePrimary()
	s.kill(chaosPrimary)
	s.expectPromotion()
	s.stage("return the old server, retire its fenced data and rebuild")
	s.links(true, true, true)
	s.restart(chaosPrimary)
	s.waitOldPrimaryFenced()
	s.armGate(chaosPrimary, "reject-seed")
	s.stage("interrupt the first rebuild seed")
	req := &v1.RebuildDatabaseReplicaRequest{Id: chaosDatabase, Server: chaosPrimary, RearmFailover: true}
	failed := &v1.RebuildDatabaseReplicaResponse{}
	s.controlRPC("/rebuild", req, failed)
	s.wait("interrupted seed fails its change and leaves the surviving primary writable", 70*time.Second, func() bool {
		ch, found := findChaosChange(s.observation().Changes, failed.GetChange().GetId())
		return found && ch.State == store.ChangeFailed && s.newPrimaryWritable()
	})
	s.stage("seed the retired server again and rearm")
	res := &v1.RebuildDatabaseReplicaResponse{}
	s.controlRPC("/rebuild", req, res)
	s.wait("rebuild revision applies and a fresh standby is rearmed", 135*time.Second, func() bool {
		o := s.observation()
		rebuild, found := findChaosChange(o.Changes, res.GetChange().GetId())
		if found && rebuild.State == store.ChangeFailed {
			s.t.Fatalf("Rebuild as replica failed: %s", rebuild.Error)
		}
		return found && rebuild.State == store.ChangeApplied && o.Leases[chaosReplica].Valid &&
			o.Leases[chaosPrimary].Armed && o.Leases[chaosPrimary].Generation > s.replica.GetFailoverGeneration()+1
	})
	if _, err := s.docker.InspectVolume(ctx, s.replica.PrimaryVolume); err != nil {
		s.t.Fatalf("rebuild did not retain the fenced old volume: %v", err)
	}
	s.wait("new primary writes continue after rebuild and rearm", 30*time.Second, s.newPrimaryWritable)
}

func findChaosChange(changes []chaosChange, id string) (chaosChange, bool) {
	for _, ch := range changes {
		if ch.ID == id {
			return ch, true
		}
	}
	return chaosChange{}, false
}

func (s *chaosStand) holdExcessLag() {
	s.stage("create sustained replication lag above the reviewed bound while the primary still commits")
	if s.engine.cache() {
		s.links(true, true, false)
		query := `EVAL "return redis.call('SET','chaos-lag',string.rep('x',2097152))" 0`
		if got, err := s.query(s.t.Context(), s.replica.PrimaryAddress, query); err != nil || got != "OK" {
			s.t.Fatalf("inject cache lag: %q, %v", got, err)
		}
	} else {
		s.links(true, true, false)
	}
	// Keep real writes running for at least two primary samples and a renewal.
	// PostgreSQL needs two unreceived samples to measure time above the limit.
	window := 23 * time.Second
	if s.engine.postgres() {
		window = 30 * time.Second
	}
	s.keepPrimaryFor(window, false)
	s.isolatePrimary()
	s.wait("coordinator holds back an over-lagged standby", 75*time.Second, func() bool {
		o := s.observation()
		if o.Decision.Countdown || o.Decision.Promoting || len(o.Changes) != 0 {
			s.t.Fatalf("over-lagged standby entered promotion: %+v %+v", o.Decision, o.Changes)
		}
		return o.Decision.Held && o.Decision.Pause == "failover_lag_exceeded"
	})
	if o := s.observation(); o.Leases[chaosReplica].Vetoed != 0 {
		s.t.Fatalf("over-lagged standby vetoed the primary: %+v", o.Leases)
	}
	s.links(true, true, true)
	s.waitPrimaryWrites()
}
