// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	failoverEvidenceVersion  = 2
	failoverEvidenceMaxAge   = time.Minute
	failoverEvidenceMaxSize  = 1 << 20
	failoverEvidenceInterval = 2 * database.FailoverRenewInterval
)

type failoverEvidenceKey struct {
	Primary, Standby, Slot, CopyID string
	ServiceChange, CopyChange      string
	ServiceRevision, CopyRevision  int
	Generation                     uint64
	Engine                         spec.ReplicaEngine
	Mode                           spec.DatabaseFailoverMode
}

func primaryEvidenceKey(rep *spec.PostgresReplica, policy *spec.DatabaseFailover, service, copyRow store.Resource) failoverEvidenceKey {
	return failoverEvidenceKey{
		Primary: rep.GetPrimaryServer(), Standby: rep.GetServer(), Slot: rep.GetSlot(), Generation: rep.GetFailoverGeneration(),
		ServiceChange: service.ChangeID, CopyChange: copyRow.ChangeID, CopyID: copyRow.ID,
		ServiceRevision: service.Revision, CopyRevision: copyRow.Revision,
		Engine: rep.GetEngine(), Mode: policy.GetMode(),
	}
}

func (k failoverEvidenceKey) sameReplicationAs(other failoverEvidenceKey) bool {
	return k.Generation == other.Generation && k.Engine == other.Engine &&
		k.Primary == other.Primary && k.Standby == other.Standby && k.Slot == other.Slot
}

func (t *armedFailoverTarget) evidenceKey() failoverEvidenceKey {
	return primaryEvidenceKey(t.replica, t.service.GetDatabaseFailover(), t.serviceRow, t.replicaRow)
}

type savedPrimaryEvidence struct {
	Version int
	Boot    string
	Key     failoverEvidenceKey

	GrantAt, StreamingAt, StopPendingAt time.Time `json:",omitzero"`
	SyncSince, SyncAt                   time.Time `json:",omitzero"`
	SyncFlushLSN                        string    `json:",omitempty"`
	Grants                              []savedFailoverGrant
	Positions                           []savedFailoverPosition
}

type savedFailoverGrant struct {
	Nonce []byte
	Sent  int64
	At    time.Time
}

type savedFailoverPosition struct {
	At    time.Time
	Timed bool
	WAL   uint64                      `json:",omitempty"`
	GTIDs *string                     `json:",omitempty"`
	Cache *savedFailoverCachePosition `json:",omitempty"`
}

type savedFailoverCachePosition struct {
	Stream       string
	Offset       *int64
	PendingBytes *int64
	AckAge       *int64
	BacklogBytes int64
}

func (f *failoverRuntime) encodePrimaryEvidence(key failoverEvidenceKey, st *failoverDBState, timed bool) (string, error) {
	if f.bootID == "" {
		return "", nil
	}
	e := savedPrimaryEvidence{
		Version: failoverEvidenceVersion, Boot: f.bootID, Key: key,
		GrantAt: st.lastGrantAt, StreamingAt: st.lastStreamingAt, StopPendingAt: st.primaryStopPendingAt,
	}
	if timed && !st.lastSyncConfirmedAt.IsZero() && st.lastSyncConfirmedAt.Equal(st.lastPrimaryWALAt) {
		e.SyncSince, e.SyncAt = st.syncConfirmedSince, st.lastSyncConfirmedAt
		e.SyncFlushLSN = st.lastReplicaFlushLSN
	}
	for _, grant := range st.renewalTiming.grants {
		if st.lastGrantAt.Sub(grant.at) > failoverLeaseWindow {
			continue
		}
		e.Grants = append(e.Grants, savedFailoverGrant{Nonce: grant.nonce[:], Sent: grant.sent, At: grant.at})
	}
	cutoff := st.lastGrantAt.Add(-st.evidenceLimit)
	for _, sample := range recentEvidencePositions(st.engineLag.wal, cutoff, func(s failoverWALSample) time.Time { return s.at }) {
		e.Positions = append(e.Positions, savedFailoverPosition{At: sample.at, Timed: sample.timed, WAL: sample.lsn})
	}
	for _, sample := range recentEvidencePositions(st.engineLag.gtids, cutoff, func(s failoverGTIDSample) time.Time { return s.at }) {
		e.Positions = append(e.Positions, savedFailoverPosition{At: sample.at, Timed: sample.timed, GTIDs: new(sample.gtid)})
	}
	for _, sample := range recentEvidencePositions(st.engineLag.caches, cutoff, func(s failoverCacheSample) time.Time { return s.at }) {
		r := sample.reading
		e.Positions = append(e.Positions, savedFailoverPosition{At: sample.at, Timed: sample.timed, Cache: &savedFailoverCachePosition{
			Stream: r.GetCacheReplId(), Offset: r.CachePrimaryOffset, PendingBytes: r.CachePendingBytes,
			AckAge: r.CacheAckAgeSeconds, BacklogBytes: r.GetCacheBacklogBytes(),
		}})
	}
	raw, err := json.Marshal(e)
	if len(raw) > failoverEvidenceMaxSize {
		// Remove the old checkpoint when the current one cannot be retained.
		return "", nil
	}
	return string(raw), err
}

