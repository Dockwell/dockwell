// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
)

const (
	defaultFailoverCacheLag = 4 << 20
	minFailoverCacheLag     = 1 << 20
	failoverCacheACKSeconds = 10
)

func cacheFailoverBounds(request, backlog int64) (int64, error) {
	backlog = min(backlog, database.ReplicaBacklogBytes)
	if backlog < minFailoverCacheLag {
		return 0, replicaProblem("failover_cache_backlog", "The replication backlog is below 1 MiB. Increase it before turning on automatic failover")
	}
	if request == 0 {
		return min(defaultFailoverCacheLag, backlog), nil
	}
	if request < minFailoverCacheLag || request > backlog {
		return 0, replicaProblem("failover_invalid_bounds", "Max replication lag must be between 1 MiB and "+replicaSize(backlog))
	}
	return request, nil
}

func cacheFailoverPrerequisites(p *placed, replica *spec.PostgresReplica, primary *agentv1.PostgresReplicaResult) error {
	if p.spec.GetApp().GetPostgresPrimaryAddress() == "" || p.spec.GetApp().GetPostgresPrimaryAddress() != replica.GetPrimaryAddress() {
		return replicaProblem("failover_cache_address", "The cache has no pinned private address. Pin its address before turning on automatic failover")
	}
	if !primary.GetCacheAppendonly() || !primary.GetCachePersistent() {
		return replicaProblem("replica_cache_persistence", "The cache needs working append-only persistence to fail over. Turn on append-only persistence and check storage")
	}
	return nil
}

func asyncFailoverNote(ref resource.Ref, engine spec.ReplicaEngine, seconds uint32) revision.Note {
	lease := int64(database.FailoverLeaseDuration / time.Second)
	if database.ReplicaCache(engine) {
		return revision.Note{
			Reason:  "database_failover_cache_async",
			Ref:     ref,
			Names:   []string{strconv.FormatInt(lease, 10)},
			Message: fmt.Sprintf("The backlog limit applies to the last sample. Writes can be lost until the old primary's %d s lease expires.", lease),
		}
	}
	return revision.Note{
		Reason:  "database_failover_async",
		Ref:     ref,
		Names:   []string{strconv.FormatUint(uint64(seconds), 10), strconv.FormatInt(lease, 10)},
		Message: fmt.Sprintf("Automatic failover uses a %d s limit on sampled replication lag. Committed writes can also be lost between samples and until the old primary's %d s lease expires.", seconds, lease),
	}
}

// GTID history proves how recently the standby covered all committed writes.
// A sampled head that is already covered has zero lag, even on an idle server.
// Keep enough samples for the largest policy and discard them on generation changes.
type failoverGTIDSample struct {
	at    time.Time
	gtid  string
	timed bool
}

type failoverWALSample struct {
	at    time.Time
	lsn   uint64
	timed bool
}

type failoverCacheSample struct {
	at      time.Time
	reading *agentv1.DatabaseLeaseRenew
	timed   bool
}

type engineLagTelemetry struct {
	generation uint64
	at         time.Time
	wal        []failoverWALSample
	gtids      []failoverGTIDSample
	cache      *agentv1.DatabaseLeaseRenew
	caches     []failoverCacheSample
}

func (e *engineLagTelemetry) capture(sentAt time.Time, engine spec.ReplicaEngine, renew *agentv1.DatabaseLeaseRenew, timed bool) {
	if e.generation != renew.GetGeneration() {
		*e = engineLagTelemetry{generation: renew.GetGeneration()}
	}
	age := renew.GetEngineSampleAgeMs()
	if engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		age = renew.GetWalSampleAgeMs()
	}
	if age < 0 || age > int64((maxFailoverMaxLagSeconds+failoverReportingIntervalSec)*1000) {
		return
	}
	at := sentAt.Add(-time.Duration(age) * time.Millisecond)
	// A late renewal without timing proof can advance the newest timestamp.
	// Keep a dated sample that arrives behind it in chronological order.
	if at.Before(e.at) && !timed {
		return
	}
	newest := e.at
	if at.After(newest) {
		newest = at
	}
	sqlCutoff := newest.Add(-time.Duration(maxFailoverMaxLagSeconds+failoverReportingIntervalSec) * time.Second)
	switch {
	case engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		lsn, ok := parsePostgresLSN(renew.GetPrimaryFlushLsn())
		if !ok {
			return
		}
		point := failoverWALSample{at: at, lsn: lsn, timed: timed}
		if len(e.wal) != 0 && e.wal[len(e.wal)-1] == point {
			return
		}
		e.wal = insertFailoverSample(e.wal, point, at, sqlCutoff, func(s failoverWALSample) time.Time { return s.at })
	case database.ReplicaCache(engine):
		if renew.GetCacheBacklogBytes() <= 0 {
			return
		}
		point := failoverCacheSample{at: at, reading: proto.CloneOf(renew), timed: timed}
		e.caches = insertFailoverSample(e.caches, point, at, newest.Add(-2*failoverWitnessFreshWindow),
			func(s failoverCacheSample) time.Time { return s.at })
		e.cache = e.caches[len(e.caches)-1].reading
	case database.ReplicaSQL(engine):
		if renew.PrimaryGtids == nil {
			return
		}
		point := failoverGTIDSample{at: at, gtid: renew.GetPrimaryGtids(), timed: timed}
		e.gtids = insertFailoverSample(e.gtids, point, at, sqlCutoff, func(s failoverGTIDSample) time.Time { return s.at })
	default:
		return
	}
	e.at = newest
}

