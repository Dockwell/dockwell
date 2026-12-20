// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// What Dockwell wrote at Cloudflare for routes, or took on there (ADR 0104). A step
// records each write in its own transaction, so a control plane stopped midway finds
// what it wrote on its next try.

// What a published thing was found to be, as last read.
const (
	DNSWriting          = "writing"
	DNSUnsure           = "unsure"
	CloudflarePublished = "published"
	CloudflareGone      = "gone"
	CloudflareChanged   = "changed"
	// CloudflareWithdrawn is a fleet route's record of one server, taken out at
	// Cloudflare while that server is unhealthy, and put back once it's healthy (ADR
	// 0120). Its ID is the record it was.
	CloudflareWithdrawn = "withdrawn"
	// CloudflareWithdrawing records that a Hetzner fleet withdrawal was started
	// before the provider call so an ambiguous timeout or crash reconciles to
	// withdrawn instead of gone on the next look (E4).
	CloudflareWithdrawing = "withdrawing"
	// CloudflareTunnelDeleted is a rule whose tunnel was deleted in Cloudflare.
	CloudflareTunnelDeleted = "tunnel_deleted"
	// CloudflareUnreadable is what Dockwell can't read: its provider isn't connected
	// any more, or Cloudflare refuses the token.
	CloudflareUnreadable = "unreadable"
	// CloudflareTunnelShared is a rule whose tunnel runs on another server too, so
	// Cloudflare sends some of the zone's names to a server with no route for them.
	CloudflareTunnelShared = "tunnel_shared"
	// CloudflareRuleKept is a rule made by hand that Dockwell took on, or moved, and
	// took out of its tunnel since, kept whole so undo puts it back where it was.
	// Dockwell holds it in no tunnel, and no listing of held rules names it.
	CloudflareRuleKept = "kept"
	// CloudflareRuleMoving is a rule made by hand that a step of Move it to Dockwell
	// is writing: kept whole before the write, so a step cut short finishes, or puts
	// it back. No listing of held rules names it.
	CloudflareRuleMoving = "moving"
	// CloudflareTunnelUnproven is a rule whose tunnel Dockwell can't prove runs on its
	// server alone now: run more than once in ways that disagree, or not connected.
	CloudflareTunnelUnproven = "tunnel_unproven"
)

// CloudflareRecord is a DNS record Dockwell wrote or took on, as it wrote it.
type CloudflareRecord struct {
	CreateNonce        string
	WithdrawalActionID int64 // Hetzner remove_records action, zero until acknowledged.
	// ProviderRecordID is the provider's own ID for the record, where it has one
	// (DigitalOcean), which every guarded write compares (ADR 0143).
	ProviderRecordID                                              string
	AttemptUntil                                                  *time.Time
	ForeignValue                                                  bool
	ID, Provider, ProviderKind, ZoneID, Zone, Name, Type, Content string
	Proxied                                                       bool
	TTL                                                           int
	Comment, RouteID, ChangeID                                    string
	// TakenOnAt is when a record made by hand was taken on; nil for one written.
	TakenOnAt *time.Time
	// MoveImportedAt and MoveImportTTL keep a move import’s provenance and original TTL.
	MoveImportedAt *time.Time
	MoveImportTTL  int
	// Replaced is the record a write replaced, whole, as JSON, for undo to write
	// back; empty when it replaced none.
	Replaced  string
	State     string
	CheckedAt *time.Time
	CreatedAt time.Time
	// Fleet marks a fleet route's record of one server, ServerID, of the several at its
	// name (ADR 0120). A route on one server has one record per name and type.
	Fleet    bool
	ServerID string
}

const cloudflareRecordColumns = `id, provider, provider_kind, zone_id, zone, name, type, content, proxied, ttl, comment, route_id, change_id, taken_on_at, replaced, state, checked_at, created_at, fleet, server_id, move_imported_at, move_import_ttl, create_nonce, attempt_until, foreign_value, provider_record_id, withdrawal_action_id`

// Migration 0092 predates Route 53. Its name index would allow only one
// challenge for an apex and its wildcard. Use the existing per-value index
// (fleet=1) for these receipts too. Keep this storage detail here: a DNS-01
// challenge is never a fleet address in the journal or the record keeper.
func (r *CloudflareRecord) route53Challenge() bool {
	return r.ProviderKind == "route53" && r.Type == "TXT"
}

