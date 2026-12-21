// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
)

const dnsHeld = "dns_guarded_held"

// HoldDNSInSnapshot is only for a staged backup restore, never a move. It keeps
// when the snapshot was taken, from which resuming bounds what the control plane
// running from it meanwhile could have spent at each provider.
func HoldDNSInSnapshot(ctx context.Context, path string, taken time.Time) error {
	db, err := openControlSnapshot(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "INSERT INTO settings(key,value,updated_at) VALUES (?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", dnsHeld, []byte(strconv.FormatInt(millis(taken), 10)), millis(time.Now()))
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "DELETE FROM settings WHERE key=?", dnsBudgeted)
	return err
}

// DNSHeldSince is when the snapshot of a held restore was taken, or the zero
// time when that isn't known, which a resume reads as the longest gap.
func (t *Tx) DNSHeldSince(ctx context.Context) (time.Time, error) {
	v, err := t.GetSetting(ctx, dnsHeld)
	if err != nil {
		return time.Time{}, err
	}
	n, err := strconv.ParseInt(string(v), 10, 64)
	if err != nil || n <= 1 {
		return time.Time{}, nil //nolint:nilerr // a hold from before slice 3 says "1"
	}
	return fromMillis(n), nil
}

// DNSWorkHeld checks whether the restored database still holds provider work:
// guarded DNS writes, and server deletions at cloud providers (ADR 0146).
func (t *Tx) DNSWorkHeld(ctx context.Context) (bool, error) {
	_, err := t.GetSetting(ctx, dnsHeld)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

const dnsBudgeted = "dns_guarded_budgeted"

// BudgetDNSResume runs set once per hold, with when the held snapshot was
// taken, so a resume that's tried again doesn't count the gap twice.
func (t *Tx) BudgetDNSResume(ctx context.Context, set func(since time.Time) error) error {
	if _, err := t.GetSetting(ctx, dnsBudgeted); err == nil {
		return nil
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	since, err := t.DNSHeldSince(ctx)
	if err != nil {
		return err
	}
	if err := set(since); err != nil {
		return err
	}
	return t.PutSetting(ctx, dnsBudgeted, []byte("1"))
}

// ResumeDNSWork discards old generations before opening the restored database to writers.
func (t *Tx) ResumeDNSWork(ctx context.Context) error {
	held, err := t.DNSWorkHeld(ctx)
	if err != nil || !held {
		return err
	}
	// Snapshots omit leases. Keep a live emergency writer started on this
	// restored plane fenced until its provider response and receipt commit.
	if _, err = t.exec(ctx, "DELETE FROM dns_rrset_leases WHERE holder NOT LIKE 'emergency:%' OR expires_at<=?", millis(time.Now())); err != nil {
		return err
	}
	if err := t.DeleteSetting(ctx, dnsBudgeted); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return t.DeleteSetting(ctx, dnsHeld)
}

// ErrDNSLease means another writer holds the lease or the generation expired.
var ErrDNSLease = errors.New("another DNS change still holds this record set. Dockwell couldn't start the update. Try again shortly")

type skipBusyDNSLeasesKey struct{}

// SkipBusyDNSLeases lets a periodic keeper try once and return to a busy
// record set on its next tick instead of delaying work on the other sets.
func SkipBusyDNSLeases(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipBusyDNSLeasesKey{}, true)
}

// WaitForDNSLease retries a busy record set for up to ten seconds (ADR 0143).
// Each attempt must release its transaction before returning ErrDNSLease.
// Only retry acquisition, never a provider write or a lost generation.
func WaitForDNSLease(ctx context.Context, attempt func(context.Context) error) error {
	if skip, _ := ctx.Value(skipBusyDNSLeasesKey{}).(bool); skip {
		return attempt(ctx)
	}
	wait, stop := context.WithTimeoutCause(ctx, 10*time.Second, ErrDNSLease)
	defer stop()
	for {
		if wait.Err() != nil {
			return context.Cause(wait)
		}
		err := attempt(wait)
		if err == nil {
			return nil
		}
		if wait.Err() != nil {
			return context.Cause(wait)
		}
		if !errors.Is(err, ErrDNSLease) {
			return err
		}
		select {
		case <-wait.Done():
			return context.Cause(wait)
		case <-time.After(50*time.Millisecond + rand.N(100*time.Millisecond)): //nolint:gosec // scheduling jitter only
		}
	}
}

// ErrDNSHeld refuses writes until the restored control plane is confirmed. The
// same hold keeps server deletions at cloud providers waiting (ADR 0146).
var ErrDNSHeld = errors.New("DNS changes and server deletions at providers are paused after the restore, so Dockwell won't update records at this provider. Stop the previous control plane, then resume provider work in Integrations")

// DNSLease identifies one writer and generation of an RRSet lock.
type DNSLease struct {
	Provider, ZoneID, Name, Type, Holder string
	Generation                           int64
	Until                                time.Time
}

// TakeDNSLease advances the generation only after release or expiry.
func (t *Tx) TakeDNSLease(ctx context.Context, l *DNSLease) error {
	held, err := t.DNSWorkHeld(ctx)
	if err != nil {
		return err
	}
	if held {
		return ErrDNSHeld
	}
	return t.takeDNSLease(ctx, l)
}

// TakeEmergencyDNSLease lets a compromised server's address be withdrawn even
// on a restored plane. It competes for exactly the same key as other writers.
func (t *Tx) TakeEmergencyDNSLease(ctx context.Context, l *DNSLease) error {
	if l.Type != "A" && l.Type != "AAAA" {
		return ErrDNSHeld
	}
	l.Holder = "emergency:" + l.Holder
	return t.takeDNSLease(ctx, l)
}

func (t *Tx) takeDNSLease(ctx context.Context, l *DNSLease) error {
	now := time.Now()
	l.Until = now.Add(45 * time.Second)
	err := t.queryRow(ctx, `INSERT INTO dns_rrset_leases (provider,zone_id,name,type,holder,generation,expires_at)
 VALUES(?,?,?,?,?,1,?) ON CONFLICT(provider,zone_id,name,type) DO UPDATE SET
 holder=excluded.holder, generation=dns_rrset_leases.generation+1, expires_at=excluded.expires_at
 WHERE dns_rrset_leases.expires_at<=? RETURNING generation`, l.Provider, l.ZoneID, l.Name, l.Type, l.Holder, millis(l.Until), millis(now)).Scan(&l.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDNSLease
	}
	return err
}

// ClearExpiredDNSLeases removes abandoned sets, including one-off marker names.
func (t *Tx) ClearExpiredDNSLeases(ctx context.Context) error {
	_, err := t.exec(ctx, "DELETE FROM dns_rrset_leases WHERE expires_at<=?", millis(time.Now()))
	return err
}

// FenceDNSLease takes a write lock until the receipt transaction commits.
func (t *Tx) FenceDNSLease(ctx context.Context, l DNSLease, release bool) error {
	if release {
		_, err := t.exec(ctx, "DELETE FROM dns_rrset_leases WHERE provider=? AND zone_id=? AND name=? AND type=? AND holder=? AND generation=?", l.Provider, l.ZoneID, l.Name, l.Type, l.Holder, l.Generation)
		return err
	}
	res, err := t.exec(ctx, `UPDATE dns_rrset_leases SET expires_at=expires_at WHERE provider=? AND zone_id=? AND name=? AND type=? AND holder=? AND generation=? AND expires_at>?`, l.Provider, l.ZoneID, l.Name, l.Type, l.Holder, l.Generation, millis(time.Now()))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrDNSLease
	}
	return nil
}

