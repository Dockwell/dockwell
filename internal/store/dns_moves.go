// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Persisted phases of a live fleet domain's DNS provider move (ADR 0138).
const (
	// DNSMovePlanned means the move started and destination records are still
	// syncing or held waiting for a serving server.
	DNSMovePlanned = "planned"
	// DNSMoveDualPublished means both providers hold live published records for
	// every serving ingress server and address family while public delegation
	// still points elsewhere or is split across resolvers.
	DNSMoveDualPublished = "dual_published"
	// DNSMoveDelegated means public delegation agrees on the destination
	// provider's nameservers while one or more assigned destination
	// authoritative nameservers do not yet answer for every serving server.
	DNSMoveDelegated = "delegated"
	// DNSMoveVerified means public delegation agrees on the destination provider
	// and every assigned destination authoritative nameserver answers for every
	// serving server and address family. Ready for Finish move.
	DNSMoveVerified = "verified"
	// DNSMoveFinishing means the route has switched and source cleanup remains.
	DNSMoveFinishing = "finishing"
	// DNSMoveCancelling means the source stays current and destination cleanup remains.
	DNSMoveCancelling = "cancelling"
	// DNSMoveReleasing is the view of a move whose release revision committed
	// before the receipt transaction succeeded.
	DNSMoveReleasing = "releasing"
	// DNSMoveFinished means a reviewed Finish move revision switched the route
	// to the destination provider and removed or released old records.
	DNSMoveFinished = "finished"
	// DNSMoveCancelled means a reviewed Cancel move revision cleared the move
	// and removed destination records while keeping the current provider live.
	DNSMoveCancelled = "cancelled"
)

// IsActiveDNSMovePhase reports whether phase represents an in-progress move
// that still blocks removing either provider connection and requires watching.
func IsActiveDNSMovePhase(phase string) bool {
	switch phase {
	case DNSMovePlanned, DNSMoveDualPublished, DNSMoveDelegated, DNSMoveVerified, DNSMoveFinishing, DNSMoveCancelling, DNSMoveReleasing:
		return true
	}
	return false
}

// DNSProviderMove is the persisted operational state of one fleet domain's move
// between DNS providers (ADR 0138).
type DNSProviderMove struct {
	Domain                string
	RouteID               string
	Phase                 string
	FromProvider          string
	FromProviderKind      string
	FromZoneID            string
	FromZone              string
	FromNameservers       []string
	ToProvider            string
	ToProviderKind        string
	ToZoneID              string
	ToZone                string
	ToWay                 int32
	ExpectedNameservers   []string
	ObservedNameservers   []string
	DelegationState       string
	DelegationSplit       bool
	EverDelegated         bool
	DNSSECActive          bool
	FromUnreadable        bool
	ToUnreadable          bool
	QuietSeconds          int64
	CancelQuietSeconds    int64
	Detail                string
	DetailCode            string
	DetailNameserver      string
	DetailRecordType      string
	DetailAddress         string
	DetailProvider        string
	StartChangeID         string
	EndChangeID           string
	StartedAt             time.Time
	DelegatedAt           *time.Time
	LastSourceSeenAt      *time.Time
	DelegationObservedAt  *time.Time
	DelegationConfirmedAt *time.Time
	// ConfirmedState is the delegation state, source or destination, of the
	// reading at DelegationConfirmedAt.
	ConfirmedState   string
	BlindEndedAt     *time.Time
	DSConfirmedAt    *time.Time
	DSClearedAt      *time.Time
	DSTTLSeconds     int64
	DSQuietSeconds   int64
	DSNeedsWait      bool
	FromWay          int32
	FromTakeovers    []string
	ToTakeovers      []string
	RestorePeers     string
	SourceReturnedAt *time.Time
	CheckedAt        *time.Time
	UpdatedAt        time.Time
	// WaitingOn is what the move waits on, a person or a failure, never a cache
	// timer, as the last check found it, and WaitingSince since when. Empty when
	// it waits on nothing but time (ADR 0138, slice 2).
	WaitingOn    string
	WaitingSince *time.Time
	// Gaps are the providers public DNS may send visitors to that didn't answer
	// for a serving server at the last check, one for each side at most.
	Gaps []DNSMoveGap
	// DestinationSeen says public DNS has named a destination nameserver, as a
	// stretch without readings doesn't, so visitors may have asked it.
	DestinationSeen bool
	// CantTellSince is when the current uninterrupted stretch of unreadable checks
	// began, cleared on any conclusive reading or cleanup phase (ADR 0138, N1).
	CantTellSince *time.Time
	// BatchID links this domain's move to a zone-wide batch in dns_move_batches,
	// or is empty for a standalone domain move (ADR 0138, section 8, part c).
	BatchID string
}