func scanCloudflareRecord(row interface{ Scan(...any) error }) (CloudflareRecord, error) {
	var r CloudflareRecord
	var proxied, fleet, foreign int
	var until sql.NullInt64
	var taken, checked, imported sql.NullInt64
	var created int64
	if err := row.Scan(&r.ID, &r.Provider, &r.ProviderKind, &r.ZoneID, &r.Zone, &r.Name, &r.Type, &r.Content, &proxied, &r.TTL, &r.Comment, &r.RouteID, &r.ChangeID, &taken, &r.Replaced, &r.State, &checked, &created, &fleet, &r.ServerID, &imported, &r.MoveImportTTL, &r.CreateNonce, &until, &foreign, &r.ProviderRecordID, &r.WithdrawalActionID); err != nil {
		return CloudflareRecord{}, err
	}
	r.Proxied, r.TakenOnAt, r.CheckedAt, r.CreatedAt, r.Fleet = proxied != 0, timePtr(taken), timePtr(checked), fromMillis(created), fleet != 0 && !r.route53Challenge()
	r.ForeignValue = foreign != 0
	r.AttemptUntil = timePtr(until)
	r.MoveImportedAt = timePtr(imported)
	return r, nil
}

// PutCloudflareRecord records r, or what's recorded of its ID again: a step run again
// after a crash writes the same row.
func (t *Tx) PutCloudflareRecord(ctx context.Context, r CloudflareRecord) error {
	if r.State == "" {
		r.State = CloudflarePublished
	}
	_, err := t.exec(ctx, `INSERT INTO cloudflare_records (`+cloudflareRecordColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET provider = excluded.provider, provider_kind = excluded.provider_kind, zone_id = excluded.zone_id, zone = excluded.zone, name = excluded.name,
		type = excluded.type, content = excluded.content, proxied = excluded.proxied, ttl = excluded.ttl, comment = excluded.comment,
		route_id = excluded.route_id, change_id = excluded.change_id, taken_on_at = excluded.taken_on_at, replaced = excluded.replaced,
		state = excluded.state, checked_at = excluded.checked_at, fleet = excluded.fleet, server_id = excluded.server_id,
		create_nonce=excluded.create_nonce, attempt_until=excluded.attempt_until, foreign_value=excluded.foreign_value, provider_record_id=excluded.provider_record_id, withdrawal_action_id=excluded.withdrawal_action_id,
 move_imported_at = COALESCE(cloudflare_records.move_imported_at, excluded.move_imported_at),
		move_import_ttl = CASE WHEN cloudflare_records.move_imported_at IS NULL THEN excluded.move_import_ttl ELSE cloudflare_records.move_import_ttl END`,
		r.ID, r.Provider, r.ProviderKind, r.ZoneID, r.Zone, strings.ToLower(r.Name), r.Type, r.Content, boolInt(r.Proxied), r.TTL, r.Comment, r.RouteID, r.ChangeID,
		nullMillis(r.TakenOnAt), r.Replaced, r.State, nullMillis(r.CheckedAt), millis(r.CreatedAt), boolInt(r.Fleet || r.route53Challenge()), r.ServerID, nullMillis(r.MoveImportedAt), r.MoveImportTTL, r.CreateNonce, nullMillis(r.AttemptUntil), boolInt(r.ForeignValue), r.ProviderRecordID, r.WithdrawalActionID)
	if t.unique(err) {
		return fmt.Errorf("a %s record at %s is kept already under another ID, so this one can't be kept beside it, and the change stops here. Plan it again, and if it stops the same way, report it: %w", r.Type, r.Name, ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("can't record the DNS record at %s: %w", r.Name, err)
	}
	return nil
}

// CloudflarePendingType is the type of a row that keeps a record made by hand,
// whole, before a replace deletes it: no record at Cloudflare has its ID, and no
// listing of records holds it.
const CloudflarePendingType = "pending"

// CloudflareRecordsOf lists the records written or taken on for a route.
func (t *Tx) CloudflareRecordsOf(ctx context.Context, routeID string) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE route_id = ? AND type <> 'pending' ORDER BY name, type`, routeID)
}

