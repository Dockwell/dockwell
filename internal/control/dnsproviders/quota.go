// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// Share is what a request is for, so a provider's daily cap is split into
// shares that nothing else may spend (ADR 0143, sections 3 and 7).
type Share string

// The shares of a daily cap.
const (
	// ShareOther pays for plans, connection checks and Check again.
	ShareOther Share = "other"
	// ShareKeeper pays for the record keeper's withdrawals.
	ShareKeeper Share = "keeper"
	// ShareRestore pays for the record keeper putting servers back. It draws on
	// the keeper's share, and stops before a domain's last writes of the day.
	ShareRestore Share = "restore"
	// ShareDNS01 pays for proving names by DNS-01.
	ShareDNS01 Share = "dns01"
	// ShareDrift pays for drift reads, paced to their part of the checks' share.
	ShareDrift Share = "drift"
	// ShareLive pays for Traffic path's live checks.
	ShareLive Share = "live"
)

type shareKey struct{}

// WithShare marks what the requests made under ctx are for.
func WithShare(ctx context.Context, s Share) context.Context {
	return context.WithValue(ctx, shareKey{}, s)
}

// deSEC's numbers, read from desec.readthedocs.io (rate-limits.html) on
// 2026-12-19. They match ADR 0143's reading of 2026-12-18. deSEC counts per
// account in sliding windows; RRset writes also per domain.
const (
	desecDayLimit       = 2000 // user: every request of an account, a day
	desecReadPerSecond  = 8    // dns_api_cheap 10/s, paced below
	desecReadPerMinute  = 40   // dns_api_cheap 50/min, paced below
	desecWritePerSecond = 1    // dns_api_per_domain_expensive 2/s, paced below
	desecWritePerMinute = 12   // dns_api_per_domain_expensive 15/min, paced below
	desecWritePerHour   = 100  // dns_api_per_domain_expensive 100/h
	desecWritePerDay    = 300  // dns_api_per_domain_expensive 300/day
	desecRestorePerDay  = 250  // a domain stops restoring servers here, and keeps withdrawing
	desecManagePerMin   = 40   // account_management_passive 50/min, paced below
	desecManagePerHour  = 500  // account_management_passive 600/h, paced below

	// The day's split (section 7): the keeper's withdrawals and restores, DNS-01,
	// drift and live checks, and the rest. They add up to the day.
	desecKeeperShare = 400
	desecDNS01Share  = 100
	desecChecksShare = 1000
	desecDriftShare  = 800 // of the checks' share, leaving 200 for live checks
	desecOtherShare  = 500
)

// DigitalOcean's numbers, from its API reference (docs.digitalocean.com,
// "Rate Limits") on 2026-12-19: 250 requests a minute and 5,000 an hour per
// token, every kind of request. Dockwell paces itself below both.
const (
	doPerMinute = 200
	doPerHour   = 4500
)

// DesecDriftEvery is how often drift may read each of a deSEC account's zones:
// the larger of 5 minutes and a day times the zones sharing its scope over the
// drift share, about 13 minutes for seven zones.
func DesecDriftEvery(zones int) time.Duration {
	return max(5*time.Minute, time.Duration(int64(24*time.Hour)*int64(max(zones, 1))/desecDriftShare))
}

// ErrBudget is a request that waits for its provider's request budget.
var ErrBudget = errors.New("the provider's request budget is spent")

// BudgetError says until when a share of a provider's budget is spent.
type BudgetError struct {
	Provider, Zone string
	Until          time.Time
	// Refused says the provider itself refused (429), not Dockwell's count.
	Refused bool
}

func (e *BudgetError) Error() string {
	at := e.Until.UTC().Format("15:04 UTC")
	switch {
	case e.Zone == "" && e.Refused:
		return fmt.Sprintf("%s refused the request: too many requests for this account. Records stay as they were. Dockwell tries again at %s", e.Provider, at)
	case e.Zone == "":
		return fmt.Sprintf("%s's request budget for this account is spent. Records stay as they were. Dockwell tries again at %s", e.Provider, at)
	case e.Refused:
		return fmt.Sprintf("%s refused the change for %s: too many requests. Records for %s stay as they were. Dockwell tries again at %s", e.Provider, e.Zone, e.Zone, at)
	}
	return fmt.Sprintf("%s's request budget for %s is spent. Records for %s stay as they were. Dockwell tries again at %s", e.Provider, e.Zone, e.Zone, at)
}