// Persisted phases of a zone-wide DNS move batch (ADR 0138, section 8, part c).
const (
	DNSMoveBatchActive    = "active"
	DNSMoveBatchFinished  = "finished"
	DNSMoveBatchCancelled = "cancelled"
	DNSMoveBatchReleased  = "released"
)

// DNSMoveBatch is the persisted zone-level identity and metadata for a batch
// move of every Dockwell domain in a zone (ADR 0138, section 8, part c).
type DNSMoveBatch struct {
	ID               string
	Zone             string
	FromProvider     string
	FromProviderKind string
	FromZoneID       string
	ToProvider       string
	ToProviderKind   string
	ToZoneID         string
	ToZone           string
	Phase            string
	StartChangeID    string
	EndChangeID      string
	StartedAt        time.Time
	UpdatedAt        time.Time
}

// DNSMoveGap is a provider that public DNS may send visitors to during a move
// and that didn't answer for a serving server at the last check.
type DNSMoveGap struct {
	// Side is DNSMoveSource or DNSMoveDestination.
	Side     string `json:"side"`
	Provider string `json:"provider"`
	// Code names what went wrong, as a DnsMoveDetailCode name.
	Code       string `json:"code"`
	Nameserver string `json:"nameserver,omitempty"`
	RecordType string `json:"record_type,omitempty"`
	Address    string `json:"address,omitempty"`
	ServerID   string `json:"server_id,omitempty"`
	// Full says no nameserver of the side answered for the domain at all, so
	// visitors sent there get nothing. Otherwise some answered, in part.
	Full bool `json:"full,omitempty"`
}

// The sides of a move a gap is on. Other is the nameservers the registrar
// names when they are neither provider's.
const (
	DNSMoveSource      = "source"
	DNSMoveDestination = "destination"
	DNSMoveOther       = "other"
)

func encodeGaps(gaps []DNSMoveGap) string {
	if len(gaps) == 0 {
		return ""
	}
	b, err := json.Marshal(gaps)
	if err != nil {
		return ""
	}
	return string(b)
}

