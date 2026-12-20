// SPDX-License-Identifier: AGPL-3.0-only

// Package dnsproviders writes DNS records through a provider's API for the control
// plane: the live check of a provider's token, and the TXT records that prove a
// name by DNS-01. A provider's token stays here, on the control plane, and goes to
// no server. See docs/adr/0088-certificates-by-dns-01-and-wildcard-domains.md.
package dnsproviders

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

// Zone is a zone a token reaches, as the provider names it, with the account that
// holds it where the provider says.
type Zone struct {
	ID, Name, Account string
	// ReadOnly marks a zone whose records cannot be edited through the API, such
	// as a Hetzner secondary zone synced via AXFR (ADR 0136).
	ReadOnly bool
	// DefaultTTL is the zone's default TTL in seconds, when reported by the provider.
	DefaultTTL int
	MinTTL     int
	// Nameservers are the authoritative nameservers assigned to this zone by
	// the provider, normalized lowercase with no trailing dot (ADR 0138).
	Nameservers []string
}

// TXT is a TXT record, by its ID at the provider, with its value.
type TXT struct {
	ID, Value string
}

// API is the minimum Dockwell asks of a DNS provider's API (verify, list zones,
// and DNS-01 TXT records) on the legacy API.
type API interface {
	// Verify says whether the token is one the provider takes.
	Verify(ctx context.Context) error
	// Zones lists the zones the token reaches.
	Zones(ctx context.Context) ([]Zone, error)
	// AppendTXT adds a TXT record and returns its ID. An empty ID on
	// success means a pre-existing proof, which the caller must leave alone.
	AppendTXT(ctx context.Context, zone Zone, name, value string) (string, error)
	// TXTAt lists the TXT records at name.
	TXTAt(ctx context.Context, zone Zone, name string) ([]TXT, error)
	// Delete removes a record by its ID.
	Delete(ctx context.Context, zone Zone, id string) error
}

// RecordAPI is a provider-neutral DNS API that manages A, AAAA, CNAME and TXT
// records with TTLs for domain publishing and fleet ingress (ADR 0136). Every
// guarded provider uses Guarded instead.
type RecordAPI interface {
	API
	RecordsAt(ctx context.Context, zone Zone, name string) ([]Record, error)
	ZoneRecords(ctx context.Context, zone Zone) ([]Record, error)
	RecordsCommented(ctx context.Context, zone Zone, prefix string) ([]Record, error)
	RecordByID(ctx context.Context, zone Zone, id string) (Record, error)
	CreateRecord(ctx context.Context, zone Zone, r Record) (Record, error)
}

// ProxyAPI is Cloudflare-only: proxied records, zone SSL/TLS mode, and CNAME
// lookups on the primary DNS record token (ADR 0104, ADR 0136).
type ProxyAPI interface {
	SSLMode(ctx context.Context, zone Zone) (mode string, editable bool, err error)
	SetSSLMode(ctx context.Context, zone Zone, mode string) error
	RecordsProxied(ctx context.Context, zone Zone) ([]Record, error)
	RecordsPointingAt(ctx context.Context, zone Zone, target string) ([]Record, error)
}

// TunnelAPI is Cloudflare-only: remotely managed tunnels and connectors (ADR 0104,
// ADR 0136). A split-token install uses the tunnel token for these calls alone,
// never for zone DNS reads.
type TunnelAPI interface {
	TunnelByID(ctx context.Context, account, id string) (Tunnel, error)
	Tunnels(ctx context.Context, account string) ([]Tunnel, error)
	CreateTunnel(ctx context.Context, account, name, secret string) (Tunnel, error)
	DeleteTunnel(ctx context.Context, account, id string) error
	ReadTunnelConfig(ctx context.Context, account, id string) (TunnelConfig, error)
	WriteTunnelConfig(ctx context.Context, account, id string, config json.RawMessage) (TunnelConfig, error)
	TunnelConnectors(ctx context.Context, account, id string) ([]Connector, error)
}

// TTLUpdater changes an existing record or RRSet's TTL in place without deleting
// the live value (ADR 0136).
type TTLUpdater interface {
	ChangeTTL(ctx context.Context, zone Zone, r Record, ttl int) (Record, error)
}

type lastLiveRecordError struct{}

func (lastLiveRecordError) Error() string        { return "refusing to remove the last live DNS record" }
func (lastLiveRecordError) LastLiveRecord() bool { return true }

// ErrLastLiveRecord is returned by GuardedDeleter.DeleteKeepingOne when
// removing the target record would leave its RRSet with zero live records (C2).
var ErrLastLiveRecord error = lastLiveRecordError{}