// Keep the last sample before the window to establish covered WAL or GTIDs.
// If all samples are older, keep the newest so the lag check can report its age.
func recentEvidencePositions[T any](samples []T, cutoff time.Time, at func(T) time.Time) []T {
	first := 0
	for first+1 < len(samples) && at(samples[first+1]).Before(cutoff) {
		first++
	}
	return samples[first:]
}

func (f *failoverRuntime) decodePrimaryEvidence(encoded string, key failoverEvidenceKey) (savedPrimaryEvidence, bool) {
	var e savedPrimaryEvidence
	if f.bootID == "" || encoded == "" || len(encoded) > failoverEvidenceMaxSize || json.Unmarshal([]byte(encoded), &e) != nil ||
		e.Version != failoverEvidenceVersion || e.Boot != f.bootID || e.Key != key ||
		e.GrantAt.IsZero() || e.GrantAt.After(f.startedAt) || f.startedAt.Sub(e.GrantAt) > failoverEvidenceMaxAge {
		return savedPrimaryEvidence{}, false
	}
	var previous time.Time
	for _, sample := range e.Positions {
		if sample.At.IsZero() || sample.At.Before(previous) || sample.At.After(e.GrantAt) {
			return savedPrimaryEvidence{}, false
		}
		if (sample.Cache != nil) != database.ReplicaCache(key.Engine) ||
			(sample.GTIDs != nil) != database.ReplicaSQL(key.Engine) {
			return savedPrimaryEvidence{}, false
		}
		previous = sample.At
	}
	if len(e.Grants) > recentFailoverGrants || e.SyncSince.IsZero() != e.SyncAt.IsZero() || e.SyncSince.After(e.SyncAt) || e.SyncAt.After(e.GrantAt) ||
		e.StreamingAt.After(f.startedAt) || e.StopPendingAt.After(e.GrantAt) {
		return savedPrimaryEvidence{}, false
	}
	for _, grant := range e.Grants {
		if len(grant.Nonce) != 16 || grant.At.IsZero() || grant.At.After(e.GrantAt) || grant.Sent < 0 {
			return savedPrimaryEvidence{}, false
		}
	}
	return e, true
}