func insertFailoverSample[T any](samples []T, sample T, at, cutoff time.Time, sampleAt func(T) time.Time) []T {
	if !at.Before(cutoff) {
		index := sort.Search(len(samples), func(i int) bool { return sampleAt(samples[i]).After(at) })
		samples = slices.Insert(samples, index, sample)
	}
	first := sort.Search(len(samples), func(i int) bool { return !sampleAt(samples[i]).Before(cutoff) })
	return slices.Delete(samples, 0, first)
}

func (e engineLagTelemetry) snapshot() engineLagTelemetry {
	e.wal = slices.Clone(e.wal)
	e.gtids = slices.Clone(e.gtids)
	e.caches = slices.Clone(e.caches)
	return e
}

func (e engineLagTelemetry) coveredWALSampleAt(received uint64, timedOnly bool) time.Time {
	for i := len(e.wal) - 1; i >= 0; i-- {
		if e.wal[i].lsn <= received && (!timedOnly || e.wal[i].timed) {
			return e.wal[i].at
		}
	}
	return time.Time{}
}

func (e engineLagTelemetry) coveredGTIDSampleAt(received failoverGTIDs, maria, timedOnly bool) (time.Time, bool) {
	for i := len(e.gtids) - 1; i >= 0; i-- {
		sample := e.gtids[i]
		if timedOnly && !sample.timed {
			continue
		}
		committed, valid := parseFailoverGTIDs(sample.gtid, maria)
		if !valid {
			return time.Time{}, false
		}
		if received.covers(committed, maria) {
			return sample.at, true
		}
	}
	return time.Time{}, true
}

// coveredCacheSampleAt finds the latest primary position the promoted cache
// is known to contain. An ACK alone does not date the oldest missing write.
func (e engineLagTelemetry) coveredCacheSampleAt(replicaOffset, replicaID string) time.Time {
	offset, err := strconv.ParseInt(replicaOffset, 10, 64)
	if err != nil || offset < 0 || replicaID == "" {
		return time.Time{}
	}
	for i := len(e.caches) - 1; i >= 0; i-- {
		sample := e.caches[i]
		r := sample.reading
		if sample.timed && r.GetCacheReplId() == replicaID && r.CachePrimaryOffset != nil && r.GetCachePrimaryOffset() >= 0 && r.GetCachePrimaryOffset() <= offset {
			return sample.at
		}
	}
	return time.Time{}
}

// timedCoverage dates the oldest possible missing write from the latest
// timed primary sample the standby's received position covers.
func (e engineLagTelemetry) timedCoverage(engine spec.ReplicaEngine, receivedLSN string, receivedGTIDs *string, cacheID string) time.Time {
	switch {
	case database.ReplicaCache(engine):
		return e.coveredCacheSampleAt(receivedLSN, cacheID)
	case database.ReplicaSQL(engine):
		if receivedGTIDs == nil {
			return time.Time{}
		}
		maria := engine == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB
		if received, valid := parseFailoverGTIDs(*receivedGTIDs, maria); valid {
			at, _ := e.coveredGTIDSampleAt(received, maria, true)
			return at
		}
	default:
		if lsn, valid := parsePostgresLSN(receivedLSN); valid {
			return e.coveredWALSampleAt(lsn, true)
		}
	}
	return time.Time{}
}

// through pairs replication evidence with the latest source reading that
// already existed when the standby took its reading.
func (e engineLagTelemetry) through(standbyAt time.Time) engineLagTelemetry {
	for len(e.wal) > 0 && e.wal[len(e.wal)-1].at.After(standbyAt) {
		e.wal = e.wal[:len(e.wal)-1]
	}
	for len(e.gtids) > 0 && e.gtids[len(e.gtids)-1].at.After(standbyAt) {
		e.gtids = e.gtids[:len(e.gtids)-1]
	}
	for len(e.caches) > 0 && e.caches[len(e.caches)-1].at.After(standbyAt) {
		e.caches = e.caches[:len(e.caches)-1]
	}
	e.at, e.cache = time.Time{}, nil
	if len(e.wal) > 0 {
		e.at = e.wal[len(e.wal)-1].at
	}
	if len(e.gtids) > 0 {
		e.at = e.gtids[len(e.gtids)-1].at
	}
	if len(e.caches) > 0 {
		last := e.caches[len(e.caches)-1]
		e.at, e.cache = last.at, last.reading
	}
	return e
}