// GuardedDeleter deletes a record only after confirming from the same final
// provider read that ownership still matches and at least one other live value
// remains in the RRSet (C2).
type GuardedDeleter interface {
	DeleteKeepingOne(ctx context.Context, zone Zone, id string) error
}

// CapabilityChecker inspects a token's capabilities without writing DNS records
// (ADR 0099, ADR 0104, ADR 0136).
type CapabilityChecker interface {
	CheckCapabilitiesForZones(ctx context.Context, found []Zone, dnsWrites bool) Capabilities
}

// DNSSECReader optionally inspects whether a provider currently has DNSSEC
// signing enabled for a zone (ADR 0138).
type DNSSECReader interface {
	DNSSECEnabled(ctx context.Context, zone Zone) (bool, error)
}

// Providers reads the DNS providers an admin connected, and reaches their APIs.
type Providers struct {
	db     *store.DB
	keeper *secrets.Keeper
	// Cloudflare reaches Cloudflare's API with a token: its own, through
	// netguard, unless a test's.
	Cloudflare func(token string) API
	// Hetzner reaches Hetzner Cloud's DNS API with a token: its own, through
	// netguard, unless a test's.
	Hetzner func(token string) API
	// Factories maps additional provider kinds to constructors so a third
	// provider is a small addition (ADR 0136).
	Factories        map[string]func(token string) API
	GuardedFactories map[string]func(Credentials) (Guarded, error)
	// Endpoints are where the REST guarded providers' APIs are, by kind: their
	// own unless a test's stand-in.
	Endpoints map[string]Endpoint

	route53        route53Cache
	cleanupMu      sync.Mutex
	pendingCleanup []PendingProbeCleanup
}

const (
	maxPendingProbeCleanups = 256
	probeCleanupTTL         = 24 * time.Hour
	maxProbeCleanupAttempts = 20
)

// PendingProbeCleanup is a temporary check TXT record whose cleanup did not
// finish during Check (or whose add outcome was ambiguous) and is retained in a
// bounded in-memory queue for automatic retry (ADR 0136, C9).
type PendingProbeCleanup struct {
	// Provider is the pinned dns.provider connection name, or empty for an
	// unsaved pre-connect token check (C9).
	Provider     string
	ProviderKind string
	Zone         Zone
	ID           string
	Name         string
	Value        string
	RetryAt      time.Time
	CreatedAt    time.Time
	Attempts     int
}

type probeCleanupKey struct {
	provider     string
	providerKind string
	zoneID       string
	name         string
	value        string
}

func probeKeyOf(it PendingProbeCleanup) probeCleanupKey {
	return probeCleanupKey{
		provider:     it.Provider,
		providerKind: it.ProviderKind,
		zoneID:       it.Zone.ID,
		name:         strings.ToLower(it.Name),
		value:        it.Value,
	}
}

// QueueProbeCleanups retains any temporary probe records whose immediate cleanup
// failed or whose add outcome was ambiguous so Dockwell retries removing those
// exact values automatically (C9). connName is the saved dns.provider name (or
// empty for an unsaved pre-connect token check); kind is the provider kind.
func (p *Providers) QueueProbeCleanups(connName, kind string, items []PendingProbeCleanup) {
	if p == nil || len(items) == 0 {
		return
	}
	now := time.Now()
	p.cleanupMu.Lock()
	defer p.cleanupMu.Unlock()
	for i := range items {
		it := items[i]
		it.Provider = connName
		it.ProviderKind = kind
		if it.CreatedAt.IsZero() {
			it.CreatedAt = now
		}
		k := probeKeyOf(it)
		exists := slices.ContainsFunc(p.pendingCleanup, func(cur PendingProbeCleanup) bool {
			return probeKeyOf(cur) == k
		})
		if !exists {
			p.pendingCleanup = append(p.pendingCleanup, it)
		}
	}
	if len(p.pendingCleanup) > maxPendingProbeCleanups {
		p.pendingCleanup = append([]PendingProbeCleanup(nil), p.pendingCleanup[len(p.pendingCleanup)-maxPendingProbeCleanups:]...)
	}
}

// PendingProbeCleanups returns a snapshot of temporary probe records still
// queued for cleanup retry.
func (p *Providers) PendingProbeCleanups() []PendingProbeCleanup {
	if p == nil {
		return nil
	}
	p.cleanupMu.Lock()
	defer p.cleanupMu.Unlock()
	return slices.Clone(p.pendingCleanup)
}

