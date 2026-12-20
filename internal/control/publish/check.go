// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// CheckAsk is a name to check before any plan: the server it's meant to reach, the
// project it's for, and the way picked, if one was.
type CheckAsk struct {
	Server, Project, Name string
	// Provider names the DNS provider to check when two or more providers hold
	// the same zone (ADR 0136). Empty auto-picks when one provider holds the zone.
	Provider string
	// Admin says the caller may see what the provider holds: a proxied record's
	// content is the origin address public DNS hides, so below an admin the check
	// says only that a name is taken (ADR 0104, M12).
	Admin bool
	Way   resourcev1.RouteWay
	// Fresh reads the server's tunnels now, past the 30 s they're kept, as a person
	// pressing Check again has just started cloudflared (the review's open question 3).
	Fresh bool
}

// cache keeps what a check reads that changes slowly, for about 30 seconds, so a
// person typing reads only the name's records each time (ADR 0104, N12, and the
// review's M3). Once a provider says too many requests, checks for that API quota
// scope wait before reading again without delaying other providers (H7).
type cache struct {
	mu   sync.Mutex
	data map[string]cached
	slow map[string]time.Time
}

// slowFor is the default wait once a DNS provider says too many requests without
// sending a Retry-After or RateLimit-Reset header.
const slowFor = time.Minute

// maxSlowFor bounds a header-supplied backoff so a corrupt far-future header
// cannot stall checks indefinitely.
const maxSlowFor = 5 * time.Minute

func (c *cache) slowUntil(scope string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.slow == nil {
		return time.Time{}
	}
	return c.slow[scope]
}

// quotaScope returns the API rate-limit bucket key for provider. Providers
// sharing the same underlying token (for example, Hetzner DNS reusing the
// connected Hetzner Cloud project token) share a quota scope, while distinct
// providers and projects are isolated (H7).
func (p *Publisher) quotaScope(ctx context.Context, provider string) string {
	saved, err := p.Providers.Named(ctx, provider)
	if err != nil {
		return "provider:" + provider
	}
	return p.quotaScopeFrom(ctx, saved)
}

func (p *Publisher) quotaScopeFrom(ctx context.Context, saved dnsproviders.Saved) string {
	kind := saved.Spec.GetProvider()
	if tok, err := p.Providers.TokenFor(ctx, saved); err == nil && tok != "" {
		sum := sha256.Sum256([]byte(tok))
		return kind + ":" + hex.EncodeToString(sum[:8])
	}
	if saved.Spec.GetUseCloudProject() {
		return kind + ":cloud-project"
	}
	return kind + ":" + saved.Name
}

// waiting is a check while the provider's quota scope asks Dockwell to wait,
// with when checks read it again, or nil when they read it now (the re-check's L11, H7).
func (p *Publisher) waiting(provider, scope string) *dockwellv1.CloudflareCheck {
	now := p.now()
	until := p.cache.slowUntil(scope)
	if !now.Before(until) {
		return nil
	}
	return &dockwellv1.CloudflareCheck{Provider: provider, State: dockwellv1.CloudflareName_CLOUDFLARE_NAME_WAITING, ChecksAgain: timestamppb.New(until)}
}