func witnessStatusAt(report *agentv1.DatabaseWitnessReport, arrived time.Time) time.Time {
	if report == nil || report.StatusAgeMs == nil || report.GetStatusAgeMs() < 0 ||
		report.GetStatusAgeMs() > failoverWitnessFreshWindow.Milliseconds() {
		return time.Time{}
	}
	return arrived.Add(-time.Duration(report.GetStatusAgeMs()) * time.Millisecond)
}

func hasUndatedStandbyStatus(report *agentv1.DatabaseWitnessReport) bool {
	return report != nil && report.StatusAgeMs == nil &&
		(report.GetInRecovery() || report.GetReplicationState() != "")
}

// An older PostgreSQL agent reports its recovery status without its age.
// Preserve its outage evidence until it can send the age with the reading.
func witnessStatusAtForFailover(report *agentv1.DatabaseWitnessReport, arrived time.Time, engine spec.ReplicaEngine) time.Time {
	if engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && hasUndatedStandbyStatus(report) {
		return arrived
	}
	return witnessStatusAt(report, arrived)
}

func evaluateAsyncFailoverLag(t *armedFailoverTarget, in committedLagInput, telemetry engineLagTelemetry, gtids *string, replicaOffset, replicaID string) (lagSec, lagBytes int64, code, reason string, ok bool) {
	engine := t.replica.GetEngine()
	if engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		return evaluatePostgresFailoverLag(t, in, telemetry, replicaOffset)
	}
	if telemetry.generation != t.replica.GetFailoverGeneration() || telemetry.at.IsZero() ||
		in.lastAliveAt.Sub(telemetry.at) > failoverReportingIntervalSec*time.Second {
		return 0, 0, "failover_lag_unknown", t.primaryName + "'s last replication sample is missing or too old to bound write loss.", false
	}
	if database.ReplicaCache(engine) {
		reading := telemetry.cache
		if reading == nil || reading.CachePendingBytes == nil || reading.GetCachePendingBytes() < 0 {
			return 0, 0, "failover_lag_unknown", t.primaryName + " did not confirm the replica's acknowledged offset.", false
		}
		ackedBytes := reading.GetCachePendingBytes()
		current, err := strconv.ParseInt(replicaOffset, 10, 64)
		if err != nil || current < 0 || reading.CachePrimaryOffset == nil || reading.GetCachePrimaryOffset() < 0 ||
			replicaID == "" || replicaID != reading.GetCacheReplId() {
			return 0, ackedBytes, "failover_lag_unknown", fmt.Sprintf("%s did not confirm an offset on %s's replication stream.", t.standbyName, t.primaryName), false
		}
		lagBytes = max(ackedBytes, reading.GetCachePrimaryOffset()-current)
		limit := t.service.GetDatabaseFailover().GetMaxLagBytes()
		if limit == 0 {
			limit = defaultFailoverCacheLag
		}
		limit = min(limit, reading.GetCacheBacklogBytes(), database.ReplicaBacklogBytes)
		if lagBytes > limit {
			return 0, lagBytes, "failover_lag_exceeded", fmt.Sprintf("%s was %s behind %s (limit %s).", t.standbyName, replicaSize(lagBytes), t.primaryName, replicaSize(limit)), false
		}
		if ackedBytes > 0 && (reading.CacheAckAgeSeconds == nil || reading.GetCacheAckAgeSeconds() < 0 || reading.GetCacheAckAgeSeconds() > failoverCacheACKSeconds) {
			return 0, lagBytes, "failover_cache_ack_stale", t.standbyName + " had outstanding writes and no confirmed acknowledgment within 10 s.", false
		}
		return 0, lagBytes, "", "", true
	}
	if gtids == nil {
		return 0, 0, "failover_lag_unknown", t.standbyName + " did not confirm its received transactions.", false
	}
	maria := engine == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB
	received, valid := parseFailoverGTIDs(*gtids, maria)
	if !valid {
		return 0, 0, "failover_lag_unknown", t.standbyName + " reported an unreadable GTID position.", false
	}
	coveredAt, valid := telemetry.coveredGTIDSampleAt(received, maria, false)
	if !valid {
		return 0, 0, "failover_lag_unknown", t.primaryName + " reported an unreadable GTID position.", false
	}
	if !coveredAt.IsZero() {
		lagSec = int64((telemetry.at.Sub(coveredAt) + in.unsavedGrantAge + time.Second - 1) / time.Second)
		if lagSec <= int64(in.maxLagSec) {
			return lagSec, 0, "", "", true
		}
	}
	return lagSec, 0, "failover_lag_exceeded", fmt.Sprintf("%s could not confirm receiving %s's committed transactions within %d s.", t.standbyName, t.primaryName, in.maxLagSec), false
}