// DrainProbeCleanups retries cleaning up any queued temporary probe records for
// connName (and provider kind for unsaved pre-connect checks) whose pinned zone
// matches one of found, deleting only records matching the exact generated probe
// value. Queue results are merged atomically so items enqueued concurrently
// while a drain is in flight are never lost (C9).
func (p *Providers) DrainProbeCleanups(ctx context.Context, connName, kind string, api API, found []Zone) {
	if p == nil || api == nil || p.db != nil && CheckWrites(ctx, p.db) != nil {
		return
	}
	byID := map[string]Zone{}
	byName := map[string]Zone{}
	for _, z := range found {
		byID[z.ID] = z
		byName[z.Name] = z
	}
	p.cleanupMu.Lock()
	items := slices.Clone(p.pendingCleanup)
	p.cleanupMu.Unlock()
	if len(items) == 0 {
		return
	}
	now := time.Now()
	type drainResult struct {
		done    bool
		retryAt time.Time
	}
	results := map[probeCleanupKey]drainResult{}
	for i := range items {
		it := items[i]
		if it.Provider != "" {
			if connName == "" || it.Provider != connName {
				continue
			}
		} else if it.ProviderKind != "" && kind != "" && it.ProviderKind != kind {
			continue
		}
		var zone Zone
		var ok bool
		if it.Zone.ID != "" {
			zone, ok = byID[it.Zone.ID]
		} else {
			zone, ok = byName[it.Zone.Name]
		}
		if !ok {
			continue
		}
		if !it.RetryAt.IsZero() && now.Before(it.RetryAt) {
			continue
		}
		k := probeKeyOf(it)
		cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := deleteProbeValue(cleanupCtx, api, zone, it.ID, it.Name, it.Value)
		cancel()
		if err == nil {
			results[k] = drainResult{done: true}
			continue
		}
		var nextRetry time.Time
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.RateLimited() && !apiErr.ResetAt.IsZero() {
			nextRetry = apiErr.ResetAt
		} else {
			nextRetry = now.Add(min(time.Duration(it.Attempts+1)*15*time.Second, 5*time.Minute))
		}
		results[k] = drainResult{done: false, retryAt: nextRetry}
	}
	if len(results) == 0 {
		return
	}
	p.cleanupMu.Lock()
	defer p.cleanupMu.Unlock()
	next := make([]PendingProbeCleanup, 0, len(p.pendingCleanup))
	for i := range p.pendingCleanup {
		cur := p.pendingCleanup[i]
		if !cur.CreatedAt.IsZero() && now.Sub(cur.CreatedAt) > probeCleanupTTL {
			continue
		}
		res, attempted := results[probeKeyOf(cur)]
		if !attempted {
			next = append(next, cur)
			continue
		}
		if res.done {
			continue
		}
		cur.Attempts++
		if cur.Attempts >= maxProbeCleanupAttempts {
			continue
		}
		cur.RetryAt = res.retryAt
		next = append(next, cur)
	}
	p.pendingCleanup = next
}

// New reads providers from db, opened with keeper.
func New(db *store.DB, keeper *secrets.Keeper) *Providers {
	return &Providers{
		db:         db,
		keeper:     keeper,
		Cloudflare: func(token string) API { return NewCloudflare(token) },
		Hetzner:    func(token string) API { return NewHetzner(token) },
	}
}

// Saved is a provider as saved, with its token: it goes no further than this
// package.
type Saved struct {
	ID, Name string
	Revision int
	Spec     *resourcev1.DnsProvider
}

// All returns every saved provider, sorted by name.
func (p *Providers) All(ctx context.Context) ([]Saved, error) {
	var out []Saved
	err := p.db.View(ctx, func(tx *store.Tx) error {
		stored, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		for i := range stored {
			r := &stored[i]
			if r.Spec == nil {
				continue
			}
			spec, err := p.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return fmt.Errorf("can't read the DNS provider %s: %w", r.Name, err)
			}
			if d, ok := spec.(*resourcev1.DnsProvider); ok {
				out = append(out, Saved{ID: r.ID, Name: r.Name, Revision: r.Revision, Spec: d})
			}
		}
		return nil
	})
	slices.SortFunc(out, func(a, b Saved) int { return strings.Compare(a.Name, b.Name) })
	return out, err
}

