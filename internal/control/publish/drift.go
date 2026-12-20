// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// What Activity keeps of Dockwell at Cloudflare: each write a change made there, and
// each thing the drift timer found gone (ADR 0104).
const (
	ActionWrite = "cloudflare.write"
	ActionGone  = "cloudflare.gone"
	// ActionReplaced is an edit made in Cloudflare that a write of Dockwell's
	// replaced, as it landed between Dockwell's read and its write: whoever made it
	// isn't watching the change, so it raises an alert (ADR 0104, section 4).
	ActionReplaced = "cloudflare.replaced"
	// ActionKept is a record made by hand that Dockwell couldn't put back, as its name
	// held another, and keeps a copy of: the DNS provider's info lists it.
	ActionKept = "cloudflare.kept"
	// ActionLetGo is a record Dockwell stopped managing because it was edited at the
	// DNS provider (such as its ownership comment changing): Dockwell leaves the
	// live record untouched (C4).
	ActionLetGo = "cloudflare.let_go"
)

// Actions are the actions this package writes on Activity.
var Actions = []string{ActionWrite, ActionGone, ActionReplaced, ActionKept, ActionLetGo, ActionWithdrawn, ActionRestored}

// told is what an event of this package keeps: never a token, nor a record's
// content.
type told struct {
	Provider     string `json:"provider"`
	ProviderKind string `json:"provider_kind,omitempty"`
	Target       string `json:"target"`
	Name         string `json:"name"`
	Action       int    `json:"action"`
	Drift        bool   `json:"drift,omitempty"`
	Version      int    `json:"version,omitempty"`
	// ReadVersion is the version read before a write that replaced an edit.
	ReadVersion int `json:"read_version,omitempty"`
	// ChangeID is the change that wrote it; empty for the drift timer's.
	ChangeID string `json:"change_id,omitempty"`
}

// ReadEvent is an event of this package as the API says it: only this package writes
// these actions, so what's read is what it wrote.
func ReadEvent(e *store.Event) (*dockwellv1.EventCloudflare, bool) {
	if !slices.Contains(Actions, e.Action) {
		return nil, false
	}
	var t told
	if err := json.Unmarshal([]byte(e.Detail), &t); err != nil {
		return nil, false
	}
	return &dockwellv1.EventCloudflare{
		Provider: t.Provider, ProviderKind: t.ProviderKind, Target: t.Target, Name: t.Name, Action: dockwellv1.ProviderAction(t.Action), //nolint:gosec // a small enum
		Drift: t.Drift, Version: int32(min(t.Version, 1<<30)), ReadVersion: int32(min(t.ReadVersion, 1<<30)), //nolint:gosec // bounded
		ChangeId: t.ChangeID,
	}, true
}

// note puts one thing at Cloudflare on Activity, for a route by its ID where there's
// one. Its actor is the person whose change wrote it, where t names one, and Dockwell
// for what the drift timer found (the review's M9).
func (p *Publisher) note(ctx context.Context, action, subject string, t told) {
	detail, err := json.Marshal(t)
	if err != nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	_ = p.DB.Update(ctx, func(tx *store.Tx) error {
		actor := "dockwell"
		if t.ChangeID != "" {
			if c, err := tx.GetChange(ctx, t.ChangeID); err == nil {
				actor = cmp.Or(c.AppliedBy, c.ActsFor, c.Actor, actor)
			}
		}
		return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: p.now(), Actor: actor, Action: action, Subject: subject, Detail: string(detail)})
	})
}

// noteWrite puts a step's write on Activity, by what it did. A rule kept writes
// nothing, so it isn't one.
func (p *Publisher) noteWrite(ctx context.Context, changeID, routeID string, s resource.ProviderStep, version int) {
	if s.Action == resource.ProviderKeepRule {
		return
	}
	p.note(ctx, ActionWrite, routeID, told{Provider: s.Provider, ProviderKind: s.ProviderKind, Target: s.Target, Name: s.Name, Action: int(s.Action), Version: version, ChangeID: changeID})
}

// DriftEvery is how often the drift timer reads what Dockwell published.
const DriftEvery = 5 * time.Minute