func (e *BudgetError) Unwrap() error { return ErrBudget }

// Budget counts a guarded client's requests in the store before each is sent,
// and paces them under the provider's limits (ADR 0143, section 3).
type Budget struct {
	DB  *store.DB
	Now func() time.Time
}

func (b *Budget) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

// Spend counts one request in every limit, waiting where a window of a minute
// or less opens before ctx's deadline, and otherwise refusing with when.
func (b *Budget) Spend(ctx context.Context, provider, zone string, limits []store.QuotaLimit) error {
	plan := func(context.Context, *store.Tx) ([]store.QuotaLimit, error) { return limits, nil }
	for {
		wait, err := b.spendPlan(ctx, provider, zone, plan)
		if err != nil || wait == 0 {
			return err
		}
		if err := pause(ctx, wait); err != nil {
			return err
		}
	}
}

// spendPlan makes one attempt to count a request in the limits plan chooses,
// inside the transaction that checks and counts them, so the scopes are those
// the store holds at that moment. It never sleeps: where only pacing stands in
// the way (a window of a minute or less, opening before ctx's deadline) it
// counts nothing and says how long to wait, so its caller can let others go
// meanwhile and then plan again from scratch. Otherwise it refuses with when.
func (b *Budget) spendPlan(ctx context.Context, provider, zone string, plan func(context.Context, *store.Tx) ([]store.QuotaLimit, error)) (time.Duration, error) {
	if b == nil || b.DB == nil {
		return 0, nil
	}
	now := b.now()
	err := b.DB.Update(ctx, func(tx *store.Tx) error {
		limits, err := plan(ctx, tx)
		if err != nil {
			return err
		}
		return tx.SpendDNSQuota(ctx, now, limits, false)
	})
	var spent *store.QuotaBlocked
	if !errors.As(err, &spent) {
		return 0, err
	}
	wait := spent.Until.Sub(now)
	deadline, bounded := ctx.Deadline()
	if spent.Limit.Span > time.Minute || spent.Limit.Span == 0 || bounded && wait > time.Until(deadline) {
		return 0, &BudgetError{Provider: provider, Zone: zone, Until: spent.Until, Refused: spent.Limit.Period == "refused"}
	}
	return max(wait, time.Millisecond), nil
}

// pause waits d, or until ctx ends.
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Blocked says until when a request with these limits would wait, or the zero
// time when it could go now. It counts nothing.
func (b *Budget) Blocked(ctx context.Context, limits []store.QuotaLimit) (time.Time, error) {
	if b == nil || b.DB == nil {
		return time.Time{}, nil
	}
	err := b.DB.View(ctx, func(tx *store.Tx) error { return tx.SpendDNSQuota(ctx, b.now(), limits, true) })
	var spent *store.QuotaBlocked
	if errors.As(err, &spent) {
		return spent.Until, nil
	}
	return time.Time{}, err
}

