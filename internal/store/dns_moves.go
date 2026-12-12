// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Earlier preview builds applied different versions of migration 0077.
// Supply the columns they lack, leaving existing observations intact.
func completeDNSMoveSchema(ctx context.Context, tx *sql.Tx, d *dialect) error {
	rows, err := tx.QueryContext(ctx, "SELECT * FROM dns_provider_moves LIMIT 0")
	if err != nil {
		return err
	}
	columns, err := rows.Columns()
	closeErr := rows.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return err
	}
	for _, definition := range []string{
		"from_nameservers TEXT NOT NULL DEFAULT ''",
		"delegation_state TEXT NOT NULL DEFAULT ''",
		"ever_delegated INTEGER NOT NULL DEFAULT 0",
		"dnssec_active INTEGER NOT NULL DEFAULT 0",
		"to_unreadable INTEGER NOT NULL DEFAULT 0",
		"quiet_seconds INTEGER NOT NULL DEFAULT 0",
		"cancel_quiet_seconds INTEGER NOT NULL DEFAULT 0",
		"detail_code TEXT NOT NULL DEFAULT ''",
		"detail_nameserver TEXT NOT NULL DEFAULT ''",
		"detail_record_type TEXT NOT NULL DEFAULT ''",
		"detail_address TEXT NOT NULL DEFAULT ''",
		"detail_provider TEXT NOT NULL DEFAULT ''",
		"last_source_seen_at INTEGER",
		"delegation_observed_at INTEGER",
		"source_returned_at INTEGER",
	} {
		name, _, _ := strings.Cut(definition, " ")
		if !slices.Contains(columns, name) {
			if _, err := tx.ExecContext(ctx, d.schema("ALTER TABLE dns_provider_moves ADD COLUMN "+definition)); err != nil {
				return err
			}
		}
	}
	return nil
}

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
	case DNSMovePlanned, DNSMoveDualPublished, DNSMoveDelegated, DNSMoveVerified, DNSMoveFinishing:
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
	BlindEndedAt          *time.Time
	SourceReturnedAt      *time.Time
	CheckedAt             *time.Time
	UpdatedAt             time.Time
}

const dnsProviderMoveColumns = `domain, route_id, phase, from_provider, from_provider_kind, from_zone_id, from_zone, from_nameservers, to_provider, to_provider_kind, to_zone_id, to_zone, to_way, expected_nameservers, observed_nameservers, delegation_state, delegation_split, ever_delegated, dnssec_active, from_unreadable, to_unreadable, quiet_seconds, cancel_quiet_seconds, detail, detail_code, detail_nameserver, detail_record_type, detail_address, detail_provider, start_change_id, end_change_id, started_at, delegated_at, last_source_seen_at, delegation_observed_at, delegation_confirmed_at, blind_ended_at, source_returned_at, checked_at, updated_at`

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
	var fromNSRaw, expectedRaw, observedRaw string
	var split, everDelegated, dnssec, fromUnreadable, toUnreadable int
	var started, updated int64
	var delegated, lastSourceSeen, observed, confirmed, blindEnded, sourceReturned, checked sql.NullInt64
	if err := row.Scan(
		&m.Domain, &m.RouteID, &m.Phase,
		&m.FromProvider, &m.FromProviderKind, &m.FromZoneID, &m.FromZone, &fromNSRaw,
		&m.ToProvider, &m.ToProviderKind, &m.ToZoneID, &m.ToZone, &m.ToWay,
		&expectedRaw, &observedRaw, &m.DelegationState, &split, &everDelegated, &dnssec,
		&fromUnreadable, &toUnreadable, &m.QuietSeconds, &m.CancelQuietSeconds,
		&m.Detail, &m.DetailCode, &m.DetailNameserver, &m.DetailRecordType, &m.DetailAddress, &m.DetailProvider,
		&m.StartChangeID, &m.EndChangeID,
		&started, &delegated, &lastSourceSeen, &observed, &confirmed, &blindEnded, &sourceReturned, &checked, &updated,
	); err != nil {
		return DNSProviderMove{}, err
	}
	m.FromNameservers = decodeNameservers(fromNSRaw)
	m.ExpectedNameservers = decodeNameservers(expectedRaw)
	m.ObservedNameservers = decodeNameservers(observedRaw)
	m.DelegationSplit = split != 0
	m.EverDelegated = everDelegated != 0
	m.DNSSECActive = dnssec != 0
	m.FromUnreadable = fromUnreadable != 0
	m.ToUnreadable = toUnreadable != 0
	m.StartedAt = fromMillis(started)
	m.DelegatedAt = timePtr(delegated)
	m.LastSourceSeenAt = timePtr(lastSourceSeen)
	m.DelegationObservedAt = timePtr(observed)
	m.DelegationConfirmedAt = timePtr(confirmed)
	m.BlindEndedAt = timePtr(blindEnded)
	m.SourceReturnedAt = timePtr(sourceReturned)
	m.CheckedAt = timePtr(checked)
	m.UpdatedAt = fromMillis(updated)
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
	_, err := t.exec(ctx, `INSERT INTO dns_provider_moves (`+dnsProviderMoveColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
			blind_ended_at = excluded.blind_ended_at,
			source_returned_at = excluded.source_returned_at,
			checked_at = excluded.checked_at,
			updated_at = excluded.updated_at`,
		domain, m.RouteID, m.Phase,
		m.FromProvider, m.FromProviderKind, m.FromZoneID, m.FromZone, encodeNameservers(m.FromNameservers),
		m.ToProvider, m.ToProviderKind, m.ToZoneID, m.ToZone, m.ToWay,
		encodeNameservers(m.ExpectedNameservers), encodeNameservers(m.ObservedNameservers),
		m.DelegationState, boolInt(m.DelegationSplit), boolInt(m.EverDelegated), boolInt(m.DNSSECActive),
		boolInt(m.FromUnreadable), boolInt(m.ToUnreadable), m.QuietSeconds, m.CancelQuietSeconds,
		m.Detail, m.DetailCode, m.DetailNameserver, m.DetailRecordType, m.DetailAddress, m.DetailProvider,
		m.StartChangeID, m.EndChangeID,
		millis(m.StartedAt), nullMillis(m.DelegatedAt), nullMillis(m.LastSourceSeenAt), nullMillis(m.DelegationObservedAt), nullMillis(m.DelegationConfirmedAt), nullMillis(m.BlindEndedAt), nullMillis(m.SourceReturnedAt), nullMillis(m.CheckedAt), millis(m.UpdatedAt),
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
	return t.dnsProviderMoves(ctx, `WHERE phase IN (?, ?, ?, ?, ?) ORDER BY domain`,
		DNSMovePlanned, DNSMoveDualPublished, DNSMoveDelegated, DNSMoveVerified, DNSMoveFinishing)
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
