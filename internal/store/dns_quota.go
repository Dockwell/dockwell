// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// QuotaLimit is one rolling window of one scope a DNS provider limits by
// (ADR 0143, section 3). Counts are kept in buckets a tenth of the window long,
// and a window sums every bucket that overlaps it, so it can only overcount.
type QuotaLimit struct {
	// Scope is what the provider counts by, such as desec:domain:example.com.
	Scope string
	// Period names the window, such as "minute" or "day:keeper".
	Period string
	Span   time.Duration
	Max    int
	// Also names further scopes whose rows count in this window too, such as a
	// restore's bound for every scope of its class (desec:domain:*), or the
	// unknown-account pool a known deSEC account may have spent through.
	Also []string
	// CheckOnly has the window checked for room but not counted in, as a
	// deSEC account an unknown-account token may belong to: its request is
	// counted once, in the pool, which every known account's windows sum.
	CheckOnly bool
}

func (l QuotaLimit) bucket() time.Duration { return max(l.Span/10, 100*time.Millisecond) }

// QuotaBlocked says when a spent window allows a request again.
type QuotaBlocked struct {
	Limit QuotaLimit
	Until time.Time
}

func (b *QuotaBlocked) Error() string {
	return fmt.Sprintf("the %s request budget for %s is spent until %s", b.Limit.Period, b.Limit.Scope, b.Until.UTC().Format(time.RFC3339))
}

// blockPeriod keeps a provider's own refusal (429 with Retry-After) as a row
// whose start is when it ends.
const blockPeriod = "refused"

