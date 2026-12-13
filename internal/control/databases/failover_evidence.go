// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"encoding/json"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	failoverEvidenceVersion = 1
	failoverEvidenceMaxAge  = time.Minute
	failoverEvidenceMaxSize = 1 << 20
)

type failoverEvidenceKey struct {
	Primary, Standby, Slot        string
	ServiceChange, CopyChange     string
	ServiceRevision, CopyRevision int
	Generation                    uint64
	Engine                        spec.ReplicaEngine
	Mode                          spec.DatabaseFailoverMode
}

func primaryEvidenceKey(rep *spec.PostgresReplica, policy *spec.DatabaseFailover, service, copyRow store.Resource) failoverEvidenceKey {
	return failoverEvidenceKey{
		Primary: rep.GetPrimaryServer(), Standby: rep.GetServer(), Slot: rep.GetSlot(), Generation: rep.GetFailoverGeneration(),
		ServiceChange: service.ChangeID, CopyChange: copyRow.ChangeID,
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

	GrantAt, StreamingAt, StopPendingAt time.Time
	SyncSince, SyncAt                   time.Time
	SyncFlushLSN                        string
	Grants                              []savedFailoverGrant
	Positions                           []savedFailoverPosition
}

type savedFailoverGrant struct {
	Nonce [16]byte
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
		e.Grants = append(e.Grants, savedFailoverGrant{Nonce: grant.nonce, Sent: grant.sent, At: grant.at})
	}
	for _, sample := range st.engineLag.wal {
		e.Positions = append(e.Positions, savedFailoverPosition{At: sample.at, Timed: sample.timed, WAL: sample.lsn})
	}
	for _, sample := range st.engineLag.gtids {
		e.Positions = append(e.Positions, savedFailoverPosition{At: sample.at, Timed: sample.timed, GTIDs: new(sample.gtid)})
	}
	for _, sample := range st.engineLag.caches {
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
		e.StreamingAt.After(e.GrantAt) || e.StopPendingAt.After(e.GrantAt) {
		return savedPrimaryEvidence{}, false
	}
	for _, grant := range e.Grants {
		if grant.At.IsZero() || grant.At.After(e.GrantAt) || grant.Sent < 0 {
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
		st.renewalTiming.grants = append(st.renewalTiming.grants, failoverGrantTiming{nonce: g.Nonce, sent: g.Sent, at: g.At})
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