// Watch reads what Dockwell published at Cloudflare every DriftEvery, until ctx ends.
func (p *Publisher) Watch(ctx context.Context, logger *slog.Logger) {
	t := time.NewTicker(DriftEvery)
	defer t.Stop()
	for {
		if err := p.Drift(ctx); err != nil && ctx.Err() == nil && logger != nil {
			logger.WarnContext(ctx, "couldn't read what Dockwell published at Cloudflare", slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Drift reads, once, each tunnel Dockwell wrote a rule in, where its version has
// moved, and each zone's records Dockwell wrote, in one listing by their comment, and
// marks what it finds: still published, gone, or changed. Nothing is fixed: a domain
// gone says so, with Put it back as a plan (ADR 0104, section 4).
func (p *Publisher) Drift(ctx context.Context) error {
	return p.readOnce(ctx, "")
}

// syncFor bounds a Sync's read, which goes on if the person who asked leaves, as
// whoever joined it waits for it too.
const syncFor = 2 * time.Minute

// SlowDownError is a Sync refused while a DNS provider asks Dockwell to wait.
type SlowDownError struct {
	// Provider is the provider's display name (defaults to Cloudflare).
	Provider string
	// Until is when Dockwell reads the provider again.
	Until time.Time
	now   time.Time
}

func (e *SlowDownError) Error() string {
	wait := max(e.Until.Sub(e.now).Round(time.Second), time.Second)
	name := cmp.Or(e.Provider, "Cloudflare")
	return fmt.Sprintf("%s said too many requests, so Dockwell waits before it reads again. Sync again in %s", name, wait)
}

// Sync reads now what Dockwell keeps at one DNS provider, as the drift timer does for
// all of them (#820). A read already running that covers the provider is joined, not
// repeated; while that provider's quota scope asks Dockwell to wait, it refuses with
// when to try again without delaying unrelated providers (H7).
func (p *Publisher) Sync(ctx context.Context, provider string) error {
	now := p.now()
	scope := p.quotaScope(ctx, provider)
	if until := p.cache.slowUntil(scope); now.Before(until) {
		display := "Cloudflare"
		if saved, err := p.Providers.Named(ctx, provider); err == nil {
			display = dnsprovider.DisplayName(saved.Spec.GetProvider())
		}
		return &SlowDownError{Provider: display, Until: until, now: now}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncFor)
	defer cancel()
	return p.readOnce(ctx, provider)
}

// drifting is the drift read under way, if one is: the timer's, of every provider, or
// a Sync's, of one.
type drifting struct {
	mu  sync.Mutex
	run *driftRun
	// joined is told of each read that joins one under way, for a test to wait on.
	joined func(provider string)
	// readAt is when each provider was last read whole, by name. It's kept here, not
	// on each row, as a read that finds nothing new writes nothing; the timer reads
	// once as the control plane starts.
	readAt map[string]time.Time
}

// OnJoin tells joined of each read that joins one under way rather than reading
// again, with the provider it asked for, empty for every one: a test's hook.
func (p *Publisher) OnJoin(joined func(provider string)) {
	p.drifting.mu.Lock()
	p.drifting.joined = joined
	p.drifting.mu.Unlock()
}

type driftRun struct {
	// provider is the one it reads; empty reads every one.
	provider string
	done     chan struct{}
	err      error
	topErr   error
	errs     map[string]error
	read     map[string]bool
	skipped  map[string]bool
}

// readOnce reads provider, or every provider for empty, one read at a time: a read
// that comes while another covers what it would read joins it, and one that doesn't
// waits for it and then reads. A scoped Sync joins only its own provider's result,
// and readAt moves only for providers whose read completed (C6).
func (p *Publisher) readOnce(ctx context.Context, provider string) error {
	for {
		p.drifting.mu.Lock()
		run := p.drifting.run
		if run == nil {
			run = &driftRun{provider: provider, done: make(chan struct{})}
			p.drifting.run = run
			p.drifting.mu.Unlock()
			run.read, run.errs, run.skipped, run.topErr = p.drift(ctx, provider)
			switch {
			case run.topErr != nil:
				run.err = run.topErr
			case provider != "":
				run.err = run.errs[provider]
			default:
				var allErrs []error
				for _, name := range slices.Sorted(maps.Keys(run.errs)) {
					if run.errs[name] != nil {
						allErrs = append(allErrs, run.errs[name])
					}
				}
				run.err = errors.Join(allErrs...)
			}
			p.drifting.mu.Lock()
			p.drifting.run = nil
			if run.topErr == nil {
				if p.drifting.readAt == nil {
					p.drifting.readAt = map[string]time.Time{}
				}
				now := p.now()
				for name, ok := range run.read {
					if ok {
						p.drifting.readAt[name] = now
					}
				}
			}
			p.drifting.mu.Unlock()
			close(run.done)
			return run.err
		}
		if joined := p.drifting.joined; joined != nil {
			joined(provider)
		}
		p.drifting.mu.Unlock()
		select {
		case <-run.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if run.provider == provider {
			return run.err
		}
		if run.provider == "" && provider != "" {
			if run.topErr != nil {
				return run.topErr
			}
			if run.skipped[provider] {
				if run.errs[provider] != nil {
					return run.errs[provider]
				}
				continue
			}
			return run.errs[provider]
		}
	}
}

// Managed says how many records Dockwell keeps at provider, not counting one still
// being written, and when it last read what it keeps there whole, or nil before it
// has since the control plane started.
func (p *Publisher) Managed(ctx context.Context, provider string) (records int32, readAt *time.Time, err error) {
	p.drifting.mu.Lock()
	if at, ok := p.drifting.readAt[provider]; ok {
		readAt = &at
	}
	p.drifting.mu.Unlock()
	err = p.DB.View(ctx, func(tx *store.Tx) error {
		all, err := tx.CloudflareRecordsAll(ctx)
		for i := range all {
			if all[i].Provider == provider && all[i].Type != store.CloudflarePendingType {
				records++
			}
		}
		return err
	})
	return records, readAt, err
}

// drift is one read of provider, or of every provider for empty, tracking
// completion and errors per provider so one provider's 429 never taints another
// provider's Sync or advances a skipped provider's readAt (H7, C6).
func (p *Publisher) drift(ctx context.Context, provider string) (completed map[string]bool, provErrs map[string]error, skipped map[string]bool, topErr error) {
	// The timer's drift spends drift's share; Sync now, asked for one
	// provider, the general one. Named before anything is read.
	share := dnsproviders.ShareOther
	if provider == "" {
		share = dnsproviders.ShareDrift
		p.sweepQuota(ctx)
	}
	ctx = dnsproviders.WithShare(ctx, share)
	p.checkLateMarkers(ctx, provider)
	completed = map[string]bool{}
	provErrs = map[string]error{}
	skipped = map[string]bool{}
	var rules []store.CloudflareRule
	var records []store.CloudflareRecord
	var emergencies []store.Alert
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if emergencies, err = tx.OpenAlerts(ctx); err != nil {
			return err
		}
		if rules, err = tx.CloudflareRulesAll(ctx); err != nil {
			return err
		}
		records, err = tx.CloudflareRecordsAll(ctx)
		return err
	}); err != nil {
		return completed, provErrs, skipped, err
	}
	if provider != "" {
		rules = slices.DeleteFunc(rules, func(r store.CloudflareRule) bool { return r.Provider != provider })
		records = slices.DeleteFunc(records, func(r store.CloudflareRecord) bool { return r.Provider != provider })
	}
	// An operator may have removed a compromised address manually after
	// the emergency withdrawal failed. Verify the whole name, including
	// replacement IDs, even for receipts the keeper no longer manages.
	for i := range emergencies {
		alert := &emergencies[i]
		if alert.RuleID != store.CompromisedDNSAlert {
			continue
		}
		var facts emergencyDNSFacts
		var row *store.CloudflareRecord
		if json.Unmarshal([]byte(alert.Facts), &facts) == nil && facts.Provider != "" && facts.Content != "" {
			if provider != "" && facts.Provider != provider {
				continue
			}
			row = &store.CloudflareRecord{ID: alert.Thing, Provider: facts.Provider, ProviderKind: facts.ProviderKind, ZoneID: facts.ZoneID, Name: facts.Name, Type: facts.Type, Content: facts.Content}
		} else {
			// Older alerts only have a record ID.
			j := slices.IndexFunc(records, func(row store.CloudflareRecord) bool { return row.ID == alert.Thing })
			if j < 0 {
				continue
			}
			row = &records[j]
		}
		t, err := p.target(ctx, row.Provider, row.Name)
		if err != nil || !sameRecordScope(*row, t) || t.dns == nil {
			continue
		}
		live, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
		if err == nil && !slices.ContainsFunc(live, func(x dnsproviders.Record) bool {
			return x.Type == row.Type && sameCanonicalValue(x.Type, row.Content, x.Content)
		}) {
			if err := p.emergencyAlert(ctx, *row, false); err != nil {
				return completed, provErrs, skipped, err
			}
		}
	}
	// Each tunnel and zone is read on its own: one that fails says so and the rest
	// are read. A 429 throttles only that provider's API quota scope so other
	// providers keep drifting normally (H7, C6).
	errLists := map[string][]error{}
	throttled := map[string]bool{}
	isThrottled := func(prov string) bool {
		scope := p.quotaScope(ctx, prov)
		return throttled[scope] || p.now().Before(p.cache.slowUntil(scope))
	}
	noteTooMany := func(prov string, err error) {
		if rateLimited(err) {
			scope := p.quotaScope(ctx, prov)
			_ = p.cache.slowOn(scope, err, p.now())
			throttled[scope] = true
		}
	}
	byTunnel := map[string][]store.CloudflareRule{}
	for i := range rules {
		byTunnel[rules[i].TunnelID] = append(byTunnel[rules[i].TunnelID], rules[i])
	}
	for tunnel, held := range byTunnel {
		prov := held[0].Provider
		if isThrottled(prov) {
			skipped[prov] = true
			continue
		}
		if err := p.driftTunnel(ctx, tunnel, held); err != nil {
			noteTooMany(prov, err)
			errLists[prov] = append(errLists[prov], err)
			if provider != "" && rateLimited(err) {
				provErrs[prov] = errors.Join(errLists[prov]...)
				return completed, provErrs, skipped, nil
			}
		}
	}
	// C5: Global drift groups Cloudflare rows by zone ID alone (reading the
	// zone once under its first receipt's connection, matching main). Scoped
	// Sync (provider != "") and non-Cloudflare providers group by connection
	// name and zone ID.
	type zoneKey struct{ kind, provider, zoneID string }
	byZone := map[zoneKey][]store.CloudflareRecord{}
	var zoneOrder []zoneKey
	for i := range records {
		// What fleet ingress took out for an unhealthy server is its to put back
		// (ADR 0120), not drift. In-progress withdrawals (CloudflareWithdrawing)
		// are checked so drift confirms when the address is gone (E4).
		if records[i].Type == store.CloudflarePendingType || records[i].State == store.CloudflareWithdrawn {
			continue
		}
		kind := recordKindOf(records[i])
		if kind == dnsprovider.Hetzner && records[i].State == store.CloudflareWithdrawing {
			row := &records[i]
			err := p.reconcileWithdrawal(ctx, row)
			if errors.Is(err, dnswork.ErrRemovalPending) {
				if p.driftDue("withdrawal:"+row.ID, withdrawalWindow) {
					p.log().WarnContext(ctx, "waiting for a DNS withdrawal", "provider", row.Provider, "name", row.Name, "address", row.Content, "error", err)
				}
			} else if err != nil && !errors.Is(err, store.ErrDNSHeld) {
				errLists[row.Provider] = append(errLists[row.Provider], err)
			}
			continue
		}
		// A manual recreation can reproduce the exact Hetzner ID of a
		// withdrawn address. Only a review can return it to the keeper.
		if kind == dnsprovider.Hetzner && records[i].Fleet && records[i].State == store.CloudflareChanged {
			continue
		}
		k := zoneKey{kind: kind, provider: records[i].Provider, zoneID: records[i].ZoneID}
		if provider == "" && kind == dnsprovider.Cloudflare && records[i].ZoneID != "" {
			k.provider = ""
		}
		if _, ok := byZone[k]; !ok {
			zoneOrder = append(zoneOrder, k)
		}
		byZone[k] = append(byZone[k], records[i])
	}
	desecZones := 0
	for _, zk := range zoneOrder {
		if zk.kind == dnsprovider.DeSEC {
			desecZones++
		}
	}
	for _, zk := range zoneOrder {
		held := byZone[zk]
		readProv := held[0].Provider
		// The timer's drift of a deSEC zone is paced to drift's share of the
		// account's day; Sync now, asked for one provider, isn't.
		if zk.kind == dnsprovider.DeSEC && provider == "" && !p.driftDue(zk.provider+"\x00"+zk.zoneID, dnsproviders.DesecDriftEvery(desecZones)) {
			continue
		}
		if isThrottled(readProv) {
			for i := range held {
				skipped[held[i].Provider] = true
			}
			continue
		}
		if err := p.driftZone(ctx, held); err != nil {
			noteTooMany(readProv, err)
			seenErrProv := map[string]bool{}
			for i := range held {
				hp := held[i].Provider
				if !seenErrProv[hp] {
					seenErrProv[hp] = true
					errLists[hp] = append(errLists[hp], err)
				}
			}
			if provider != "" && rateLimited(err) {
				provErrs[readProv] = errors.Join(errLists[readProv]...)
				return completed, provErrs, skipped, nil
			}
		}
	}
	// C9: Drain any queued temporary probe cleanups by pinned connection name
	// and zone independently of managed record inventory so newly connected or
	// custom-named providers with zero receipts still clean up stranded probes.
	p.drainPendingProbeCleanups(ctx, provider, isThrottled)
	// What it read is every provider a row names, and the one asked for, which may
	// keep nothing yet. Only providers with no errors and no skipped reads advance
	// their readAt timestamp (C6).
	names := map[string]bool{}
	if provider != "" {
		names[provider] = true
	}
	for i := range rules {
		names[rules[i].Provider] = true
	}
	for i := range records {
		names[records[i].Provider] = true
	}
	for name := range names {
		if len(errLists[name]) > 0 {
			provErrs[name] = errors.Join(errLists[name]...)
			continue
		}
		if skipped[name] {
			continue
		}
		completed[name] = true
	}
	return completed, provErrs, skipped, nil
}

func (p *Publisher) driftTunnel(ctx context.Context, tunnel string, held []store.CloudflareRule) error {
	first := &held[0]
	all := func(state string) func(*store.CloudflareRule) string {
		return func(*store.CloudflareRule) string { return state }
	}
	t, err := p.target(ctx, first.Provider, strings.TrimPrefix(first.Hostname, "*."))
	if errors.As(err, new(Unreadable)) {
		return p.markRules(ctx, tunnel, held, all(store.CloudflareUnreadable), -1)
	}
	if err != nil {
		return err
	}
	cfg, err := t.tunnels.ReadTunnelConfig(ctx, first.Account, tunnel)
	switch {
	case dnsproviders.TunnelGone(err):
		return p.markRules(ctx, tunnel, held, all(store.CloudflareTunnelDeleted), -1)
	case refused(err):
		return p.markRules(ctx, tunnel, held, all(store.CloudflareUnreadable), -1)
	case err != nil:
		return err
	}
	doc, err := Parse(cfg.Config)
	if err != nil {
		return err
	}
	proof, known, err := p.proofNow(ctx, t, tunnel, held)
	if err != nil {
		return err
	}
	return p.markRules(ctx, tunnel, held, func(r *store.CloudflareRule) string {
		switch at := doc.Index(r.Hostname, r.Path); {
		case at < 0:
			return store.CloudflareGone
		case !SameService(doc.Rules[at].Service, r.Service):
			return store.CloudflareChanged
		case known:
			return proof
		case r.State == store.CloudflareTunnelShared || r.State == store.CloudflareTunnelUnproven:
			// Nothing could be read of the tunnel this tick, so what was found stands.
			return r.State
		}
		return store.CloudflarePublished
	}, cfg.Version)
}

// proofNow proves the tunnel on the servers its rules were written for, as a plan
// does, and says what the drift timer marks them: published, run elsewhere
// (tunnel_shared), or not proved on its server alone (tunnel_unproven). known is
// false where a server's tunnels or facts can't be read now, as its agent is away,
// which says nothing either way (the review's M2).
func (p *Publisher) proofNow(ctx context.Context, t *target, tunnel string, held []store.CloudflareRule) (state string, known bool, err error) {
	var servers []string
	for i := range held {
		if s := held[i].ServerID; s != "" && !slices.Contains(servers, s) {
			servers = append(servers, s)
		}
	}
	state, known = store.CloudflarePublished, len(servers) > 0
	for _, server := range servers {
		facts, err := p.Server(ctx, server)
		if err != nil {
			known = false
			continue
		}
		_, err = p.proveTunnel(ctx, server, t, tunnel, facts)
		var api *dnsproviders.APIError
		switch {
		case err == nil:
		case errors.Is(err, ErrShared):
			return store.CloudflareTunnelShared, true, nil
		case errors.Is(err, ErrUnproven):
			state = store.CloudflareTunnelUnproven
		case errors.As(err, &api) && api.Status == http.StatusTooManyRequests:
			return "", false, err
		default:
			known = false
		}
	}
	if state == store.CloudflareTunnelUnproven {
		known = true
	}
	return state, known, nil
}

// markRules marks each of a tunnel's rules with what stateOf finds, putting each one
// newly not published on Activity. version is the document's, as read; -1 where it
// couldn't be read.
func (p *Publisher) markRules(ctx context.Context, tunnel string, held []store.CloudflareRule, stateOf func(*store.CloudflareRule) string, version int) error {
	first := &held[0]
	var seen store.CloudflareTunnel
	_ = p.DB.View(ctx, func(tx *store.Tx) error {
		seen, _ = tx.CloudflareTunnelOf(ctx, tunnel)
		return nil
	})
	unchanged := version >= 0 && seen.SeenVersion == version
	now := p.now()
	var gone []told
	defer func() {
		for _, g := range gone {
			p.note(ctx, ActionGone, tunnel, g)
		}
	}()
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		gone = nil
		for i := range held {
			r := &held[i]
			state := stateOf(r)
			if unchanged && state == r.State || state == r.State && version < 0 {
				continue
			}
			// A tunnel run elsewhere too isn't something gone: the alert says it.
			if state != store.CloudflarePublished && state != store.CloudflareTunnelShared && state != store.CloudflareTunnelUnproven && r.State == store.CloudflarePublished {
				gone = append(gone, told{Provider: r.Provider, Target: r.Zone, Name: r.Hostname, Action: int(resource.ProviderAddRule), Drift: true, Version: max(version, 0)})
			}
			if err := tx.MarkCloudflareRule(ctx, r.TunnelID, r.Hostname, r.Path, state, now); err != nil {
				return err
			}
		}
		if version < 0 {
			return nil
		}
		return tx.SawTunnel(ctx, tunnel, first.Account, version, now)
	})
}

func (p *Publisher) drainPendingProbeCleanups(ctx context.Context, provider string, isThrottled func(string) bool) {
	if p.Providers == nil {
		return
	}
	pending := p.Providers.PendingProbeCleanups()
	if len(pending) == 0 {
		return
	}
	saved, err := p.Providers.All(ctx)
	if err != nil {
		return
	}
	for i := range saved {
		s := saved[i]
		if provider != "" && s.Name != provider {
			continue
		}
		if isThrottled(s.Name) {
			continue
		}
		kind := s.Spec.GetProvider()
		if !slices.ContainsFunc(pending, func(it dnsproviders.PendingProbeCleanup) bool {
			if it.Provider != "" {
				return it.Provider == s.Name
			}
			return it.ProviderKind == "" || it.ProviderKind == kind
		}) {
			continue
		}
		if dnsprovider.IsGuarded(s.Spec.GetProvider()) {
			continue
		}
		tok, err := p.Providers.TokenFor(ctx, s)
		if err != nil {
			continue
		}
		api, err := p.Providers.APIFor(kind, tok)
		if err != nil {
			continue
		}
		zones, err := api.Zones(ctx)
		if err != nil {
			continue
		}
		p.Providers.DrainProbeCleanups(ctx, s.Name, kind, api, zones)
	}
}

func (p *Publisher) driftZone(ctx context.Context, held []store.CloudflareRecord) error {
	first := &held[0]
	expectedKind := recordKindOf(*first)
	if dnsprovider.IsGuarded(expectedKind) {
		return p.guardedDrift(ctx, held)
	}
	t, err := p.target(ctx, first.Provider, first.Name)
	if errors.As(err, new(Unreadable)) {
		return p.markRecords(ctx, held, nil, nil, true, expectedKind)
	}
	if err != nil {
		return err
	}
	if t.providerKind != expectedKind || (first.ZoneID != "" && t.zone.ID != "" && t.zone.ID != first.ZoneID) {
		return p.markRecords(ctx, held, nil, nil, true, expectedKind)
	}
	var there []dnsproviders.Record
	var liveAll []dnsproviders.Record
	if t.providerKind == dnsprovider.Hetzner {
		// On Hetzner, ZoneRecords uses the same single paginated listing as
		// RecordsCommented and also reveals records whose ownership comment was
		// edited externally so drift marks them changed rather than gone (C4).
		liveAll, err = t.dns.ZoneRecords(ctx, t.zone)
		there = liveAll
	} else {
		there, err = t.dns.RecordsCommented(ctx, t.zone, "dockwell "+p.Install)
	}
	if refused(err) {
		return p.markRecords(ctx, held, nil, nil, true, t.providerKind)
	}
	if err != nil {
		return err
	}
	byID := map[string]dnsproviders.Record{}
	for i := range there {
		byID[there[i].ID] = there[i]
	}
	// Cloudflare filters the zone listing by comment prefix (ADR 0104).
	// Check missing names once each, including imports, entry records and
	// records whose owner changed the comment or recreated the address.
	if t.providerKind == dnsprovider.Cloudflare {
		liveAll = there
		checked := map[string]bool{}
		for i := range held {
			r := &held[i]
			if _, ok := byID[r.ID]; ok || checked[r.Name] {
				continue
			}
			records, err := t.dns.RecordsAt(ctx, t.zone, r.Name)
			if err != nil {
				return err
			}
			checked[r.Name] = true
			liveAll = append(liveAll, records...)
			for _, x := range records {
				byID[x.ID] = x
			}
		}
	}
	return p.markRecords(ctx, held, byID, liveAll, false, t.providerKind)
}

// markRecords marks each of a zone's records with what the provider holds by its
// ID, or, for unreadable, as Dockwell can't read them, putting each one newly not
// published on Activity. In-progress Hetzner removals reconcile separately
// under their lease, before grouping the remaining records by zone.
func (p *Publisher) markRecords(ctx context.Context, held []store.CloudflareRecord, byID map[string]dnsproviders.Record, liveAll []dnsproviders.Record, unreadable bool, providerKind string) error {
	now := p.now()
	type driftKind int
	const (
		driftGone driftKind = iota
		driftLetGo
	)
	type driftEvent struct {
		kind  driftKind
		route string
		t     told
	}
	var events []driftEvent
	defer func() {
		for i := range events {
			switch events[i].kind {
			case driftLetGo:
				p.note(ctx, ActionLetGo, events[i].route, events[i].t)
			default:
				p.note(ctx, ActionGone, events[i].route, events[i].t)
			}
		}
	}()
	hasLiveValue := func(r *store.CloudflareRecord) bool {
		for i := range liveAll {
			x := &liveAll[i]
			if strings.EqualFold(x.Name, r.Name) && strings.EqualFold(x.Type, r.Type) && sameCanonicalValue(r.Type, x.Content, r.Content) {
				return true
			}
		}
		return false
	}
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		events = nil
		for i := range held {
			r := &held[i]
			state := store.CloudflarePublished
			got, ok := byID[r.ID]
			switch {
			case unreadable:
				state = store.CloudflareUnreadable
			case !ok && hasLiveValue(r):
				// The address is live under another identity.
				state = store.CloudflareChanged
			case !ok:
				state = store.CloudflareGone
			case !ownsLive(receiptRecord(*r), got):
				state = store.CloudflareChanged
			}
			if state == r.State {
				continue
			}
			// A keeper may have started a withdrawal since this zone read.
			// Never overwrite its pending removal with an older observation.
			current, err := tx.CloudflareRecordByID(ctx, r.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if current.State != r.State || current.RouteID != r.RouteID || current.ChangeID != r.ChangeID {
				continue
			}
			if state != store.CloudflarePublished && r.State == store.CloudflarePublished {
				evKind := driftGone
				if state == store.CloudflareChanged {
					evKind = driftLetGo
				}
				events = append(events, driftEvent{
					kind:  evKind,
					route: r.RouteID,
					t:     told{Provider: r.Provider, ProviderKind: providerKind, Target: r.Zone, Name: r.Name, Action: int(resource.ProviderCreateRecord), Drift: true},
				})
			}
			if err := tx.MarkCloudflareRecord(ctx, r.ID, state, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// driftDue says whether a paced zone is due a drift read, and if so, marks it
// read now.
func (p *Publisher) driftDue(key string, every time.Duration) bool {
	p.driftedMu.Lock()
	defer p.driftedMu.Unlock()
	now := p.now()
	if last, ok := p.driftedAt[key]; ok && now.Sub(last) < every {
		return false
	}
	if p.driftedAt == nil {
		p.driftedAt = map[string]time.Time{}
	}
	p.driftedAt[key] = now
	return true
}

// sweepQuota clears request counts no window can sum any more, a bounded
// number each drift pass (ADR 0143, section 3).
func (p *Publisher) sweepQuota(ctx context.Context) {
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.SweepDNSQuota(ctx, time.Now(), 5000)
		return err
	}); err != nil {
		p.log().WarnContext(ctx, "couldn't sweep DNS request counts; the next drift pass tries again", slog.String("error", err.Error()))
	}
}