// DNSScope records one check for exactly one credential and name scope.
type DNSScope struct {
	Connection, Fingerprint, Zone, Type, Operation, NameScope string
	State                                                     int
}

// PutDNSScope saves the latest result for that scope.
func (t *Tx) PutDNSScope(ctx context.Context, s DNSScope) error {
	_, err := t.exec(ctx, `INSERT INTO dns_scope_checks(connection,fingerprint,zone,type,operation,name_scope,state,checked_at)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(connection,fingerprint,zone,type,operation,name_scope)
 DO UPDATE SET state=excluded.state,checked_at=excluded.checked_at`, s.Connection, s.Fingerprint, s.Zone, s.Type, s.Operation, s.NameScope, s.State, millis(time.Now()))
	return err
}

// DNSScope reads a result, returning unknown for an untested credential.
func (t *Tx) DNSScope(ctx context.Context, s DNSScope) (int, error) {
	var state int
	err := t.queryRow(ctx, `SELECT state FROM dns_scope_checks WHERE connection=? AND fingerprint=? AND zone=? AND type=? AND operation=? AND name_scope=?`, s.Connection, s.Fingerprint, s.Zone, s.Type, s.Operation, s.NameScope).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return state, err
}

// DNSPrincipal returns the principal observed for this exact credential.
func (t *Tx) DNSPrincipal(ctx context.Context, connection, fingerprint string) (string, error) {
	var arn string
	err := t.queryRow(ctx, `SELECT name_scope FROM dns_scope_checks WHERE connection=? AND fingerprint=? AND type='token' AND operation='principal' ORDER BY checked_at DESC LIMIT 1`, connection, fingerprint).Scan(&arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return arn, err
}

// RememberDNSMarker keeps an interrupted create separate from any later
// attempt with the same deterministic receipt ID.
func (t *Tx) RememberDNSMarker(ctx context.Context, r CloudflareRecord) error {
	_, err := t.exec(ctx, `INSERT INTO dns_create_markers(nonce,provider,zone_id,zone,receipt,expires_at)
 VALUES(?,?,?,?,?,?) ON CONFLICT(nonce) DO NOTHING`, r.CreateNonce, r.Provider, r.ZoneID, r.Zone, r.ID, millis(time.Now().Add(24*time.Hour)))
	return err
}

// DNSMarkers lists interrupted cleanup and late creates for the next drift check.
func (t *Tx) DNSMarkers(ctx context.Context) ([]CloudflareRecord, error) {
	rows, err := t.query(ctx, `SELECT nonce,provider,zone_id,zone,receipt FROM dns_create_markers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CloudflareRecord
	for rows.Next() {
		var r CloudflareRecord
		if err := rows.Scan(&r.CreateNonce, &r.Provider, &r.ZoneID, &r.Zone, &r.ID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ForgetDNSMarker retires a cleaned nonce and expired attempts.
func (t *Tx) ForgetDNSMarker(ctx context.Context, nonce string) error {
	_, err := t.exec(ctx, "DELETE FROM dns_create_markers WHERE nonce=? OR expires_at<?", nonce, millis(time.Now()))
	return err
}

// BindDNSScope retains only checks for the saved credential. Draft checks
// have no connection ID until the first revision is committed.
func (t *Tx) BindDNSScope(ctx context.Context, id, fingerprint string) error {
	if fingerprint == "" {
		_, err := t.exec(ctx, "DELETE FROM dns_scope_checks WHERE connection=?", id)
		return err
	}
	if _, err := t.exec(ctx, "DELETE FROM dns_scope_checks WHERE connection=? AND fingerprint<>?", id, fingerprint); err != nil {
		return err
	}
	if _, err := t.exec(ctx, `INSERT INTO dns_scope_checks(connection,fingerprint,zone,type,operation,name_scope,state,checked_at)
 SELECT ?,fingerprint,zone,type,operation,name_scope,state,checked_at FROM dns_scope_checks WHERE connection='' AND fingerprint=?
 ON CONFLICT(connection,fingerprint,zone,type,operation,name_scope) DO UPDATE SET state=excluded.state, checked_at=excluded.checked_at
 WHERE excluded.checked_at>=dns_scope_checks.checked_at`, id, fingerprint); err != nil {
		return err
	}
	_, err := t.exec(ctx, "DELETE FROM dns_scope_checks WHERE connection=''")
	return err
}

// UncertainDNSChallenges lists only unresolved proof attempts for this domain.
func (t *Tx) UncertainDNSChallenges(ctx context.Context, domain string) ([]CloudflareRecord, error) {
	return t.cloudflareRecords(ctx, `WHERE type='TXT' AND name=? AND state IN (?,?) ORDER BY id`, "_acme-challenge."+strings.TrimPrefix(domain, "*."), DNSWriting, DNSUnsure)
}