// SpendDNSQuota counts one request in every limit, or none: when any window is
// spent, it changes nothing and says when the first room opens. With dry set it
// only reads, so it runs in a read-only transaction.
func (t *Tx) SpendDNSQuota(ctx context.Context, now time.Time, limits []QuotaLimit, dry bool) error {
	var blocked *QuotaBlocked
	later := func(l QuotaLimit, until time.Time) {
		if blocked == nil || until.After(blocked.Until) {
			blocked = &QuotaBlocked{Limit: l, Until: until}
		}
	}
	seen := map[string]bool{}
	for _, l := range limits {
		// A provider's refusal holds its scope, and every window that sums it:
		// a hold on the unknown-account pool holds a newly known account too.
		for _, scope := range append([]string{l.Scope}, l.Also...) {
			if seen[scope] {
				continue
			}
			seen[scope] = true
			var end int64
			err := t.queryRow(ctx, "SELECT COALESCE(MAX(start),0) FROM dns_quota_windows WHERE scope=? AND period=?", scope, blockPeriod).Scan(&end)
			if err != nil {
				return err
			}
			if end > millis(now) {
				later(QuotaLimit{Scope: scope, Period: blockPeriod}, fromMillis(end))
			}
		}
		b := l.bucket()
		from := now.Add(-l.Span - b)
		if !dry {
			if _, err := t.exec(ctx, "DELETE FROM dns_quota_windows WHERE scope=? AND period=? AND start<=?", l.Scope, l.Period, millis(from)); err != nil {
				return err
			}
		}
		scopes := append([]string{l.Scope}, l.Also...)
		args := []any{l.Period, millis(from)}
		for _, s := range scopes {
			args = append(args, s)
		}
		rows, err := t.query(ctx, "SELECT start, SUM(count) FROM dns_quota_windows WHERE period=? AND start>? AND scope IN (?"+strings.Repeat(",?", len(scopes)-1)+") GROUP BY start ORDER BY start", args...)
		if err != nil {
			return err
		}
		type part struct{ start, count int64 }
		var parts []part
		var used int64
		for rows.Next() {
			var p part
			if err := rows.Scan(&p.start, &p.count); err != nil {
				_ = rows.Close()
				return err
			}
			parts = append(parts, p)
			used += p.count
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if used+1 <= int64(l.Max) {
			continue
		}
		// Room opens once enough of the oldest buckets leave the window.
		for _, p := range parts {
			used -= p.count
			if used+1 <= int64(l.Max) {
				later(l, fromMillis(p.start).Add(b+l.Span))
				break
			}
		}
		if used+1 > int64(l.Max) {
			later(l, now.Add(l.Span))
		}
	}
	if blocked != nil {
		return blocked
	}
	if dry {
		return nil
	}
	for _, l := range limits {
		if l.CheckOnly {
			continue
		}
		b := l.bucket()
		start := now.Truncate(b)
		if _, err := t.exec(ctx, `INSERT INTO dns_quota_windows(scope,period,start,count) VALUES(?,?,?,1)
 ON CONFLICT(scope,period,start) DO UPDATE SET count=dns_quota_windows.count+1`, l.Scope, l.Period, millis(start)); err != nil {
			return err
		}
	}
	return nil
}

// AddDNSQuota counts n more in a window's current bucket, as a restore's bound
// for what a control plane running from an older copy could have spent.
func (t *Tx) AddDNSQuota(ctx context.Context, now time.Time, l QuotaLimit, n int) error {
	if n <= 0 {
		return nil
	}
	_, err := t.exec(ctx, `INSERT INTO dns_quota_windows(scope,period,start,count) VALUES(?,?,?,?)
 ON CONFLICT(scope,period,start) DO UPDATE SET count=dns_quota_windows.count+excluded.count`, l.Scope, l.Period, millis(now.Truncate(l.bucket())), n)
	return err
}

// BlockDNSQuota keeps a provider's refusal of a scope until a time, so no
// request of that scope goes before it.
func (t *Tx) BlockDNSQuota(ctx context.Context, scope string, until time.Time) error {
	_, err := t.exec(ctx, `INSERT INTO dns_quota_windows(scope,period,start,count) VALUES(?,?,?,0) ON CONFLICT(scope,period,start) DO NOTHING`, scope, blockPeriod, millis(until))
	if err != nil {
		return err
	}
	_, err = t.exec(ctx, "DELETE FROM dns_quota_windows WHERE scope=? AND period=? AND start<?", scope, blockPeriod, millis(until.Add(-48*time.Hour)))
	return err
}

// DNSQuotaScopes lists the scopes with counts kept under a prefix, such as
// every deSEC account Dockwell has seen.
func (t *Tx) DNSQuotaScopes(ctx context.Context, prefix string) ([]string, error) {
	rows, err := t.query(ctx, "SELECT DISTINCT scope FROM dns_quota_windows ORDER BY scope")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if strings.HasPrefix(s, prefix) {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// DNSQuotaUsed is what a window holds now, its own rows and the rows that count
// for every scope of its class.
func (t *Tx) DNSQuotaUsed(ctx context.Context, now time.Time, l QuotaLimit) (int, error) {
	scopes := append([]string{l.Scope}, l.Also...)
	args := []any{l.Period, millis(now.Add(-l.Span - l.bucket()))}
	for _, s := range scopes {
		args = append(args, s)
	}
	var n int
	err := t.queryRow(ctx, "SELECT COALESCE(SUM(count),0) FROM dns_quota_windows WHERE period=? AND start>? AND scope IN (?"+strings.Repeat(",?", len(scopes)-1)+")", args...).Scan(&n)
	return n, err
}

// QuotaKeep is how long a window's rows can matter: the longest window, a day,
// and its bucket, with room to spare.
const QuotaKeep = 48 * time.Hour

// SweepDNSQuota deletes up to most rows that no window can sum any more,
// refusals that have ended included, and scopes nobody uses (a removed
// connection's, a restore's bound) with them. It says how many went.
func (t *Tx) SweepDNSQuota(ctx context.Context, now time.Time, most int) (int64, error) {
	res, err := t.exec(ctx, `DELETE FROM dns_quota_windows WHERE (scope, period, start) IN (
 SELECT scope, period, start FROM dns_quota_windows
 WHERE (period <> ? AND start < ?) OR (period = ? AND start < ?) LIMIT ?)`,
		blockPeriod, millis(now.Add(-QuotaKeep)), blockPeriod, millis(now), most)
	if err != nil {
		return 0, fmt.Errorf("can't sweep DNS request counts: %w", err)
	}
	return res.RowsAffected()
}