// slowOn marks a 429 from a DNS provider on its quota scope, respecting
// RateLimit-Reset / Retry-After headers when present, and gives err back (H7).
func (c *cache) slowOn(scope string, err error, now time.Time) error {
	if rateLimited(err) {
		until := now.Add(slowFor)
		var api *dnsproviders.APIError
		if errors.As(err, &api) {
			switch {
			case !api.ResetAt.IsZero() && api.ResetAt.After(now):
				until = minTime(api.ResetAt, now.Add(maxSlowFor))
			case api.RetryAfter > 0:
				until = now.Add(min(api.RetryAfter, maxSlowFor))
			}
		}
		if scope == "" {
			scope = "default"
		}
		c.mu.Lock()
		if c.slow == nil {
			c.slow = map[string]time.Time{}
		}
		if until.After(c.slow[scope]) {
			c.slow[scope] = until
		}
		c.mu.Unlock()
	}
	return err
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

type cached struct {
	value any
	at    time.Time
}

const (
	cacheFor           = 30 * time.Second
	delegationCacheFor = 15 * time.Second
)

// forget drops what's kept of key, as a write of Dockwell's own makes it old.
func (c *cache) forget(key string) {
	c.mu.Lock()
	delete(c.data, key)
	c.mu.Unlock()
}

// forgetUnder drops what's kept of every key that starts with prefix.
func (c *cache) forgetUnder(prefix string) {
	c.mu.Lock()
	for k := range c.data {
		if strings.HasPrefix(k, prefix) {
			delete(c.data, k)
		}
	}
	c.mu.Unlock()
}

func (c *cache) get(scope, key string, now time.Time, read func() (any, error)) (any, error) {
	return c.getTTL(scope, key, now, cacheFor, read)
}

func (c *cache) getTTL(scope, key string, now time.Time, ttl time.Duration, read func() (any, error)) (any, error) {
	c.mu.Lock()
	if c.data == nil {
		c.data = map[string]cached{}
	}
	if v, ok := c.data[key]; ok && now.Sub(v.at) < ttl {
		c.mu.Unlock()
		return v.value, nil
	}
	c.mu.Unlock()
	v, err := read()
	if err != nil {
		return nil, c.slowOn(scope, err, now)
	}
	c.mu.Lock()
	c.data[key] = cached{value: v, at: now}
	c.mu.Unlock()
	return v, nil
}

// readFor reads through the cache under key where t is a live check's, and fresh
// otherwise: a plan proves what it writes against what Cloudflare says now. The one
// exception is a token's zone list, which target reads through the cache for plans
// and applies too: zone IDs don't change, so a stale list can only name a zone that's
// gone, and Cloudflare refuses a write there (the re-check's L12).
func readFor[T any](p *Publisher, t *target, key string, read func() (T, error)) (T, error) {
	if !t.cached {
		v, err := read()
		return v, p.cache.slowOn(t.quotaScope, err, p.now())
	}
	v, err := p.cache.get(t.quotaScope, key, p.now(), func() (any, error) { return read() })
	if err != nil {
		var zero T
		return zero, err
	}
	return v.(T), nil //nolint:forcetypeassert // only read puts a value under key
}

type zoneChoice struct {
	provider string
	kind     string
	zone     string
	outside  bool
	choices  []*dockwellv1.DnsProviderChoice
}

type providerMatch struct {
	saved   dnsproviders.Saved
	name    string
	kind    string
	zone    string
	outside bool
}

// ResolveProviderByDelegation checks whether public NS delegation identifies a
// single eligible connected provider when two or more providers tie for
// domain's most-specific zone in project (ADR 0138). Returns ("", false) when
// there is no tie or when delegation cannot tell.
func (p *Publisher) ResolveProviderByDelegation(ctx context.Context, project, domain string, fresh bool) (string, bool) {
	if p.Delegation == nil {
		return "", false
	}
	zone, best, err := p.bestProviders(ctx, project, strings.ToLower(strings.TrimSpace(domain)), "")
	if err != nil || len(best) <= 1 || best[0].outside {
		return "", false
	}
	m, ok := p.resolveTieByDelegation(ctx, zone, best, fresh)
	if !ok {
		return "", false
	}
	return m.name, true
}

func (p *Publisher) resolveTieByDelegation(ctx context.Context, zone string, best []providerMatch, fresh bool) (providerMatch, bool) {
	if p.Delegation == nil || zone == "" || len(best) <= 1 {
		return providerMatch{}, false
	}
	delRes, err := p.cachedDelegation(ctx, zone, fresh)
	if err != nil {
		return providerMatch{}, false
	}
	if delRes.State != dnsproviders.DelegationAgreed || delRes.ParentState != dnsproviders.DelegationAgreed {
		return providerMatch{}, false
	}
	candidates := make([]dnsproviders.ProviderZoneCandidate, 0, len(best))
	byName := make(map[string]providerMatch, len(best))
	for _, m := range best {
		t, err := p.targetFrom(ctx, m.saved, zone)
		if err != nil {
			// If any candidate's assigned nameservers cannot be read, we cannot
			// be sure it wouldn't also match the public delegation: fall back
			// to asking the operator.
			return providerMatch{}, false
		}
		candidates = append(candidates, dnsproviders.ProviderZoneCandidate{
			Provider:    m.name,
			Kind:        m.kind,
			Zone:        t.zone.Name,
			ZoneID:      t.zone.ID,
			Nameservers: t.zone.Nameservers,
		})
		byName[m.name] = m
	}
	matched, ok := dnsproviders.MatchDelegatedProvider(delRes, candidates)
	if !ok {
		return providerMatch{}, false
	}
	return byName[matched.Provider], true
}

// cachedDelegation reads zone's public delegation for an interactive check.
// Reads, including unavailable and split results, are cached for 15 s so
// filtered networks don't stall every interactive CheckDomain or
// ListDnsProviders call (D20). Live moves never read this cache.
func (p *Publisher) cachedDelegation(ctx context.Context, zone string, fresh bool) (dnsproviders.DelegationResult, error) {
	cacheKey := "delegation:" + zone
	now := p.now()
	if !fresh {
		p.cache.mu.Lock()
		v, ok := p.cache.data[cacheKey]
		p.cache.mu.Unlock()
		if ok && now.Sub(v.at) < delegationCacheFor {
			if delRes, hit := v.value.(dnsproviders.DelegationResult); hit {
				return delRes, nil
			}
		}
	}
	delRes, err := p.Delegation.Delegation(ctx, zone)
	if err != nil {
		return delRes, err
	}
	if !fresh || delRes.State == dnsproviders.DelegationAgreed {
		p.cache.mu.Lock()
		if p.cache.data == nil {
			p.cache.data = map[string]cached{}
		}
		p.cache.data[cacheKey] = cached{value: delRes, at: now}
		p.cache.mu.Unlock()
	}
	return delRes, nil
}

func (p *Publisher) bestProviders(ctx context.Context, project, name, askedProvider string) (string, []providerMatch, error) {
	all, err := p.Providers.All(ctx)
	if err != nil {
		return "", nil, err
	}
	var zone string
	var best []providerMatch
	for _, saved := range all {
		if askedProvider != "" && saved.Name != askedProvider {
			continue
		}
		unreached := project != "" && !dnsprovider.Serves(saved.Spec, project)
		for _, z := range saved.Spec.GetZones() {
			if !dnsprovider.Covers(z, name) {
				continue
			}
			m := providerMatch{saved: saved, name: saved.Name, kind: saved.Spec.GetProvider(), zone: z, outside: unreached}
			switch {
			case len(z) > len(zone):
				zone = z
				best = []providerMatch{m}
			case z == zone:
				best = append(best, m)
			}
		}
	}
	if len(best) == 0 {
		return "", nil, nil
	}
	// If any provider holding the most-specific zone serves the project, rank
	// those ahead of providers outside the project.
	var serving []providerMatch
	for _, m := range best {
		if !m.outside {
			serving = append(serving, m)
		}
	}
	if len(serving) > 0 {
		best = serving
	}
	return zone, best, nil
}

// providerFor finds the most specific connected zone that covers name.
// When askedProvider is set, only that provider is considered.
// Otherwise, when two or more providers hold that same most-specific zone
// (preferring those serving project), Dockwell checks public NS delegation
// (ADR 0138) and picks the single matching provider if delegation tells; when
// delegation can't tell, choices lists all tied providers so the caller asks
// the user which provider to use (ADR 0136).
func (p *Publisher) providerFor(ctx context.Context, project, name, askedProvider string, fresh bool) (zoneChoice, error) {
	zone, best, err := p.bestProviders(ctx, project, name, askedProvider)
	if err != nil || len(best) == 0 {
		return zoneChoice{}, err
	}
	if len(best) > 1 && !best[0].outside {
		if picked, ok := p.resolveTieByDelegation(ctx, zone, best, fresh); ok {
			return zoneChoice{provider: picked.name, kind: picked.kind, zone: picked.zone}, nil
		}
		choices := make([]*dockwellv1.DnsProviderChoice, 0, len(best))
		for _, m := range best {
			choices = append(choices, &dockwellv1.DnsProviderChoice{Name: m.name, Provider: m.kind})
		}
		return zoneChoice{zone: zone, choices: choices}, nil
	}
	return zoneChoice{provider: best[0].name, kind: best[0].kind, zone: best[0].zone, outside: best[0].outside}, nil
}

// Check says what a connected DNS zone (and for Cloudflare, the server's tunnels)
// says of a name, and each way in, with the one the check would take. For zones
// outside the project it reads nothing at the provider and returns only the reach
// state below an admin. When two providers hold the same zone and none was named,
// it asks the caller to pick between them without reading either provider (ADR 0136).
func (p *Publisher) Check(ctx context.Context, a CheckAsk) (out *dockwellv1.CloudflareCheck, err error) {
	name := strings.ToLower(a.Name)
	if a.Project == "" && !a.Admin {
		return nil, nil
	}
	picked, err := p.providerFor(ctx, a.Project, name, a.Provider, a.Fresh)
	if err != nil {
		return nil, err
	}
	provider, kind, zone, outside, choices := picked.provider, picked.kind, picked.zone, picked.outside, picked.choices
	if len(choices) > 1 {
		return &dockwellv1.CloudflareCheck{
			Zone:      zone,
			State:     dockwellv1.CloudflareName_CLOUDFLARE_NAME_AMBIGUOUS_PROVIDER,
			Providers: choices,
		}, nil
	}
	if provider == "" {
		return nil, nil
	}
	if outside {
		out := &dockwellv1.CloudflareCheck{State: dockwellv1.CloudflareName_CLOUDFLARE_NAME_OUTSIDE_PROJECT, ProviderKind: kind}
		if a.Admin {
			out.Provider, out.Zone = provider, zone
		}
		return out, nil
	}
	scope := p.quotaScope(ctx, provider)
	if w := p.waiting(provider, scope); w != nil {
		w.ProviderKind = kind
		return w, nil
	}
	// A 429 met on the way says so as a state, as the checks after it do. Any other
	// failure says the provider that couldn't be read, with no state, so the panel
	// says so with Check again rather than planning as if the zone weren't connected
	// (the review's B-M1).
	defer func() {
		if w := p.waiting(provider, scope); err != nil && w != nil {
			w.ProviderKind = kind
			out, err = w, nil
		}
		if err != nil && out == nil {
			out = &dockwellv1.CloudflareCheck{Provider: provider, ProviderKind: kind}
		}
	}()
	t, err := p.target(ctx, provider, name)
	if err != nil {
		return nil, err
	}
	scope = t.quotaScope
	t.cached = true
	out = &dockwellv1.CloudflareCheck{Zone: t.zone.Name, Provider: provider, ProviderKind: t.providerKind, State: dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE}
	now := p.now()
	if t.proxy != nil {
		if mode, err := p.cache.get(t.quotaScope, "ssl:"+t.provider+":"+t.zone.ID, now, func() (any, error) {
			m, _, err := t.proxy.SSLMode(ctx, t.zone)
			return m, err
		}); err == nil {
			out.SslMode, _ = mode.(string)
		}
	}
	var there []dnsproviders.Record
	if t.guarded != nil {
		there, err = t.guardedRecords(ctx, name, nil)
	} else {
		there, err = t.dns.RecordsAt(ctx, t.zone, name)
	}
	if err != nil {
		return nil, p.cache.slowOn(t.quotaScope, err, now)
	}
	var all []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if t.providerKind == dnsprovider.Cloudflare {
			all, err = tx.CloudflareRecordsIn(ctx, t.zone.ID)
		} else {
			all, err = tx.CloudflareRecordsInProvider(ctx, t.provider, t.zone.ID)
		}
		return err
	}); err != nil {
		return nil, err
	}
	var ours []store.CloudflareRecord
	for i := range all {
		if all[i].Name == name && sameRecordScope(all[i], t) {
			ours = append(ours, all[i])
		}
	}
	facts, err := p.Server(ctx, a.Server)
	if err != nil {
		return nil, err
	}
	written := liveReceipts(ours, t)
	for i := range there {
		x := there[i]
		if a.Admin {
			out.Types = append(out.Types, x.Type)
		}
		if !addressLike(x.Type) {
			continue
		}
		mine := written(x) != nil
		if t.guarded != nil {
			mine = slices.ContainsFunc(ours, func(row store.CloudflareRecord) bool {
				return row.ID == x.ID && row.State == store.CloudflarePublished && row.TTL == x.TTL
			})
		}
		switch {
		case mine:
			// A managed sibling must not hide a record needing takeover.
			if out.State == dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE {
				out.State = dockwellv1.CloudflareName_CLOUDFLARE_NAME_OURS
			}
		case t.guarded == nil && pointsHere(x, facts):
			out.State = dockwellv1.CloudflareName_CLOUDFLARE_NAME_TAKE_ON
		default:
			out.State = dockwellv1.CloudflareName_CLOUDFLARE_NAME_TAKEN
		}
		if a.Admin && !mine {
			out.Record, out.RecordId = recordWords(x), x.ID
		}
		if !mine && t.guarded != nil {
			// There is no takeover to authorize, even for an admin.
			out.RecordId = ""
			break
		}
	}
	past := t.proxy != nil && pastCertificate(t.zone.Name, name)
	if past && out.State == dockwellv1.CloudflareName_CLOUDFLARE_NAME_FREE {
		out.State = dockwellv1.CloudflareName_CLOUDFLARE_NAME_PAST_CERTIFICATE
	}
	out.Ways, out.Way, out.HandRule = p.ways(ctx, a, t, name, facts, past)
	return out, nil
}