// restorePrimaryEvidenceLocked leaves Hello and witness state live. In particular,
// the expiry of a peer grant is always checked with the surviving standby.
func (f *failoverRuntime) restorePrimaryEvidenceLocked(st *failoverDBState, key failoverEvidenceKey, encoded string) {
	if st.evidenceLoaded || !st.lastGrantAt.IsZero() {
		return
	}
	st.evidenceLoaded = true
	e, ok := f.decodePrimaryEvidence(encoded, key)
	if !ok {
		return
	}
	st.recoveredEvidence = &key
	st.lastGrantAt, st.lastGrantGen = e.GrantAt, key.Generation
	st.primaryStopPendingAt = e.StopPendingAt
	if e.StreamingAt.After(st.lastStreamingAt) {
		st.lastStreamingAt, st.hasStreamingSample = e.StreamingAt, true
	}
	if !st.recoveredSyncInvalidated {
		st.syncConfirmedSince, st.lastSyncConfirmedAt = e.SyncSince, e.SyncAt
		st.recoveredSyncFlushLSN = e.SyncFlushLSN
	}
	st.renewalTiming = failoverRenewalTiming{generation: key.Generation}
	for _, g := range e.Grants {
		st.renewalTiming.grants = append(st.renewalTiming.grants, failoverGrantTiming{nonce: [16]byte(g.Nonce), sent: g.Sent, at: g.At})
	}
	st.engineLag = engineLagTelemetry{generation: key.Generation}
	for _, sample := range e.Positions {
		st.engineLag.at = sample.At
		switch {
		case sample.Cache != nil:
			p := sample.Cache
			r := &agentv1.DatabaseLeaseRenew{
				CacheReplId: p.Stream, CachePrimaryOffset: p.Offset,
				CachePendingBytes: p.PendingBytes, CacheAckAgeSeconds: p.AckAge, CacheBacklogBytes: p.BacklogBytes,
			}
			st.engineLag.caches = append(st.engineLag.caches, failoverCacheSample{at: sample.At, reading: r, timed: sample.Timed})
			st.engineLag.cache = r
		case sample.GTIDs != nil:
			st.engineLag.gtids = append(st.engineLag.gtids, failoverGTIDSample{at: sample.At, gtid: *sample.GTIDs, timed: sample.Timed})
		default:
			st.engineLag.wal = append(st.engineLag.wal, failoverWALSample{at: sample.At, lsn: sample.WAL, timed: sample.Timed})
		}
	}
}

func (h *Handler) restorePrimaryEvidence(ctx context.Context, t *armedFailoverTarget) error {
	dbID := t.replica.GetDatabaseId()
	f := h.failover
	f.mu.Lock()
	st := f.dbLocked(dbID)
	needed := !st.evidenceLoaded && st.lastGrantAt.IsZero()
	f.mu.Unlock()
	if !needed {
		return nil
	}
	return h.db.View(ctx, func(tx *store.Tx) error {
		evidence, err := tx.DatabaseFailoverEvidence(ctx, dbID)
		if err != nil {
			return err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.restorePrimaryEvidenceLocked(st, t.evidenceKey(), evidence)
		return nil
	})
}

// A restarted coordinator checks that the surviving standby actually has
// the position the primary last reported as flushed there.
func recoveredSyncCovers(flush, received string) bool {
	floor, floorOK := parsePostgresLSN(flush)
	position, positionOK := parsePostgresLSN(received)
	return floorOK && positionOK && position >= floor
}

func clearSavedSyncEvidence(ctx context.Context, tx *store.Tx, dbID string) error {
	raw, err := tx.DatabaseFailoverEvidence(ctx, dbID)
	if err != nil || raw == "" {
		return err
	}
	var e savedPrimaryEvidence
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return tx.SaveDatabaseFailoverEvidence(ctx, dbID, "")
	}
	if e.SyncAt.IsZero() {
		return nil
	}
	e.SyncSince, e.SyncAt, e.SyncFlushLSN = time.Time{}, time.Time{}, ""
	evidence, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return tx.SaveDatabaseFailoverEvidence(ctx, dbID, string(evidence))
}

func (h *Handler) runFailoverEvidence(ctx context.Context) {
	ticker := time.NewTicker(failoverCoordinatorTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.flushPrimaryEvidence(ctx)
		}
	}
}

func (h *Handler) flushPrimaryEvidence(ctx context.Context) {
	f := h.failover
	f.mu.Lock()
	now := f.nowMono()
	var pending []string
	for id, st := range f.dbs {
		if f.evidenceDue(st, now) {
			pending = append(pending, id)
		}
	}
	f.mu.Unlock()
	for _, id := range pending {
		if ctx.Err() != nil {
			return
		}
		h.flushDatabaseEvidence(ctx, id)
	}
}