// Info is a provider as anyone may see it: no token.
type Info struct {
	Server, KeyName, Algorithm string
	AllowPrivate               bool
	ID, Name, Provider         string
	Revision                   int
	Zones                      []string
	// TunnelTokenSet says it holds a second token, for tunnels alone.
	TunnelTokenSet bool
	// Projects are the projects it serves, by ID.
	Projects []string
	// EveryProject allows both current and future projects to use it.
	EveryProject bool
	// StrictZones are the zones it set to Full (strict).
	StrictZones []string
	// UseCloudProject says it reuses the connected cloud project's token (ADR 0136).
	UseCloudProject bool
	// MakesTokensReason says why the token is more than Dockwell needs, when its
	// last check found it can make or manage tokens (ADR 0143).
	MakesTokensReason string
	AWSPrincipal      string
}

// Shown returns every provider without its token, sorted by name. The token is
// opened with the rest of the spec, as a spec is sealed whole (ADR 0022), and
// dropped as soon as the name and zones are read; nothing here returns it.
func (p *Providers) Shown(ctx context.Context) ([]Info, error) {
	all, err := p.All(ctx)
	out := make([]Info, 0, len(all))
	for i := range all {
		s := &all[i]
		var principal string
		if s.Spec.GetProvider() == dnsprovider.Route53 {
			if e := p.db.View(ctx, func(tx *store.Tx) error {
				var e error
				principal, e = tx.DNSPrincipal(ctx, s.ID, dnsprovider.CredentialFingerprint(s.Spec))
				return e
			}); e != nil {
				return nil, e
			}
		}
		out = append(out, Info{
			AWSPrincipal: principal,
			ID:           s.ID, Name: s.Name, Revision: s.Revision, Provider: s.Spec.GetProvider(), Zones: s.Spec.GetZones(),
			TunnelTokenSet: s.Spec.GetTunnelApiToken() != "", Projects: s.Spec.GetProjects(),
			EveryProject: s.Spec.GetEveryProject(), StrictZones: s.Spec.GetStrictZones(),
			UseCloudProject: s.Spec.GetUseCloudProject(),
			Server:          s.Spec.GetRfc2136().GetServer(), KeyName: s.Spec.GetRfc2136().GetKeyName(), Algorithm: s.Spec.GetRfc2136().GetAlgorithm(), AllowPrivate: s.Spec.GetRfc2136().GetAllowPrivate(),
			MakesTokensReason: p.makesTokensReason(ctx, s),
		})
		dnsprovider.ClearCredentials(s.Spec)
	}
	return out, err
}

// makesTokensReason reads the last check of a guarded connection's token, for
// its current credential alone.
func (p *Providers) makesTokensReason(ctx context.Context, s *Saved) string {
	if !dnsprovider.IsGuarded(s.Spec.GetProvider()) || s.Spec.GetProvider() == dnsprovider.RFC2136 {
		return ""
	}
	var state int
	err := p.db.View(ctx, func(tx *store.Tx) error {
		var e error
		state, e = tx.DNSScope(ctx, store.DNSScope{Connection: s.ID, Fingerprint: dnsprovider.CredentialFingerprint(s.Spec), Type: TokenScopeType, Operation: TokenScopeManage, NameScope: TokenScopeAccount})
		return e
	})
	if err != nil || Have(state) != Has {
		return ""
	}
	return MakesTokensReason(s.Spec.GetProvider())
}

// MakesTokensReason is what a token that can make tokens means, and the fix.
func MakesTokensReason(kind string) string {
	if kind == dnsprovider.Route53 {
		return "An AWS root key has full account access. Dockwell won't use it. Use an IAM user's access key instead."
	}
	if kind == dnsprovider.DeSEC {
		return "This deSEC token has perm_manage_tokens, so anyone holding it can make tokens with any rights in the account. Make a token without it, and connect that one instead."
	}
	return ""
}

// ActionCheck is a saved provider's token checked again, on Activity: who checked
// which provider, in which zones (ADR 0088).
const ActionCheck = "dns_provider.check"

// ActionCheckTyped is a newly typed main token checked alongside a saved
// provider's tunnel token, kept distinct on Activity from re-checking the saved
// provider's own token.
const ActionCheckTyped = "dns_provider.check_typed"

// ErrNoProvider is a named provider that isn't there.
var ErrNoProvider = errors.New("there's no DNS provider of that name. List them with ListDnsProviders")

// Named returns the saved provider called name, decoding only that provider.
func (p *Providers) Named(ctx context.Context, name string) (Saved, error) {
	var out Saved
	found := false
	err := p.db.View(ctx, func(tx *store.Tx) error {
		stored, err := tx.ListKind(ctx, string(dnsprovider.Kind))
		if err != nil {
			return err
		}
		for i := range stored {
			r := &stored[i]
			if r.Name != name || r.Spec == nil {
				continue
			}
			spec, err := p.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return fmt.Errorf("can't read the DNS provider %s: %w", r.Name, err)
			}
			if d, ok := spec.(*resourcev1.DnsProvider); ok {
				out = Saved{ID: r.ID, Name: r.Name, Revision: r.Revision, Spec: d}
				found = true
			}
			return nil
		}
		return nil
	})
	if err != nil {
		return Saved{}, err
	}
	if !found {
		return Saved{}, ErrNoProvider
	}
	return out, nil
}