// CloudflareRecordsIn lists the records Dockwell holds in a zone.
func (t *Tx) CloudflareRecordsIn(ctx context.Context, zoneID string) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE zone_id = ? AND type <> 'pending' ORDER BY name, type`, zoneID)
}

// CloudflareRecordsInProvider lists the records Dockwell holds in a provider's zone.
func (t *Tx) CloudflareRecordsInProvider(ctx context.Context, provider, zoneID string) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE provider = ? AND zone_id = ? AND type <> 'pending' ORDER BY name, type`, provider, zoneID)
}

// CloudflareRecordsAll lists every record Dockwell holds, for the drift timer.
func (t *Tx) CloudflareRecordsAll(ctx context.Context) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE type <> 'pending' ORDER BY zone_id, name, type`)
}

// CloudflarePendingOf lists what a route's replaces kept of records made by hand,
// before their deletes, whose writes haven't landed yet.
func (t *Tx) CloudflarePendingOf(ctx context.Context, routeID string) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE route_id = ? AND type = 'pending' ORDER BY name`, routeID)
}

// CloudflarePendingAll lists every record made by hand that Dockwell keeps a copy of,
// by name.
func (t *Tx) CloudflarePendingAll(ctx context.Context) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE type = 'pending' ORDER BY name`)
}

// CloudflareRecordByID returns the row of a record by its ID at Cloudflare, or
// ErrNotFound.
func (t *Tx) CloudflareRecordByID(ctx context.Context, id string) (CloudflareRecord, error) {
	r, err := scanCloudflareRecord(t.queryRow(ctx, `SELECT `+cloudflareRecordColumns+` FROM cloudflare_records WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return CloudflareRecord{}, fmt.Errorf("the record %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return CloudflareRecord{}, fmt.Errorf("can't read the record %s: %w", id, err)
	}
	return r, nil
}

// CloudflareRecordAt returns the record Dockwell holds of a type at a name, or
// ErrNotFound.
func (t *Tx) CloudflareRecordAt(ctx context.Context, zoneID, name, typ string) (CloudflareRecord, error) {
	r, err := scanCloudflareRecord(t.queryRow(ctx, `SELECT `+cloudflareRecordColumns+` FROM cloudflare_records WHERE zone_id = ? AND name = ? AND type = ?`, zoneID, strings.ToLower(name), typ))
	if errors.Is(err, sql.ErrNoRows) {
		return CloudflareRecord{}, fmt.Errorf("a record of %s at %s: %w", typ, name, ErrNotFound)
	}
	if err != nil {
		return CloudflareRecord{}, fmt.Errorf("can't read the record at %s: %w", name, err)
	}
	return r, nil
}