// ZoneRecordsAt is what a connected zone holds at name, read in one listing of the
// zone kept for 30 s, so a page of domains costs a listing per zone, never a check
// per name (ADR 0104, the review's B-M2). inZone says a connected zone holds it.
func (p *Publisher) ZoneRecordsAt(ctx context.Context, name string) (recs []dnsproviders.Record, inZone bool, err error) {
	name = strings.ToLower(name)
	all, err := p.Providers.All(ctx)
	if err != nil {
		return nil, false, err
	}
	provider, zone := "", ""
	for i := range all {
		for _, z := range all[i].Spec.GetZones() {
			if dnsprovider.Covers(z, name) && len(z) > len(zone) {
				provider, zone = all[i].Name, z
			}
		}
	}
	if provider == "" {
		return nil, false, nil
	}
	scope := p.quotaScope(ctx, provider)
	if w := p.waiting(provider, scope); w != nil {
		return nil, true, errors.New("the DNS provider asked Dockwell to wait, so its zones are read again in a minute")
	}
	t, err := p.target(ctx, provider, name)
	if err != nil {
		return nil, true, err
	}
	if t.guarded != nil {
		recs, err = t.guardedRecords(ctx, name, nil)
		return recs, true, err
	}
	listed, err := p.cache.get(t.quotaScope, "zone:"+t.provider+":"+t.zone.ID, p.now(), func() (any, error) { return t.dns.ZoneRecords(ctx, t.zone) })
	if err != nil {
		return nil, true, err
	}
	zoneRecs, _ := listed.([]dnsproviders.Record)
	for i := range zoneRecs {
		if strings.EqualFold(zoneRecs[i].Name, name) && addressLike(zoneRecs[i].Type) {
			recs = append(recs, zoneRecs[i])
		}
	}
	return recs, true, nil
}