// CloudToken reads the sealed API token of a connected cloud project (for example
// "hetzner", ADR 0125) so a DNS provider with use_cloud_project can share the same
// connection without duplicating the secret (ADR 0136).
func (p *Providers) CloudToken(ctx context.Context, provider string) (string, error) {
	if p == nil || p.db == nil || p.keeper == nil {
		return "", fmt.Errorf("%s Cloud isn't connected. Connect it under Integrations, or paste a DNS API token", dnsprovider.DisplayName(provider))
	}
	var token string
	err := p.db.View(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		row, err := tx.GetResource(ctx, string(cloud.ProjectKind), org.ID, provider)
		if errors.Is(err, store.ErrNotFound) || (err == nil && len(row.Spec) == 0) {
			return fmt.Errorf("%s Cloud isn't connected. Connect it under Integrations, or paste a DNS API token", dnsprovider.DisplayName(provider))
		}
		if err != nil {
			return err
		}
		raw, err := p.keeper.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
		if err != nil {
			return fmt.Errorf("can't read the %s Cloud connection: %w", dnsprovider.DisplayName(provider), err)
		}
		proj, ok := raw.(*resourcev1.CloudProject)
		if !ok || proj.GetApiToken() == "" {
			return fmt.Errorf("%s Cloud isn't connected. Connect it under Integrations, or paste a DNS API token", dnsprovider.DisplayName(provider))
		}
		token = proj.GetApiToken()
		return nil
	})
	return token, err
}

// TokenFor returns the API token to use for saved, resolving use_cloud_project
// from the connected cloud project when set (ADR 0136).
func (p *Providers) TokenFor(ctx context.Context, saved Saved) (string, error) {
	if saved.Spec.GetUseCloudProject() {
		return p.CloudToken(ctx, saved.Spec.GetProvider())
	}
	return saved.Spec.GetApiToken(), nil
}

// APIFor reaches the API of a provider's kind with its token.
func (p *Providers) APIFor(provider, token string) (API, error) {
	if dnsprovider.IsGuarded(provider) {
		return nil, errors.New("this provider requires guarded DNS writes")
	}
	if fn := p.Factories[provider]; fn != nil {
		return fn(token), nil
	}
	switch provider {
	case dnsprovider.Cloudflare:
		return p.Cloudflare(token), nil
	case dnsprovider.Hetzner:
		if p.Hetzner != nil {
			return p.Hetzner(token), nil
		}
		return NewHetzner(token), nil
	default:
		return nil, fmt.Errorf("a DNS provider writes through Cloudflare or Hetzner's API for now, and %q isn't one of them", provider)
	}
}

// Off is an API that's never reached, saying why, as in a test with no stand-in.
type Off string

// Verify says why the provider isn't reached.
func (o Off) Verify(context.Context) error { return errors.New(string(o)) }

// Zones says why the provider isn't reached.
func (o Off) Zones(context.Context) ([]Zone, error) { return nil, errors.New(string(o)) }

// AppendTXT says why the provider isn't reached.
func (o Off) AppendTXT(context.Context, Zone, string, string) (string, error) {
	return "", errors.New(string(o))
}

// TXTAt says why the provider isn't reached.
func (o Off) TXTAt(context.Context, Zone, string) ([]TXT, error) { return nil, errors.New(string(o)) }

// Delete says why the provider isn't reached.
func (o Off) Delete(context.Context, Zone, string) error { return errors.New(string(o)) }

// State is what a check of a token came to, taken together.
type State int

// What a check can come to.
const (
	// Writes is a token that wrote and deleted a record in every zone asked for.
	Writes State = iota + 1
	// Refused is a token the provider wouldn't take.
	Refused
	// CantWrite is a good token that couldn't write in a zone asked for, or
	// reaches none.
	CantWrite
	// Unreachable is a provider that couldn't be reached.
	Unreachable
	// Reaches is a good token, with no zone asked for, so nothing written.
	Reaches
)

// ZoneCheck is what writing a record in one zone came to.
type ZoneCheck struct {
	Zone   string
	Writes bool
	Detail string
	// DeniedWrite is true when the provider rejected the write specifically for
	// missing write permissions (as opposed to maintenance, quota, lock, or
	// change protection).
	DeniedWrite bool
	// PendingCleanup is set when a temporary probe could not be cleaned up yet
	// and must be retried automatically.
	PendingCleanup *PendingProbeCleanup
}