func (t *Tx) cloudflareRecords(ctx context.Context, where string, args ...any) ([]CloudflareRecord, error) {
	rows, err := t.query(ctx, `SELECT `+cloudflareRecordColumns+` FROM cloudflare_records `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("can't list DNS records written at Cloudflare: %w", err)
	}
	defer rows.Close()
	var out []CloudflareRecord
	for rows.Next() {
		r, err := scanCloudflareRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read a DNS record written at Cloudflare: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteCloudflareRecord forgets a record, once it's deleted at Cloudflare or let go.
func (t *Tx) DeleteCloudflareRecord(ctx context.Context, id string) error {
	var routeID string
	err := t.queryRow(ctx, `DELETE FROM cloudflare_records WHERE id = ? RETURNING route_id`, id).Scan(&routeID)
	if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("can't forget the DNS record %s: %w", id, err)
	}
	if routeID == "" {
		return nil
	}
	_, err = t.exec(ctx, `DELETE FROM dns_write_intents WHERE route_id = ?
		AND NOT EXISTS (SELECT 1 FROM cloudflare_records WHERE route_id = ? AND type <> ?)`, routeID, routeID, CloudflarePendingType)
	return err
}

// SetWithdrawal saves the outstanding Hetzner action without replacing any
// other receipt fields. A zero action ID has a bounded reconciliation window.
func (t *Tx) SetWithdrawal(ctx context.Context, id, state string, actionID int64, until *time.Time, now time.Time) error {
	_, err := t.exec(ctx, `UPDATE cloudflare_records SET state=?, withdrawal_action_id=?, attempt_until=?, checked_at=? WHERE id=?`,
		state, actionID, nullMillis(until), millis(now), id)
	return err
}

// MarkCloudflareRecord says what the drift timer found of a record.
func (t *Tx) MarkCloudflareRecord(ctx context.Context, id, state string, at time.Time) error {
	if _, err := t.exec(ctx, `UPDATE cloudflare_records SET state = ?, checked_at = ? WHERE id = ?`, state, millis(at), id); err != nil {
		return fmt.Errorf("can't mark the DNS record %s: %w", id, err)
	}
	return nil
}

// CloudflareRule is a tunnel's rule Dockwell wrote or took on.
type CloudflareRule struct {
	TunnelID, Hostname, Path, Account, Provider, Zone, Service string
	// ReadDoc and WrittenDoc are the tunnel's document as read before the write and
	// as written, for the record (ADR 0104, section 4).
	ReadDoc, WrittenDoc string
	Version             int
	ChangeID            string
	TakenOnAt           *time.Time
	// Replaced is the rule as it was before Move it to Dockwell, as JSON.
	Replaced  string
	State     string
	CheckedAt *time.Time
	CreatedAt time.Time
	// ServerID is the server whose proxy the rule sends to: empty for one written
	// before it was kept.
	ServerID string
}

const cloudflareRuleColumns = `tunnel_id, hostname, path, account, provider, zone, service, read_doc, written_doc, version, change_id, taken_on_at, replaced, state, checked_at, created_at, server_id`

func scanCloudflareRule(row interface{ Scan(...any) error }) (CloudflareRule, error) {
	var r CloudflareRule
	var taken, checked sql.NullInt64
	var created int64
	if err := row.Scan(&r.TunnelID, &r.Hostname, &r.Path, &r.Account, &r.Provider, &r.Zone, &r.Service, &r.ReadDoc, &r.WrittenDoc, &r.Version, &r.ChangeID, &taken, &r.Replaced, &r.State, &checked, &created, &r.ServerID); err != nil {
		return CloudflareRule{}, err
	}
	r.TakenOnAt, r.CheckedAt, r.CreatedAt = timePtr(taken), timePtr(checked), fromMillis(created)
	return r, nil
}

// PutCloudflareRule records r, or what's recorded of its tunnel, hostname and path
// again.
func (t *Tx) PutCloudflareRule(ctx context.Context, r CloudflareRule) error {
	if r.State == "" {
		r.State = CloudflarePublished
	}
	_, err := t.exec(ctx, `INSERT INTO cloudflare_rules (`+cloudflareRuleColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tunnel_id, hostname, path) DO UPDATE SET account = excluded.account, provider = excluded.provider, zone = excluded.zone,
		service = excluded.service, read_doc = excluded.read_doc, written_doc = excluded.written_doc, version = excluded.version,
		change_id = excluded.change_id, taken_on_at = excluded.taken_on_at, replaced = excluded.replaced, state = excluded.state,
		checked_at = excluded.checked_at, server_id = excluded.server_id`,
		r.TunnelID, strings.ToLower(r.Hostname), r.Path, r.Account, r.Provider, r.Zone, r.Service, r.ReadDoc, r.WrittenDoc, r.Version,
		r.ChangeID, nullMillis(r.TakenOnAt), r.Replaced, r.State, nullMillis(r.CheckedAt), millis(r.CreatedAt), r.ServerID)
	if err != nil {
		return fmt.Errorf("can't record the rule %s in the tunnel: %w", r.Hostname, err)
	}
	return nil
}

// CloudflareRulesOf lists the rules Dockwell holds in a tunnel.
func (t *Tx) CloudflareRulesOf(ctx context.Context, tunnelID string) ([]CloudflareRule, error) {
	return t.cloudflareRules(ctx, `WHERE tunnel_id = ? AND state NOT IN ('kept', 'moving') ORDER BY hostname, path`, tunnelID)
}

// CloudflareRulesAll lists every rule Dockwell holds, for the drift timer.
func (t *Tx) CloudflareRulesAll(ctx context.Context) ([]CloudflareRule, error) {
	return t.cloudflareRules(ctx, `WHERE state NOT IN ('kept', 'moving') ORDER BY tunnel_id, hostname, path`)
}

// CloudflareRuleAt returns what's recorded of a rule in a tunnel for hostname and
// path, held or kept (CloudflareRuleKept), or ErrNotFound.
func (t *Tx) CloudflareRuleAt(ctx context.Context, tunnelID, hostname, path string) (CloudflareRule, error) {
	r, err := scanCloudflareRule(t.queryRow(ctx, `SELECT `+cloudflareRuleColumns+` FROM cloudflare_rules WHERE tunnel_id = ? AND hostname = ? AND path = ?`, tunnelID, strings.ToLower(hostname), path))
	if errors.Is(err, sql.ErrNoRows) {
		return CloudflareRule{}, fmt.Errorf("a rule %s in the tunnel: %w", hostname, ErrNotFound)
	}
	if err != nil {
		return CloudflareRule{}, fmt.Errorf("can't read the rule %s in the tunnel: %w", hostname, err)
	}
	return r, nil
}

func (t *Tx) cloudflareRules(ctx context.Context, where string, args ...any) ([]CloudflareRule, error) {
	rows, err := t.query(ctx, `SELECT `+cloudflareRuleColumns+` FROM cloudflare_rules `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("can't list tunnel rules written at Cloudflare: %w", err)
	}
	defer rows.Close()
	var out []CloudflareRule
	for rows.Next() {
		r, err := scanCloudflareRule(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read a tunnel rule written at Cloudflare: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteCloudflareRule forgets a rule, once it's out of the tunnel or let go.
func (t *Tx) DeleteCloudflareRule(ctx context.Context, tunnelID, hostname, path string) error {
	if _, err := t.exec(ctx, `DELETE FROM cloudflare_rules WHERE tunnel_id = ? AND hostname = ? AND path = ?`, tunnelID, strings.ToLower(hostname), path); err != nil {
		return fmt.Errorf("can't forget the rule %s: %w", hostname, err)
	}
	return nil
}

// MarkCloudflareRule says what the drift timer found of a rule.
func (t *Tx) MarkCloudflareRule(ctx context.Context, tunnelID, hostname, path, state string, at time.Time) error {
	if _, err := t.exec(ctx, `UPDATE cloudflare_rules SET state = ?, checked_at = ? WHERE tunnel_id = ? AND hostname = ? AND path = ?`,
		state, millis(at), tunnelID, strings.ToLower(hostname), path); err != nil {
		return fmt.Errorf("can't mark the rule %s: %w", hostname, err)
	}
	return nil
}

// CloudflareZoneMode is a zone Dockwell set to Full (strict) for an admin, with the
// mode it had before.
type CloudflareZoneMode struct {
	ZoneID, Provider, Zone, Was, ChangeID string
	SetAt                                 time.Time
}

// PutCloudflareZoneMode records that Dockwell sets a zone's mode, and what it was, as
// a step does before it writes, so a crash between the two loses nothing.
func (t *Tx) PutCloudflareZoneMode(ctx context.Context, m CloudflareZoneMode) error {
	_, err := t.exec(ctx, `INSERT INTO cloudflare_zone_modes (zone_id, provider, zone, was, change_id, set_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (zone_id) DO UPDATE SET provider = excluded.provider, zone = excluded.zone, was = excluded.was, change_id = excluded.change_id, set_at = excluded.set_at`,
		m.ZoneID, m.Provider, m.Zone, m.Was, m.ChangeID, millis(m.SetAt))
	if err != nil {
		return fmt.Errorf("can't record %s's mode: %w", m.Zone, err)
	}
	return nil
}

// CloudflareZoneModeOf returns what's recorded of a zone's mode, or ErrNotFound.
func (t *Tx) CloudflareZoneModeOf(ctx context.Context, zoneID string) (CloudflareZoneMode, error) {
	var m CloudflareZoneMode
	var at int64
	err := t.queryRow(ctx, `SELECT zone_id, provider, zone, was, change_id, set_at FROM cloudflare_zone_modes WHERE zone_id = ?`, zoneID).
		Scan(&m.ZoneID, &m.Provider, &m.Zone, &m.Was, &m.ChangeID, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return CloudflareZoneMode{}, fmt.Errorf("the zone %s's mode: %w", zoneID, ErrNotFound)
	}
	if err != nil {
		return CloudflareZoneMode{}, fmt.Errorf("can't read the zone %s's mode: %w", zoneID, err)
	}
	m.SetAt = fromMillis(at)
	return m, nil
}

// DeleteCloudflareZoneMode forgets a zone's mode, once it's put back or let go.
func (t *Tx) DeleteCloudflareZoneMode(ctx context.Context, zoneID string) error {
	if _, err := t.exec(ctx, `DELETE FROM cloudflare_zone_modes WHERE zone_id = ?`, zoneID); err != nil {
		return fmt.Errorf("can't forget the zone %s's mode: %w", zoneID, err)
	}
	return nil
}

// CloudflareTunnel is a tunnel Dockwell writes to: the version of its document it
// last read.
type CloudflareTunnel struct {
	TunnelID, Account string
	SeenVersion       int
	CheckedAt         *time.Time
}

// SawTunnel records the version of a tunnel's document last read.
func (t *Tx) SawTunnel(ctx context.Context, tunnelID, account string, version int, at time.Time) error {
	_, err := t.exec(ctx, `INSERT INTO cloudflare_tunnels (tunnel_id, account, seen_version, checked_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (tunnel_id) DO UPDATE SET account = excluded.account, seen_version = excluded.seen_version, checked_at = excluded.checked_at`,
		tunnelID, account, version, millis(at))
	if err != nil {
		return fmt.Errorf("can't record the tunnel's version: %w", err)
	}
	return nil
}

// CloudflareTunnelOf returns what's recorded of a tunnel, or ErrNotFound.
func (t *Tx) CloudflareTunnelOf(ctx context.Context, tunnelID string) (CloudflareTunnel, error) {
	var c CloudflareTunnel
	var checked sql.NullInt64
	err := t.queryRow(ctx, `SELECT tunnel_id, account, seen_version, checked_at FROM cloudflare_tunnels WHERE tunnel_id = ?`, tunnelID).
		Scan(&c.TunnelID, &c.Account, &c.SeenVersion, &checked)
	if errors.Is(err, sql.ErrNoRows) {
		return CloudflareTunnel{}, fmt.Errorf("the tunnel %s: %w", tunnelID, ErrNotFound)
	}
	if err != nil {
		return CloudflareTunnel{}, fmt.Errorf("can't read the tunnel %s: %w", tunnelID, err)
	}
	c.CheckedAt = timePtr(checked)
	return c, nil
}

// LockTunnel makes holder the one writer of a tunnel until until, and says whether it
// is: a lock another holds, and hasn't run out by now, stays theirs. A holder that
// has it already takes it again, its lease longer.
func (t *Tx) LockTunnel(ctx context.Context, tunnelID, holder string, now, until time.Time) (bool, error) {
	if holder == "" {
		return false, errors.New("a tunnel's lock needs a holder")
	}
	_, err := t.exec(ctx, `INSERT INTO cloudflare_tunnels (tunnel_id, lock_holder, lock_until) VALUES (?, ?, ?)
		ON CONFLICT (tunnel_id) DO UPDATE SET lock_holder = excluded.lock_holder, lock_until = excluded.lock_until
		WHERE cloudflare_tunnels.lock_holder = '' OR cloudflare_tunnels.lock_holder = excluded.lock_holder OR cloudflare_tunnels.lock_until < ?`,
		tunnelID, holder, millis(until), millis(now))
	if err != nil {
		return false, fmt.Errorf("can't lock the tunnel %s: %w", tunnelID, err)
	}
	var got string
	if err := t.queryRow(ctx, `SELECT lock_holder FROM cloudflare_tunnels WHERE tunnel_id = ?`, tunnelID).Scan(&got); err != nil {
		return false, fmt.Errorf("can't read the tunnel %s's lock: %w", tunnelID, err)
	}
	return got == holder, nil
}

// UnlockTunnel lets a tunnel go, if holder holds it.
func (t *Tx) UnlockTunnel(ctx context.Context, tunnelID, holder string) error {
	if _, err := t.exec(ctx, `UPDATE cloudflare_tunnels SET lock_holder = '', lock_until = 0 WHERE tunnel_id = ? AND lock_holder = ?`, tunnelID, holder); err != nil {
		return fmt.Errorf("can't unlock the tunnel %s: %w", tunnelID, err)
	}
	return nil
}

// ReaddressCloudflareRecord changes what a fleet route's record of one server holds,
// as its server's address changed, under the ID it has now (ADR 0120).
func (t *Tx) ReaddressCloudflareRecord(ctx context.Context, id, newID, content string) error {
	if _, err := t.exec(ctx, `UPDATE cloudflare_records SET id = ?, content = ? WHERE id = ?`, newID, content, id); err != nil {
		return fmt.Errorf("can't change the record kept for %s: %w", id, err)
	}
	return nil
}