func decodeGaps(raw string) []DNSMoveGap {
	if raw == "" {
		return nil
	}
	var out []DNSMoveGap
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

const dnsProviderMoveColumns = `domain, route_id, phase, from_provider, from_provider_kind, from_zone_id, from_zone, from_nameservers, to_provider, to_provider_kind, to_zone_id, to_zone, to_way, expected_nameservers, observed_nameservers, delegation_state, delegation_split, ever_delegated, dnssec_active, from_unreadable, to_unreadable, quiet_seconds, cancel_quiet_seconds, detail, detail_code, detail_nameserver, detail_record_type, detail_address, detail_provider, start_change_id, end_change_id, started_at, delegated_at, last_source_seen_at, delegation_observed_at, delegation_confirmed_at, confirmed_state, blind_ended_at, ds_confirmed_at, ds_cleared_at, ds_ttl_seconds, ds_quiet_seconds, ds_needs_wait, from_way, from_takeovers, to_takeovers, restore_peers, source_returned_at, checked_at, updated_at, waiting_on, waiting_since, gaps, destination_seen, cant_tell_since, batch_id`

func encodeNameservers(ns []string) string {
	if len(ns) == 0 {
		return ""
	}
	b, err := json.Marshal(ns)
	if err != nil {
		return ""
	}
	return string(b)
}

func decodeNameservers(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func scanDNSProviderMove(row interface{ Scan(...any) error }) (DNSProviderMove, error) {
	var m DNSProviderMove
	var fromNSRaw, expectedRaw, observedRaw, fromTakeovers, toTakeovers, gaps string
	var split, everDelegated, dnssec, fromUnreadable, toUnreadable, dsNeedsWait, destinationSeen int
	var started, updated int64
	var delegated, lastSourceSeen, observed, confirmed, blindEnded, sourceReturned, checked, dsConfirmed, dsCleared, waitingSince, cantTellSince sql.NullInt64
	if err := row.Scan(
		&m.Domain, &m.RouteID, &m.Phase,
		&m.FromProvider, &m.FromProviderKind, &m.FromZoneID, &m.FromZone, &fromNSRaw,
		&m.ToProvider, &m.ToProviderKind, &m.ToZoneID, &m.ToZone, &m.ToWay,
		&expectedRaw, &observedRaw, &m.DelegationState, &split, &everDelegated, &dnssec,
		&fromUnreadable, &toUnreadable, &m.QuietSeconds, &m.CancelQuietSeconds,
		&m.Detail, &m.DetailCode, &m.DetailNameserver, &m.DetailRecordType, &m.DetailAddress, &m.DetailProvider,
		&m.StartChangeID, &m.EndChangeID,
		&started, &delegated, &lastSourceSeen, &observed, &confirmed, &m.ConfirmedState, &blindEnded, &dsConfirmed, &dsCleared, &m.DSTTLSeconds, &m.DSQuietSeconds, &dsNeedsWait, &m.FromWay, &fromTakeovers, &toTakeovers, &m.RestorePeers, &sourceReturned, &checked, &updated,
		&m.WaitingOn, &waitingSince, &gaps, &destinationSeen, &cantTellSince, &m.BatchID,
	); err != nil {
		return DNSProviderMove{}, err
	}
	m.FromNameservers = decodeNameservers(fromNSRaw)
	m.ExpectedNameservers = decodeNameservers(expectedRaw)
	m.ObservedNameservers = decodeNameservers(observedRaw)
	m.DelegationSplit = split != 0
	m.EverDelegated = everDelegated != 0
	m.DNSSECActive = dnssec != 0
	m.DSNeedsWait = dsNeedsWait != 0
	m.FromTakeovers = decodeNameservers(fromTakeovers)
	m.ToTakeovers = decodeNameservers(toTakeovers)
	m.FromUnreadable = fromUnreadable != 0
	m.ToUnreadable = toUnreadable != 0
	m.StartedAt = fromMillis(started)
	m.DelegatedAt = timePtr(delegated)
	m.LastSourceSeenAt = timePtr(lastSourceSeen)
	m.DelegationObservedAt = timePtr(observed)
	m.DelegationConfirmedAt = timePtr(confirmed)
	m.BlindEndedAt = timePtr(blindEnded)
	m.DSConfirmedAt = timePtr(dsConfirmed)
	m.DSClearedAt = timePtr(dsCleared)
	m.SourceReturnedAt = timePtr(sourceReturned)
	m.CheckedAt = timePtr(checked)
	m.UpdatedAt = fromMillis(updated)
	m.WaitingSince = timePtr(waitingSince)
	m.Gaps = decodeGaps(gaps)
	m.DestinationSeen = destinationSeen != 0
	m.CantTellSince = timePtr(cantTellSince)
	return m, nil
}

// PutDNSProviderMove upserts a fleet domain's DNS provider move row.
func (t *Tx) PutDNSProviderMove(ctx context.Context, m DNSProviderMove) error {
	domain := strings.ToLower(strings.TrimSpace(m.Domain))
	if domain == "" {
		return errors.New("can't save a DNS provider move without a domain")
	}
	if m.Phase == "" {
		m.Phase = DNSMovePlanned
	}
	_, err := t.exec(ctx, `INSERT INTO dns_provider_moves (`+dnsProviderMoveColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (domain) DO UPDATE SET
			route_id = excluded.route_id,
			phase = excluded.phase,
			from_provider = excluded.from_provider,
			from_provider_kind = excluded.from_provider_kind,
			from_zone_id = excluded.from_zone_id,
			from_zone = excluded.from_zone,
			from_nameservers = excluded.from_nameservers,
			to_provider = excluded.to_provider,
			to_provider_kind = excluded.to_provider_kind,
			to_zone_id = excluded.to_zone_id,
			to_zone = excluded.to_zone,
			to_way = excluded.to_way,
			expected_nameservers = excluded.expected_nameservers,
			observed_nameservers = excluded.observed_nameservers,
			delegation_state = excluded.delegation_state,
			delegation_split = excluded.delegation_split,
			ever_delegated = excluded.ever_delegated,
			dnssec_active = excluded.dnssec_active,
			from_unreadable = excluded.from_unreadable,
			to_unreadable = excluded.to_unreadable,
			quiet_seconds = excluded.quiet_seconds,
			cancel_quiet_seconds = excluded.cancel_quiet_seconds,
			detail = excluded.detail,
			detail_code = excluded.detail_code,
			detail_nameserver = excluded.detail_nameserver,
			detail_record_type = excluded.detail_record_type,
			detail_address = excluded.detail_address,
			detail_provider = excluded.detail_provider,
			start_change_id = excluded.start_change_id,
			end_change_id = excluded.end_change_id,
			started_at = excluded.started_at,
			delegated_at = excluded.delegated_at,
			last_source_seen_at = excluded.last_source_seen_at,
			delegation_observed_at = excluded.delegation_observed_at,
			delegation_confirmed_at = excluded.delegation_confirmed_at,
			confirmed_state = excluded.confirmed_state,
			blind_ended_at = excluded.blind_ended_at,
			ds_confirmed_at = excluded.ds_confirmed_at,
			ds_cleared_at = excluded.ds_cleared_at,
			ds_ttl_seconds = excluded.ds_ttl_seconds,
			ds_quiet_seconds = excluded.ds_quiet_seconds,
			ds_needs_wait = excluded.ds_needs_wait,
			from_way = excluded.from_way,
			from_takeovers = excluded.from_takeovers,
			to_takeovers = excluded.to_takeovers,
			restore_peers = excluded.restore_peers,
			source_returned_at = excluded.source_returned_at,
			checked_at = excluded.checked_at,
			updated_at = excluded.updated_at,
			waiting_on = excluded.waiting_on,
			waiting_since = excluded.waiting_since,
			gaps = excluded.gaps,
			destination_seen = excluded.destination_seen,
			cant_tell_since = excluded.cant_tell_since,
			batch_id = excluded.batch_id`,
		domain, m.RouteID, m.Phase,
		m.FromProvider, m.FromProviderKind, m.FromZoneID, m.FromZone, encodeNameservers(m.FromNameservers),
		m.ToProvider, m.ToProviderKind, m.ToZoneID, m.ToZone, m.ToWay,
		encodeNameservers(m.ExpectedNameservers), encodeNameservers(m.ObservedNameservers),
		m.DelegationState, boolInt(m.DelegationSplit), boolInt(m.EverDelegated), boolInt(m.DNSSECActive),
		boolInt(m.FromUnreadable), boolInt(m.ToUnreadable), m.QuietSeconds, m.CancelQuietSeconds,
		m.Detail, m.DetailCode, m.DetailNameserver, m.DetailRecordType, m.DetailAddress, m.DetailProvider,
		m.StartChangeID, m.EndChangeID,
		millis(m.StartedAt), nullMillis(m.DelegatedAt), nullMillis(m.LastSourceSeenAt), nullMillis(m.DelegationObservedAt), nullMillis(m.DelegationConfirmedAt), m.ConfirmedState, nullMillis(m.BlindEndedAt), nullMillis(m.DSConfirmedAt), nullMillis(m.DSClearedAt), m.DSTTLSeconds, m.DSQuietSeconds, boolInt(m.DSNeedsWait), m.FromWay, encodeNameservers(m.FromTakeovers), encodeNameservers(m.ToTakeovers), m.RestorePeers, nullMillis(m.SourceReturnedAt), nullMillis(m.CheckedAt), millis(m.UpdatedAt),
		m.WaitingOn, nullMillis(m.WaitingSince), encodeGaps(m.Gaps), boolInt(m.DestinationSeen), nullMillis(m.CantTellSince), m.BatchID,
	)
	if err != nil {
		return fmt.Errorf("can't save the DNS provider move for %s: %w", domain, err)
	}
	return nil
}

// DNSProviderMoveOf returns the persisted DNS provider move for domain, or ErrNotFound.
func (t *Tx) DNSProviderMoveOf(ctx context.Context, domain string) (DNSProviderMove, error) {
	d := strings.ToLower(strings.TrimSpace(domain))
	m, err := scanDNSProviderMove(t.queryRow(ctx, `SELECT `+dnsProviderMoveColumns+` FROM dns_provider_moves WHERE domain = ?`, d))
	if errors.Is(err, sql.ErrNoRows) {
		return DNSProviderMove{}, fmt.Errorf("the DNS provider move for %s: %w", d, ErrNotFound)
	}
	if err != nil {
		return DNSProviderMove{}, fmt.Errorf("can't read the DNS provider move for %s: %w", d, err)
	}
	return m, nil
}

// DNSProviderMovesAll returns every persisted DNS provider move sorted by domain.
func (t *Tx) DNSProviderMovesAll(ctx context.Context) ([]DNSProviderMove, error) {
	return t.dnsProviderMoves(ctx, `ORDER BY domain`)
}

// DNSProviderMovesActive returns every active (non-finished, non-cancelled) DNS
// provider move sorted by domain.
func (t *Tx) DNSProviderMovesActive(ctx context.Context) ([]DNSProviderMove, error) {
	return t.dnsProviderMoves(ctx, `WHERE phase IN (?, ?, ?, ?, ?, ?) ORDER BY domain`,
		DNSMovePlanned, DNSMoveDualPublished, DNSMoveDelegated, DNSMoveVerified, DNSMoveFinishing, DNSMoveCancelling)
}

func (t *Tx) dnsProviderMoves(ctx context.Context, querySuffix string, args ...any) ([]DNSProviderMove, error) {
	rows, err := t.query(ctx, `SELECT `+dnsProviderMoveColumns+` FROM dns_provider_moves `+querySuffix, args...)
	if err != nil {
		return nil, fmt.Errorf("can't list DNS provider moves: %w", err)
	}
	defer rows.Close()
	var out []DNSProviderMove
	for rows.Next() {
		m, err := scanDNSProviderMove(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read a DNS provider move: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteDNSProviderMove removes the move row for domain.
func (t *Tx) DeleteDNSProviderMove(ctx context.Context, domain string) error {
	d := strings.ToLower(strings.TrimSpace(domain))
	if _, err := t.exec(ctx, `DELETE FROM dns_provider_moves WHERE domain = ?`, d); err != nil {
		return fmt.Errorf("can't delete the DNS provider move for %s: %w", d, err)
	}
	return nil
}

// DNSProviderMovesInBatch returns every DNS provider move row belonging to
// batchID, sorted by domain.
func (t *Tx) DNSProviderMovesInBatch(ctx context.Context, batchID string) ([]DNSProviderMove, error) {
	if strings.TrimSpace(batchID) == "" {
		return nil, nil
	}
	return t.dnsProviderMoves(ctx, `WHERE batch_id = ? ORDER BY domain`, batchID)
}

// DNSProviderMovesActiveInBatch returns every active DNS provider move row
// belonging to batchID, sorted by domain.
func (t *Tx) DNSProviderMovesActiveInBatch(ctx context.Context, batchID string) ([]DNSProviderMove, error) {
	if strings.TrimSpace(batchID) == "" {
		return nil, nil
	}
	return t.dnsProviderMoves(ctx, `WHERE batch_id = ? AND phase IN (?, ?, ?, ?, ?, ?) ORDER BY domain`,
		batchID, DNSMovePlanned, DNSMoveDualPublished, DNSMoveDelegated, DNSMoveVerified, DNSMoveFinishing, DNSMoveCancelling)
}

const dnsMoveBatchColumns = `id, zone, from_provider, from_provider_kind, from_zone_id, to_provider, to_provider_kind, to_zone_id, to_zone, phase, start_change_id, end_change_id, started_at, updated_at`

func scanDNSMoveBatch(row interface{ Scan(...any) error }) (DNSMoveBatch, error) {
	var b DNSMoveBatch
	var started, updated int64
	if err := row.Scan(
		&b.ID, &b.Zone,
		&b.FromProvider, &b.FromProviderKind, &b.FromZoneID,
		&b.ToProvider, &b.ToProviderKind, &b.ToZoneID, &b.ToZone,
		&b.Phase, &b.StartChangeID, &b.EndChangeID,
		&started, &updated,
	); err != nil {
		return DNSMoveBatch{}, err
	}
	b.StartedAt = fromMillis(started)
	b.UpdatedAt = fromMillis(updated)
	return b, nil
}

// PutDNSMoveBatch upserts a zone-wide DNS provider move batch row.
func (t *Tx) PutDNSMoveBatch(ctx context.Context, b DNSMoveBatch) error {
	id := strings.TrimSpace(b.ID)
	if id == "" {
		return errors.New("can't save a DNS move batch without an ID")
	}
	zone := strings.ToLower(strings.TrimSpace(b.Zone))
	if zone == "" {
		return errors.New("can't save a DNS move batch without a zone")
	}
	if b.Phase == "" {
		b.Phase = DNSMoveBatchActive
	}
	_, err := t.exec(ctx, `INSERT INTO dns_move_batches (`+dnsMoveBatchColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			zone = excluded.zone,
			from_provider = excluded.from_provider,
			from_provider_kind = excluded.from_provider_kind,
			from_zone_id = excluded.from_zone_id,
			to_provider = excluded.to_provider,
			to_provider_kind = excluded.to_provider_kind,
			to_zone_id = excluded.to_zone_id,
			to_zone = excluded.to_zone,
			phase = excluded.phase,
			start_change_id = excluded.start_change_id,
			end_change_id = excluded.end_change_id,
			started_at = excluded.started_at,
			updated_at = excluded.updated_at`,
		id, zone,
		b.FromProvider, b.FromProviderKind, b.FromZoneID,
		b.ToProvider, b.ToProviderKind, b.ToZoneID, strings.ToLower(strings.TrimSpace(b.ToZone)),
		b.Phase, b.StartChangeID, b.EndChangeID,
		millis(b.StartedAt), millis(b.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("can't save the DNS move batch %s: %w", id, err)
	}
	return nil
}

// DNSMoveBatchOf returns the DNS move batch with id, or ErrNotFound.
func (t *Tx) DNSMoveBatchOf(ctx context.Context, id string) (DNSMoveBatch, error) {
	id = strings.TrimSpace(id)
	b, err := scanDNSMoveBatch(t.queryRow(ctx, `SELECT `+dnsMoveBatchColumns+` FROM dns_move_batches WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return DNSMoveBatch{}, fmt.Errorf("the DNS move batch %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return DNSMoveBatch{}, fmt.Errorf("can't read the DNS move batch %s: %w", id, err)
	}
	return b, nil
}

// DNSMoveBatchesActive returns every active DNS move batch sorted by zone then ID.
func (t *Tx) DNSMoveBatchesActive(ctx context.Context) ([]DNSMoveBatch, error) {
	rows, err := t.query(ctx, `SELECT `+dnsMoveBatchColumns+` FROM dns_move_batches WHERE phase = ? ORDER BY zone, id`, DNSMoveBatchActive)
	if err != nil {
		return nil, fmt.Errorf("can't list active DNS move batches: %w", err)
	}
	defer rows.Close()
	var out []DNSMoveBatch
	for rows.Next() {
		b, err := scanDNSMoveBatch(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read a DNS move batch: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DNSMoveBatchActiveForZone returns the active DNS move batch for fromProvider
// and zone, or ErrNotFound.
func (t *Tx) DNSMoveBatchActiveForZone(ctx context.Context, fromProvider, zone string) (DNSMoveBatch, error) {
	z := strings.ToLower(strings.TrimSpace(zone))
	b, err := scanDNSMoveBatch(t.queryRow(ctx, `SELECT `+dnsMoveBatchColumns+` FROM dns_move_batches WHERE phase = ? AND from_provider = ? AND zone = ? ORDER BY started_at DESC LIMIT 1`,
		DNSMoveBatchActive, fromProvider, z))
	if errors.Is(err, sql.ErrNoRows) {
		return DNSMoveBatch{}, fmt.Errorf("an active DNS move batch for %s: %w", z, ErrNotFound)
	}
	if err != nil {
		return DNSMoveBatch{}, fmt.Errorf("can't read the active DNS move batch for %s: %w", z, err)
	}
	return b, nil
}