// pointsHere says a record made by hand points where Dockwell would: at a tunnel, or
// at one of the server's addresses.
func pointsHere(r dnsproviders.Record, facts Facts) bool {
	if r.Type == "CNAME" {
		return strings.HasSuffix(r.Content, ".cfargotunnel.com")
	}
	for _, a := range facts.Public {
		if a.Unmap().String() == r.Content {
			return true
		}
	}
	return false
}

// ways are the ways in for a name, each with why it's off, and the one to take:
// the server's tunnel; then, where cloudflared runs that Dockwell can't use,
// something else in front, never publishing the server's address; then Cloudflare's
// proxy; then the server's own HTTPS (ADR 0104, section 2).
func (p *Publisher) ways(ctx context.Context, a CheckAsk, t *target, name string, facts Facts, past bool) ([]*dockwellv1.WayOption, resourcev1.RouteWay, *dockwellv1.HandRule) {
	// Non-Cloudflare DNS providers (such as Hetzner DNS) support direct DNS-only
	// A/AAAA records and "Something else in front"; tunnels and proxy routing are
	// Cloudflare-only (ADR 0136).
	if t.tunnels == nil && t.proxy == nil {
		public := len(facts.Public) > 0
		own := &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}
		if !public {
			own.Off = facts.Name + " has no public address (tunnels are only available on Cloudflare)"
		}
		front := &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT}
		out := []*dockwellv1.WayOption{own, front}
		pick := resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
		if !public {
			pick = resourcev1.RouteWay_ROUTE_WAY_FRONT
		}
		if a.Way != resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
			pick = a.Way
		}
		return out, pick, nil
	}
	var out []*dockwellv1.WayOption
	var hand *dockwellv1.HandRule
	if a.Fresh {
		p.cache.forget("tunnels:" + a.Server)
	}
	pick := resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED
	runsCloudflared := false
	found, err := p.cache.get(t.quotaScope, "tunnels:"+a.Server, p.now(), func() (any, error) {
		if p.Tunnels == nil {
			return []*dockwellv1.CloudflaredTunnel(nil), nil
		}
		return p.Tunnels(ctx, a.Server)
	})
	tunnels, _ := found.([]*dockwellv1.CloudflaredTunnel)
	if err != nil {
		// Whether cloudflared runs there isn't known, so the server's address isn't
		// published by default.
		runsCloudflared = true
	}
	seen := map[string]bool{}
	unread := false
	for _, f := range tunnels {
		runsCloudflared = true
		if f.GetTunnelId() == "" {
			unread = true
			continue
		}
		if seen[f.GetTunnelId()] {
			continue
		}
		seen[f.GetTunnelId()] = true
		opt := &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, Tunnel: f.GetTunnelId(), TunnelName: f.GetTunnelId(), Reaches: f.GetReaches()}
		out = append(out, opt)
		if f.GetManagedInFile() {
			opt.Off = facts.Name + "'s tunnel is managed in a file, so Dockwell writes nothing at Cloudflare"
			continue
		}
		if past {
			opt.Off = name + " is past Cloudflare's free certificate"
			continue
		}
		account := cmp.Or(f.GetAccountTag(), t.zone.Account)
		if info, err := readFor(p, t, "info:"+f.GetTunnelId(), func() (dnsproviders.Tunnel, error) {
			return t.tunnels.TunnelByID(ctx, account, f.GetTunnelId())
		}); err == nil {
			opt.TunnelName = info.Name
		}
		// Below an admin, a refusal says the tunnel's name and a fixed reason, never its
		// rules, their services, other names or servers (ADR 0104, section 1, and the
		// review's M7).
		off := func(err error) string {
			if a.Admin {
				return offWords(err)
			}
			return "Dockwell can't publish through " + opt.TunnelName + " now. An admin can see why"
		}
		if _, err := p.proveTunnel(ctx, a.Server, t, f.GetTunnelId(), facts); err != nil {
			opt.Off = off(err)
			if denied(err) && a.Admin {
				needTunnelEdit(opt, p.tunnelCapabilities(ctx, t, account, a.Fresh).FixURL)
			}
			continue
		}
		doc, err := p.cache.get(t.quotaScope, "doc:"+f.GetTunnelId(), p.now(), func() (any, error) {
			cfg, err := t.tunnels.ReadTunnelConfig(ctx, account, f.GetTunnelId())
			if err != nil {
				return nil, err
			}
			return Parse(cfg.Config)
		})
		if err != nil {
			opt.Off = off(err)
			if denied(err) && a.Admin {
				needTunnelEdit(opt, p.tunnelCapabilities(ctx, t, account, a.Fresh).FixURL)
			}
			continue
		}
		d, _ := doc.(*Document)
		// A rule made by hand that serves the name, for an admin to take on or move to
		// Dockwell from the panel (the review's B-M4).
		if a.Admin && hand == nil {
			hand = p.handRuleAt(ctx, d, f, opt.TunnelName, name)
		}
		rt, err := p.routing(ctx, t, f.GetTunnelId(), d, f.GetReaches(), name)
		if err != nil {
			opt.Off = off(err)
			continue
		}
		need := NeedFor(d, rt, t.zone.Name, name)
		var caught Caught
		switch {
		case errors.As(need.Refused, &caught):
			opt.Off = opt.TunnelName + " sends it elsewhere"
			if a.Admin {
				opt.CaughtBy, opt.Off = caught.Rule.Hostname+", to "+caught.Rule.Service, caught.Error()
			}
		case need.Refused != nil && !a.Admin && errors.Is(need.Refused, ErrServesPanel):
			opt.Off = opt.TunnelName + " serves the panel there"
		case need.Refused != nil && !a.Admin:
			opt.Off = opt.TunnelName + " would send another name elsewhere"
		case need.Refused != nil:
			opt.Off = need.Refused.Error()
		case !need.Nothing:
			if a.Admin {
				caps := p.tunnelCapabilities(ctx, t, account, a.Fresh)
				if caps.Tunnels == dnsproviders.Lacks {
					needTunnelEdit(opt, caps.FixURL)
					continue
				}
			}
			opt.AddsRule = need.Rule.Hostname
		}
		if opt.Off == "" && pick == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
			pick = resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL
		}
	}
	if unread {
		out = append(out, &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, Off: facts.Name + " runs cloudflared Dockwell can't read"})
	}
	public := len(facts.Public) > 0
	proxy := &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_PROXY}
	own := &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}
	if !public {
		proxy.Off = facts.Name + " has no public address"
		own.Off = proxy.Off
	} else if past {
		proxy.Off = name + " is past Cloudflare's free certificate"
	}
	front := &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT}
	out = append(out, proxy, own, front)
	switch {
	case pick != resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED:
	case runsCloudflared:
		// A tunnel means its address is kept off DNS: never published by default.
		pick = resourcev1.RouteWay_ROUTE_WAY_FRONT
	case public && !past:
		pick = resourcev1.RouteWay_ROUTE_WAY_PROXY
	case public:
		pick = resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
	default:
		// No way in: the check says so as the way it takes, with what fixes it, so the
		// panel shows the reason and never a way it can't name.
		out = append(out, &dockwellv1.WayOption{Way: resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL, Off: facts.Name + " has no public address and no tunnel", Action: "Add a tunnel"})
		pick = resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL
	}
	if a.Way != resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
		pick = a.Way
	}
	return out, pick, hand
}