// Refused keeps a provider's 429 and its Retry-After for every scope it
// names, in a context of its own that the request's cancellation doesn't
// reach, bounded so a stuck store can't hold the lane for long. A failure to
// keep it is returned: the request then fails, rather than look kept.
func (b *Budget) Refused(ctx context.Context, scopes []string, after time.Duration) error {
	if b == nil || b.DB == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	until := b.now().Add(min(max(after, time.Second), maxRetryAfter))
	err := b.DB.Update(ctx, func(tx *store.Tx) error {
		for _, s := range scopes {
			if err := tx.BlockDNSQuota(ctx, s, until); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("the provider said too many requests, and Dockwell couldn't keep when to ask again, so it sent nothing more. Check the control plane's store: %w", err)
	}
	return nil
}

// Scope classes, and the scope whose rows count for every scope of a class: a
// restore's bound on what was spent meanwhile.
const (
	desecDomainClass    = "desec:domain:"
	desecAccountClass   = "desec:account:"
	route53AccountClass = "route53:account:"
	route53PerSecond    = 4
	doTokenClass        = "digitalocean:token:"
	// desecUnknown is the pool every deSEC token whose account Dockwell can't
	// see counts against, beside every known account.
	desecUnknown = desecAccountClass + "unknown"
)

func limit(scope, class, period string, span time.Duration, most int) store.QuotaLimit {
	return store.QuotaLimit{Scope: scope, Period: period, Span: span, Max: most, Also: []string{class + "*"}}
}

// knownDesecAccounts is every deSEC account scope with counts kept.
func knownDesecAccounts(ctx context.Context, tx *store.Tx) ([]string, error) {
	var out []string
	scopes, err := tx.DNSQuotaScopes(ctx, desecAccountClass)
	for _, s := range scopes {
		if s != desecUnknown && !strings.HasSuffix(s, "*") {
			out = append(out, s)
		}
	}
	return out, err
}

// view reads the budget's store, or nothing without one.
func (b *Budget) view(ctx context.Context, fn func(*store.Tx) error) error {
	if b == nil || b.DB == nil {
		return fn(nil)
	}
	return b.DB.View(ctx, fn)
}

// desecAccountsTx is every account scope a 429 holds: the token's own account
// when it can see it, otherwise the unknown pool and every known account, as
// the token may be in any of them. A known account's windows also sum the
// pool, so a hold on the pool holds a newly known account too.
func desecAccountsTx(ctx context.Context, tx *store.Tx, account string) ([]string, error) {
	if account != "" {
		return []string{desecAccountClass + account}, nil
	}
	out := []string{desecUnknown}
	if tx == nil {
		return out, nil
	}
	known, err := knownDesecAccounts(ctx, tx)
	return append(out, known...), err
}

// desecAccounts is desecAccountsTx in a read of its own.
func (b *Budget) desecAccounts(ctx context.Context, account string) ([]string, error) {
	var out []string
	err := b.view(ctx, func(tx *store.Tx) error { var e error; out, e = desecAccountsTx(ctx, tx, account); return e })
	return out, err
}

// desecKind is what a deSEC request is, as deSEC limits it.
type desecKind int

const (
	desecRead desecKind = iota
	desecWrite
	desecManage
)

// accountWindows is every account-wide window a deSEC request of kind and
// share counts in, at one scope.
func accountWindows(scope string, share Share, kind desecKind, also []string, checkOnly bool) []store.QuotaLimit {
	w := func(period string, span time.Duration, most int) store.QuotaLimit {
		l := limit(scope, desecAccountClass, period, span, most)
		l.Also = append(l.Also, also...)
		l.CheckOnly = checkOnly
		return l
	}
	out := []store.QuotaLimit{w("day", 24*time.Hour, desecDayLimit)}
	switch share {
	case ShareKeeper, ShareRestore:
		out = append(out, w("day:keeper", 24*time.Hour, desecKeeperShare))
	case ShareDNS01:
		out = append(out, w("day:dns01", 24*time.Hour, desecDNS01Share))
	case ShareDrift:
		out = append(out, w("day:checks", 24*time.Hour, desecChecksShare), w("day:drift", 24*time.Hour, desecDriftShare))
	case ShareLive:
		out = append(out, w("day:checks", 24*time.Hour, desecChecksShare))
	default:
		out = append(out, w("day:other", 24*time.Hour, desecOtherShare))
	}
	switch kind {
	case desecRead:
		out = append(out, w("second:read", time.Second, desecReadPerSecond), w("minute:read", time.Minute, desecReadPerMinute))
	case desecManage:
		out = append(out, w("minute:manage", time.Minute, desecManagePerMin), w("hour:manage", time.Hour, desecManagePerHour))
	case desecWrite:
	}
	return out
}

// desecLimits is desecLimitsTx in a read of its own, for a dry check.
func (b *Budget) desecLimits(ctx context.Context, account, domain string, kind desecKind, share Share) ([]store.QuotaLimit, error) {
	var out []store.QuotaLimit
	err := b.view(ctx, func(tx *store.Tx) error {
		var e error
		out, e = desecLimitsTx(ctx, tx, account, domain, kind, share)
		return e
	})
	return out, err
}

// desecLimitsTx is every window one deSEC request counts in.
//
// A token whose account Dockwell can see counts in that account; the
// account's windows also sum the unknown-account pool, so what any token spent
// before its account was known, or while it couldn't say, still counts for
// the account, once. A token that can't see its account counts in the pool,
// and needs room in every known account's windows too, as it may be in any.
func desecLimitsTx(ctx context.Context, tx *store.Tx, account, domain string, kind desecKind, share Share) ([]store.QuotaLimit, error) {
	var out []store.QuotaLimit
	if account != "" {
		out = accountWindows(desecAccountClass+account, share, kind, []string{desecUnknown}, false)
	} else {
		out = accountWindows(desecUnknown, share, kind, nil, false)
		var known []string
		if tx != nil {
			var err error
			if known, err = knownDesecAccounts(ctx, tx); err != nil {
				return nil, err
			}
		}
		for _, a := range known {
			out = append(out, accountWindows(a, share, kind, []string{desecUnknown}, true)...)
		}
	}
	if kind == desecWrite {
		d := desecDomainClass + domain
		day := desecWritePerDay
		if share == ShareRestore {
			day = desecRestorePerDay
		}
		out = append(out,
			limit(d, desecDomainClass, "second", time.Second, desecWritePerSecond),
			limit(d, desecDomainClass, "minute", time.Minute, desecWritePerMinute),
			limit(d, desecDomainClass, "hour", time.Hour, desecWritePerHour),
			// The restore cap is a lower ceiling on the same day's count.
			limit(d, desecDomainClass, "day", 24*time.Hour, day))
	}
	return out, nil
}

func doLimits(token string) []store.QuotaLimit {
	scope := doTokenClass + token
	return []store.QuotaLimit{
		limit(scope, doTokenClass, "minute", time.Minute, doPerMinute),
		limit(scope, doTokenClass, "hour", time.Hour, doPerHour),
	}
}

// pace is one window Dockwell's own pacing keeps a kind of request under.
type pace struct {
	span time.Duration
	most int
}

// paced is the most requests a set of paces lets through in any stretch of
// length d, bursts included: each window allows its most once per span it
// overlaps.
func paced(d time.Duration, paces []pace) int {
	n := math.MaxInt
	for _, p := range paces {
		n = min(n, p.most*int(math.Ceil(d.Seconds()/p.span.Seconds())))
	}
	return n
}

var (
	desecReads   = []pace{{time.Second, desecReadPerSecond}, {time.Minute, desecReadPerMinute}}
	desecManages = []pace{{time.Minute, desecManagePerMin}, {time.Hour, desecManagePerHour}}
	desecWrites  = []pace{{time.Second, desecWritePerSecond}, {time.Minute, desecWritePerMinute}, {time.Hour, desecWritePerHour}, {24 * time.Hour, desecWritePerDay}}
	doPaces      = []pace{{time.Minute, doPerMinute}, {time.Hour, doPerHour}}
)

// ResumeBudgets sets every window after a restore no lower than the most the
// control plane running from the older copy could have spent in it between
// the snapshot and now (ADR 0143, section 3): for each window, what its own
// pacing allows in the stretch of the gap the window covers, bursts and every
// kind of request it counts included, capped at the window's limit.
// desecDomains is how many deSEC zones the restored copy writes in, as each
// paces its writes on its own. An unknown snapshot time reads as a whole day.
func ResumeBudgets(ctx context.Context, tx *store.Tx, taken, now time.Time, desecDomains int) error {
	gap := now.Sub(taken)
	if taken.IsZero() || gap > 24*time.Hour {
		gap = 24 * time.Hour
	}
	gap = max(gap, time.Second)
	domains := max(desecDomains, 1)
	all := func(d time.Duration) int {
		return paced(d, desecReads) + paced(d, desecManages) + domains*paced(d, desecWrites)
	}
	type window struct {
		period string
		span   time.Duration
		most   int
		spent  func(time.Duration) int
	}
	reads := func(d time.Duration) int { return paced(d, desecReads) }
	manage := func(d time.Duration) int { return paced(d, desecManages) }
	writes := func(d time.Duration) int { return paced(d, desecWrites) }
	do := func(d time.Duration) int { return paced(d, doPaces) }
	classes := map[string][]window{
		desecDomainClass: {
			{"second", time.Second, desecWritePerSecond, writes},
			{"minute", time.Minute, desecWritePerMinute, writes},
			{"hour", time.Hour, desecWritePerHour, writes},
			{"day", 24 * time.Hour, desecWritePerDay, writes},
		},
		desecAccountClass: {
			{"day", 24 * time.Hour, desecDayLimit, all},
			{"day:keeper", 24 * time.Hour, desecKeeperShare, all},
			{"day:dns01", 24 * time.Hour, desecDNS01Share, all},
			{"day:checks", 24 * time.Hour, desecChecksShare, all},
			{"day:drift", 24 * time.Hour, desecDriftShare, all},
			{"day:other", 24 * time.Hour, desecOtherShare, all},
			{"second:read", time.Second, desecReadPerSecond, reads},
			{"minute:read", time.Minute, desecReadPerMinute, reads},
			{"minute:manage", time.Minute, desecManagePerMin, manage},
			{"hour:manage", time.Hour, desecManagePerHour, manage},
		},
		route53AccountClass: {{"second", time.Second, route53PerSecond, func(time.Duration) int { return route53PerSecond }}},
		doTokenClass: {
			{"minute", time.Minute, doPerMinute, do},
			{"hour", time.Hour, doPerHour, do},
		},
	}
	for prefix, ws := range classes {
		for _, w := range ws {
			n := min(w.most, w.spent(min(gap, w.span)))
			if err := tx.AddDNSQuota(ctx, now, store.QuotaLimit{Scope: prefix + "*", Period: w.period, Span: w.span, Max: w.most}, n); err != nil {
				return err
			}
		}
	}
	return nil
}

// BudgetUntil says until when a spent share holds up what keeps a zone's
// records at a guarded provider, the keeper's restores or drift's checks, or
// the zero time when neither waits. It sends nothing to the provider.
func (p *Providers) BudgetUntil(ctx context.Context, provider, zone string) (time.Time, error) {
	s, err := p.Named(ctx, provider)
	if err != nil {
		return time.Time{}, err
	}
	b := p.Budget()
	var sets [][]store.QuotaLimit
	switch s.Spec.GetProvider() {
	case dnsprovider.DeSEC:
		account := ""
		desecAccountCache.Lock()
		if seen, ok := desecAccountCache.m[tokenScope(s.Spec.GetApiToken())]; ok {
			account = seen.account
		}
		desecAccountCache.Unlock()
		restore, err := b.desecLimits(ctx, account, zone, desecWrite, ShareRestore)
		if err != nil {
			return time.Time{}, err
		}
		drift, err := b.desecLimits(ctx, account, zone, desecRead, ShareDrift)
		if err != nil {
			return time.Time{}, err
		}
		sets = [][]store.QuotaLimit{restore, drift}
	case dnsprovider.DigitalOcean:
		sets = [][]store.QuotaLimit{doLimits(tokenScope(s.Spec.GetApiToken()))}
	default:
		return time.Time{}, nil
	}
	var until time.Time
	for _, limits := range sets {
		// A window of a minute or less is pacing, not a spent share.
		long := slices.DeleteFunc(slices.Clone(limits), func(l store.QuotaLimit) bool { return l.Span <= time.Minute })
		t, err := b.Blocked(ctx, long)
		if err != nil {
			return time.Time{}, err
		}
		if t.After(until) {
			until = t
		}
	}
	return until, nil
}