type (
	gtidInterval struct{ start, end uint64 }
	mariaGTID    struct{ server, seq uint64 }
)

type failoverGTIDs struct {
	mysql map[string][]gtidInterval
	maria map[uint64]mariaGTID
}

func parseFailoverGTIDs(value string, maria bool) (failoverGTIDs, bool) {
	if maria {
		return parseMariaGTIDs(value)
	}
	out := failoverGTIDs{mysql: make(map[string][]gtidInterval)}
	for set := range strings.SplitSeq(value, "|") {
		for entry := range strings.SplitSeq(strings.ReplaceAll(strings.TrimSpace(set), "\n", ""), ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			uuid, intervals, ok := strings.Cut(entry, ":")
			if !ok || !validGTIDUUID(uuid) || intervals == "" {
				return failoverGTIDs{}, false
			}
			uuid = strings.ToLower(uuid)
			key := uuid
			needInterval := true
			for interval := range strings.SplitSeq(intervals, ":") {
				if validGTIDTag(interval) {
					if needInterval && key != uuid {
						return failoverGTIDs{}, false
					}
					key = uuid + ":" + interval
					needInterval = true
					continue
				}
				start, end, haveEnd := strings.Cut(interval, "-")
				first, err := strconv.ParseUint(start, 10, 64)
				if err != nil || first == 0 {
					return failoverGTIDs{}, false
				}
				last := first
				if haveEnd {
					last, err = strconv.ParseUint(end, 10, 64)
					if err != nil || last < first {
						return failoverGTIDs{}, false
					}
				}
				out.mysql[key] = append(out.mysql[key], gtidInterval{start: first, end: last})
				needInterval = false
			}
			if needInterval {
				return failoverGTIDs{}, false
			}
		}
	}
	for _, intervals := range out.mysql {
		slices.SortFunc(intervals, func(a, b gtidInterval) int {
			switch {
			case a.start < b.start:
				return -1
			case a.start > b.start:
				return 1
			default:
				return 0
			}
		})
	}
	return out, true
}

func validGTIDTag(tag string) bool {
	if tag == "" || len(tag) > 32 {
		return false
	}
	for i, c := range tag {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func validGTIDUUID(uuid string) bool {
	if len(uuid) != 36 || uuid[8] != '-' || uuid[13] != '-' || uuid[18] != '-' || uuid[23] != '-' {
		return false
	}
	_, err := hex.DecodeString(strings.ReplaceAll(uuid, "-", ""))
	return err == nil
}

func parseMariaGTIDs(value string) (failoverGTIDs, bool) {
	out := failoverGTIDs{maria: make(map[uint64]mariaGTID)}
	for set := range strings.SplitSeq(value, "|") {
		for entry := range strings.SplitSeq(set, ",") {
			if strings.TrimSpace(entry) == "" {
				continue
			}
			fields := strings.Split(strings.TrimSpace(entry), "-")
			if len(fields) != 3 {
				return failoverGTIDs{}, false
			}
			domain, domainErr := strconv.ParseUint(fields[0], 10, 32)
			server, serverErr := strconv.ParseUint(fields[1], 10, 32)
			seq, seqErr := strconv.ParseUint(fields[2], 10, 64)
			if domainErr != nil || serverErr != nil || seqErr != nil || seq == 0 {
				return failoverGTIDs{}, false
			}
			if prev, ok := out.maria[domain]; ok && prev.seq == seq && prev.server != server {
				return failoverGTIDs{}, false
			}
			if seq > out.maria[domain].seq {
				out.maria[domain] = mariaGTID{server: server, seq: seq}
			}
		}
	}
	return out, true
}

func (g failoverGTIDs) covers(want failoverGTIDs, maria bool) bool {
	if maria {
		for domain, target := range want.maria {
			have := g.maria[domain]
			if have.seq < target.seq || have.seq == target.seq && have.server != target.server {
				return false
			}
		}
		return true
	}
	for key, intervals := range want.mysql {
		have := g.mysql[key]
		for _, goal := range intervals {
			next := goal.start
			covered := false
			for _, part := range have {
				if part.start > next {
					break
				}
				if part.end >= goal.end {
					covered = true
					break
				}
				if part.end >= next {
					next = part.end + 1
				}
			}
			if !covered {
				return false
			}
		}
	}
	return true
}