// tunnelCapabilities checks a write right only when a new rule needs it. A token
// that can't read its own rights can still prove the tunnel and offer a plan.
func (p *Publisher) tunnelCapabilities(ctx context.Context, t *target, account string, fresh bool) dnsproviders.Capabilities {
	if t.tunnelCaps == nil {
		return dnsproviders.Capabilities{}
	}
	key := fmt.Sprintf("tunnel-rights:%s:%x", account, sha256.Sum256([]byte(t.tunnelCaps.Token)))
	if fresh {
		p.cache.forget(key)
	}
	caps, _ := readFor(p, t, key, func() (dnsproviders.Capabilities, error) {
		return t.tunnelCaps.CheckCapabilities(ctx, []string{account}, false), nil
	})
	return caps
}

func needTunnelEdit(opt *dockwellv1.WayOption, url string) {
	opt.Off = "The token lacks Cloudflare Tunnel edit"
	opt.Action, opt.ActionUrl = "Add it to this token", url
}

// handRuleAt is the rule made by hand in a tunnel's document at name, where one is
// and Dockwell holds none there: where it sends, and whether that's the server's
// proxy already.
func (p *Publisher) handRuleAt(ctx context.Context, d *Document, f *dockwellv1.CloudflaredTunnel, tunnelName, name string) *dockwellv1.HandRule {
	if d == nil {
		return nil
	}
	i := d.Index(name, "")
	if i < 0 {
		return nil
	}
	held := false
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		_, err := tx.CloudflareRuleAt(ctx, f.GetTunnelId(), d.Rules[i].Hostname, "")
		held = err == nil
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil || held {
		return nil
	}
	return &dockwellv1.HandRule{
		Tunnel: f.GetTunnelId(), TunnelName: tunnelName, Hostname: d.Rules[i].Hostname, Service: d.Rules[i].Service,
		ReachesProxy: SameService(d.Rules[i].Service, f.GetReaches()),
	}
}

// offWords is a refusal as a way's state, in a line.
func offWords(err error) string {
	s := err.Error()
	if i := strings.Index(s, ". "); i > 0 {
		s = s[:i]
	}
	return strings.TrimSuffix(s, ".")
}

// denied says the DNS provider refused for want of a right.
func denied(err error) bool {
	var api *dnsproviders.APIError
	return errors.As(err, &api) && api.Denied()
}

// notFound says the DNS provider answered that the record is gone.
func notFound(err error) bool {
	var api *dnsproviders.APIError
	return errors.As(err, &api) && api.NotFound()
}

// conflict says the DNS provider refused because a record already exists.
func conflict(err error) bool {
	var api *dnsproviders.APIError
	return errors.As(err, &api) && api.Conflict()
}

// rateLimited says the DNS provider asked Dockwell to slow down (429).
func rateLimited(err error) bool {
	var api *dnsproviders.APIError
	return errors.As(err, &api) && api.RateLimited()
}