// Result is what a check found.
type Result struct {
	State   State
	Reaches []string
	Zones   []ZoneCheck
	Detail  string
	// DeniedWrite is true when at least one zone failed specifically for missing
	// token write permissions.
	DeniedWrite bool
	// PendingCleanups holds any temporary check probes whose cleanup failed and
	// should be retried automatically.
	PendingCleanups []PendingProbeCleanup
	// Found are the zones the token reaches, with their accounts.
	Found []Zone
}

// checkTimeout bounds a whole check, as a form waits on it.
const checkTimeout = 30 * time.Second

// CheckConnection allows discovery during a restore but holds write probes.
func (p *Providers) CheckConnection(ctx context.Context, api API, zones []string) Result {
	if len(zones) > 0 {
		if err := CheckWrites(ctx, p.db); err != nil {
			return failed(err)
		}
	}
	return Check(ctx, api, zones)
}

// Check verifies a token, lists the zones it reaches, and in each of zones writes a
// TXT record, reads it back and deletes it, whatever else happens. It never says
// the token.
func Check(ctx context.Context, api API, zones []string) Result {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if err := api.Verify(ctx); err != nil {
		return failed(err)
	}
	reached, err := api.Zones(ctx)
	if err != nil {
		return failed(err)
	}
	out := Result{Found: reached}
	byName := map[string]Zone{}
	for _, z := range reached {
		out.Reaches = append(out.Reaches, z.Name)
		byName[z.Name] = z
	}
	slices.Sort(out.Reaches)
	if len(zones) == 0 {
		if len(reached) == 0 {
			out.State, out.Detail = CantWrite, noZonesHint(api)
			return out
		}
		out.State = Reaches
		return out
	}
	out.State = Writes
	out.Zones = make([]ZoneCheck, len(zones))
	// A few zones at a time, so up to 50 fit in the check's time.
	var wg sync.WaitGroup
	slots := make(chan struct{}, zonesAtOnce)
	for i, name := range zones {
		out.Zones[i].Zone = name
		z, ok := byName[name]
		if !ok {
			out.Zones[i].Detail = missingZoneHint(api, name)
			continue
		}
		if z.ReadOnly {
			out.Zones[i].Detail = name + " is a secondary zone, so Dockwell can't edit its records here. Make it a primary zone at the provider, or connect its primary DNS provider"
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			out.Zones[i].Writes, out.Zones[i].Detail, out.Zones[i].DeniedWrite, out.Zones[i].PendingCleanup = writeAndDelete(ctx, api, z)
		})
	}
	wg.Wait()
	for _, zc := range out.Zones {
		if zc.DeniedWrite {
			out.DeniedWrite = true
		}
		if zc.PendingCleanup != nil {
			out.PendingCleanups = append(out.PendingCleanups, *zc.PendingCleanup)
		}
		if !zc.Writes {
			out.State = CantWrite
			if out.Detail == "" {
				out.Detail = zc.Detail
			}
		}
	}
	return out
}

// zonesAtOnce is how many zones a check writes in at once.
const zonesAtOnce = 4

// probeCleanupBackoff is the initial delay between automatic cleanup retries for
// a temporary probe record; tests may lower it.
var probeCleanupBackoff = 250 * time.Millisecond