func (f *failoverRuntime) evidenceDue(st *failoverDBState, now time.Time) bool {
	if f.bootID == "" || st.evidenceKey.Generation == 0 || st.lastGrantAt.IsZero() ||
		st.lastGrantAt.Equal(st.lastSavedGrant) || now.Before(st.evidenceRetryAt) ||
		now.Sub(st.lastGrantAt) > failoverEvidenceMaxAge {
		return false
	}
	interval := failoverEvidenceInterval
	if !st.lastPeerRecent {
		// The standby cannot corroborate later grants while it is away.
		// Checkpoint each normal renewal while only the control server grants.
		interval = database.FailoverRenewInterval - failoverCoordinatorTick
	}
	// Save a revoked synchronous confirmation on the next tick. If a
	// checkpoint was in flight, its older grant leaves this change due.
	return st.syncInvalidatedAt.After(st.lastSavedGrant) ||
		st.lastGrantAt.Sub(st.lastSavedGrant) >= interval ||
		// Save the final grant when renewals go quiet, before corroborating
		// the outage, even if it fell inside the normal write interval.
		now.Sub(st.lastGrantAt) >= database.FailoverRenewInterval+failoverCoordinatorTick
}

func (h *Handler) flushDatabaseEvidence(ctx context.Context, dbID string) {
	ctx, cancel := context.WithTimeout(ctx, database.FailoverRenewTimeout)
	defer cancel()
	f := h.failover
	f.mu.Lock()
	st := f.dbLocked(dbID)
	if !f.evidenceDue(st, f.nowMono()) {
		f.mu.Unlock()
		return
	}
	snapshot := *st
	snapshot.engineLag = st.engineLag.snapshot()
	snapshot.renewalTiming.grants = slices.Clone(st.renewalTiming.grants)
	f.mu.Unlock()

	key := snapshot.evidenceKey
	raw, err := f.encodePrimaryEvidence(key, &snapshot, snapshot.lastRenewalTimed)
	if err != nil {
		return
	}
	var saved, obsolete bool
	err = h.db.Update(ctx, func(tx *store.Tx) error {
		// A Hello or a failed sync reading may have changed the proof
		// while this checkpoint was waiting on the store.
		f.mu.Lock()
		current := st.evidenceKey == key && (snapshot.syncConfirmedSince.IsZero() ||
			snapshot.syncConfirmedSince.Equal(st.syncConfirmedSince))
		f.mu.Unlock()
		if !current {
			return nil
		}
		// A revision may have disarmed, promoted or deleted the database
		// since the renewal read it. Do not put its evidence back.
		service, err := tx.GetResourceByID(ctx, dbID)
		if errors.Is(err, store.ErrNotFound) {
			obsolete = true
			return nil
		}
		if err != nil {
			return err
		}
		if service.Revision != key.ServiceRevision || service.ChangeID != key.ServiceChange || len(service.Spec) == 0 {
			obsolete = true
			return nil
		}
		copyRow, err := tx.GetResourceByID(ctx, key.CopyID)
		if errors.Is(err, store.ErrNotFound) {
			obsolete = true
			return nil
		}
		if err != nil {
			return err
		}
		if copyRow.Revision != key.CopyRevision || copyRow.ChangeID != key.CopyChange || len(copyRow.Spec) == 0 {
			obsolete = true
			return nil
		}
		state, err := tx.GetDatabaseFailoverState(ctx, dbID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if state.Generation > key.Generation {
			obsolete = true
			return nil
		}
		if err := tx.SaveDatabaseFailoverEvidence(ctx, dbID, raw); err != nil {
			return err
		}
		saved = true
		return nil
	})
	f.mu.Lock()
	if err != nil {
		if st.syncInvalidatedAt.Equal(snapshot.syncInvalidatedAt) {
			st.evidenceRetryAt = f.nowMono().Add(failoverEvidenceInterval)
		}
	} else if st.evidenceKey == key {
		if obsolete {
			st.evidenceKey = failoverEvidenceKey{}
		}
		if saved {
			st.lastSavedGrant = snapshot.lastGrantAt
		}
	}
	f.mu.Unlock()
	if err != nil && h.logger != nil && ctx.Err() != context.Canceled {
		h.logger.WarnContext(ctx, "Could not save replication evidence. Automatic failover may pause after a control server restart.", "database", dbID, "error", err)
	}
}