// writeAndDelete writes a TXT record of its own in zone, reads it back, and
// deletes it, saying what went wrong in the provider's words. A write that failed
// other than by the provider refusing it may have been written all the same, so
// only the exact generated probe value is cleaned up, with automatic retries.
func writeAndDelete(ctx context.Context, api API, zone Zone) (ok bool, detail string, deniedWrite bool, pending *PendingProbeCleanup) {
	tag := make([]byte, 6)
	_, _ = rand.Read(tag)
	name := "_dockwell-check-" + hex.EncodeToString(tag) + "." + zone.Name
	value := "dockwell check " + hex.EncodeToString(tag)
	id, err := api.AppendTXT(ctx, zone, name, value)
	if err == nil && id == "" {
		return false, "The temporary check record already exists. Check the connection again", false, nil
	}
	// Start the cleanup timeout AFTER AppendTXT finishes so a slow add action
	// never exhausts the cleanup budget before cleanup begins (H9).
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err != nil {
		if !refusedWrite(err) {
			if left := retryProbeCleanup(cleanup, api, zone, "", name, value); left != nil {
				pending = pendingProbe(zone, "", name, value, left)
				return false, words(err) + ". Dockwell couldn't finish removing the temporary check record (" + name + ") yet and will retry automatically; check again shortly", false, pending
			}
			// Even when the immediate cleanup read saw nothing, an ambiguous add
			// (timeout, transport drop, or 5xx) can settle asynchronously at the
			// provider; retain the exact probe intent for background retry (C9).
			pending = pendingProbe(zone, "", name, value, err)
			return false, writeDeniedHint(api, err), false, pending
		}
		var apiErr *APIError
		denied := errors.As(err, &apiErr) && apiErr.Denied()
		return false, writeDeniedHint(api, err), denied, nil
	}
	found, readErr := api.TXTAt(ctx, zone, name)
	if delErr := retryProbeCleanup(cleanup, api, zone, id, name, value); delErr != nil {
		pending = pendingProbe(zone, id, name, value, delErr)
		var apiErr *APIError
		denied := errors.As(delErr, &apiErr) && apiErr.Denied()
		return false, probeCleanupHint(api, name, delErr), denied, pending
	}
	switch {
	case readErr != nil:
		return false, words(readErr), false, nil
	case !slices.ContainsFunc(found, func(t TXT) bool { return t.Value == value }):
		return false, "It wrote a record that then wasn't there, " + name, false, nil
	}
	return true, "", false, nil
}

func pendingProbe(zone Zone, id, name, value string, err error) *PendingProbeCleanup {
	p := &PendingProbeCleanup{Zone: zone, ID: id, Name: name, Value: value}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.RateLimited() && !apiErr.ResetAt.IsZero() {
		p.RetryAt = apiErr.ResetAt
	}
	return p
}

// retryProbeCleanup attempts to delete the exact temporary probe value up to 3
// times with bounded backoff, stopping early if the record is already gone or
// the provider refuses the token/permissions.
func retryProbeCleanup(ctx context.Context, api API, zone Zone, id, name, value string) error {
	wait := probeCleanupBackoff
	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			delay := wait
			var apiErr *APIError
			if errors.As(lastErr, &apiErr) && apiErr.RetryAfter > 0 {
				// Respect short RateLimit-Reset / Retry-After waits within the cleanup budget.
				if apiErr.RetryAfter > 3*time.Second {
					return lastErr
				}
				delay = apiErr.RetryAfter
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return lastErr
			case <-timer.C:
			}
			wait *= 2
		}
		err := deleteProbeValue(ctx, api, zone, id, name, value)
		if err == nil {
			return nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.Refused() || apiErr.Denied() || apiErr.Protected() || apiErr.WrongZoneMode()) {
			return err
		}
	}
	return lastErr
}

// deleteProbeValue removes only the generated probe value at name, never
// touching unrelated TXT values at the same name.
func deleteProbeValue(ctx context.Context, api API, zone Zone, id, name, value string) error {
	if id != "" {
		err := api.Delete(ctx, zone, id)
		if err == nil {
			return nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.NotFound() {
			return nil
		}
		return err
	}
	return deleteAt(ctx, api, zone, name, value)
}

// refusedWrite says the provider answered a write with a refusal of its own, 4xx
// (other than 408/409/423/429 which can be transient or ambiguous), so nothing
// was written.
func refusedWrite(err error) bool {
	var api *APIError
	if !errors.As(err, &api) {
		return false
	}
	switch api.Status {
	case 408, 409, 423, 429:
		return false
	default:
		return api.Status >= 400 && api.Status < 500
	}
}

// deleteAt deletes ONLY TXT records at name whose value matches value, as one
// written by a write whose answer was lost, never touching sibling TXT values.
func deleteAt(ctx context.Context, api API, zone Zone, name, value string) error {
	found, err := api.TXTAt(ctx, zone, name)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range found {
		if t.Value != value {
			continue
		}
		if err := api.Delete(ctx, zone, t.ID); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.NotFound() {
				continue
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func probeCleanupHint(api API, name string, err error) string {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Denied() {
		if _, ok := api.(*Hetzner); ok {
			return "Dockwell wrote a temporary check record (" + name + ") and couldn't remove it yet (" + words(err) + "). Give the Hetzner token Read & Write access and check again so Dockwell can remove it"
		}
		return "Dockwell wrote a temporary check record (" + name + ") and couldn't remove it yet (" + words(err) + "). Give the Cloudflare token DNS:Edit and check again so Dockwell can remove it"
	}
	if errors.As(err, &apiErr) && apiErr.RateLimited() {
		return "Dockwell wrote a temporary check record (" + name + ") and hit " + apiErr.Provider + "'s rate limit while removing it. Dockwell will retry removing it automatically; check again in a minute"
	}
	return "Dockwell wrote a temporary check record (" + name + ") and couldn't remove it yet (" + words(err) + "). Dockwell will retry removing it automatically; check again shortly"
}

// failed is a check that stopped before any zone, with why.
func failed(err error) Result {
	var api *APIError
	switch {
	case errors.Is(err, ErrGlobalKey):
		return Result{State: Refused, Detail: sentence(err.Error())}
	case errors.As(err, &api) && api.Refused():
		return Result{State: Refused, Detail: api.Error()}
	case errors.As(err, &api) && api.RateLimited():
		return Result{State: Unreachable, Detail: fmt.Sprintf("Too many requests at %s. Wait a minute and try again", api.Provider)}
	case errors.As(err, &api) && api.Maintenance():
		return Result{State: Unreachable, Detail: api.Provider + " is under maintenance. Wait a few minutes and try again"}
	case errors.As(err, &api):
		return Result{State: CantWrite, Detail: api.Error(), DeniedWrite: api.Denied()}
	}
	return Result{State: Unreachable, Detail: sentence(err.Error())}
}

// words is an error as a check shows it: a provider's in its own words.
func words(err error) string {
	var api *APIError
	if errors.As(err, &api) {
		return api.Error()
	}
	return sentence(err.Error())
}

func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func noZonesHint(api API) string {
	if _, ok := api.(*Hetzner); ok {
		return "The token reaches no DNS zone in this Hetzner Cloud project. Create a primary DNS zone in Hetzner Console, or use the project that holds your zones"
	}
	return "The token reaches no zone. Give it Zone:Read and DNS:Edit for your zones"
}

func missingZoneHint(api API, name string) string {
	if _, ok := api.(*Hetzner); ok {
		return "The token doesn't reach " + name + " in this Hetzner Cloud project. Check that " + name + " is in this project in Hetzner Console"
	}
	return "The token doesn't reach " + name + ". Give it Zone:Read and DNS:Edit for it"
}

func writeDeniedHint(api API, err error) string {
	var apiErr *APIError
	if _, ok := api.(*Hetzner); ok && errors.As(err, &apiErr) {
		switch {
		case apiErr.Maintenance():
			return apiErr.Error() + ". Hetzner DNS is under maintenance; wait a few minutes and try again"
		case apiErr.QuotaExceeded():
			return apiErr.Error() + ". This Hetzner zone or project reached its DNS record limit; remove unused records or request a higher limit in Hetzner Console"
		case apiErr.Protected():
			return apiErr.Error() + ". Remove change protection on the RRSet in Hetzner Console, then try again"
		case apiErr.Locked():
			return apiErr.Error() + ". This Hetzner resource is locked by another operation; wait a moment and try again"
		case apiErr.ConcurrentConflict():
			return apiErr.Error() + ". Another change updated this Hetzner RRSet at the same time; try again"
		case apiErr.WrongZoneMode():
			return apiErr.Error() + ". Secondary zones are read-only at Hetzner; switch the zone to primary or connect its primary DNS provider"
		case apiErr.Denied():
			return apiErr.Error() + ". The token lacks write access for DNS. Create a Read & Write API token in Hetzner Console, then paste it here"
		case apiErr.RateLimited():
			return apiErr.Error() + ". Hetzner's API limit was reached; wait a minute and try again"
		}
	}
	return words(err)
}

// OwnsChallenge checks the creation receipt against the current TXT record.
// Hetzner shares TTL across the set and includes the comment in the ID.
func OwnsChallenge(ctx context.Context, api API, zone Zone, id, name, value string) (bool, error) {
	if id == "" {
		return false, nil
	}
	if reader, ok := api.(RecordAPI); ok {
		r, err := reader.RecordByID(ctx, zone, id)
		if errors.Is(err, ErrOwnershipChanged) || isRecordMissing(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if r.ID != id || r.Type != "TXT" || !strings.EqualFold(r.Name, name) || r.Comment != "" || r.Proxied {
			return false, nil
		}
		if _, ok := parseHetznerRecordID(id); ok {
			return r.Content == value, nil
		}
		// Cloudflare can return either presentation of a TXT proof and
		// normalize its TTL. Neither changes which proof this ID holds.
		content := r.Content
		if unquoted, err := strconv.Unquote(content); err == nil {
			content = unquoted
		}
		return content == value, nil
	}
	records, err := api.TXTAt(ctx, zone, name)
	return slices.ContainsFunc(records, func(r TXT) bool { return r.ID == id && r.Value == value }), err
}
