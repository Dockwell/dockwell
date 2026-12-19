// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// Facts are what publishing needs to know of a server.
type Facts struct {
	// Name is the server's name, as plans say it.
	Name string
	// Public are its public addresses, which a proxied or DNS-only record points at.
	Public []netip.Addr
	// WaysOut are the addresses it leaves from, as ADR 0034 knows them, which a
	// tunnel's connections come from where no connector ID can be read.
	WaysOut []string
	// SharesWith are the other servers of the fleet that leave from one of the same
	// addresses, which addresses alone can't tell from this one (ADR 0104, section 3).
	SharesWith []string
}

// Publisher plans and takes a change's steps at Cloudflare (ADR 0104).
type Publisher struct {
	DB        *store.DB
	Providers *dnsproviders.Providers
	// Install is this control plane's install ID, which every record's comment
	// names: "dockwell <install-id> <route-id>".
	Install string
	// Tunnels asks a server's agent which tunnels cloudflared runs there now.
	Tunnels func(ctx context.Context, server string) ([]*dockwellv1.CloudflaredTunnel, error)
	// Server says what publishing needs of a server.
	Server func(ctx context.Context, server string) (Facts, error)
	// Panel says every name the panel answers to, and its own listener as a
	// tunnel's rule would name it.
	Panel func(ctx context.Context) PanelNames
	// ProjectOf says the project an environment is in.
	ProjectOf func(ctx context.Context, environment string) (string, error)
	// Routes are every route as it stands, by resource ID, to tell when a zone's
	// rule is the last route's.
	Routes func(ctx context.Context, tx *store.Tx) (map[string]*resourcev1.Route, error)
	// RouteByID reads a single committed route by resource ID inside tx without
	// scanning every route in the install (Y4).
	RouteByID func(ctx context.Context, tx *store.Tx, routeID string) (*resourcev1.Route, error)
	// HostPorts are the ports a service publishes on its server, by its
	// environment and name: an app's own ports, which a tunnel's rule made by hand
	// may point at, for Move it to Dockwell.
	HostPorts func(ctx context.Context, environment, service string) ([]uint32, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// LockWait is how long a step waits for another writer of a tunnel; zero waits
	// a minute.
	LockWait time.Duration
	// Delegation reads public NS delegation and authoritative DNS answers
	// (ADR 0138). Nil disables delegation auto-picking and move verification.
	Delegation dnsproviders.DelegationReader
	// Serving reports whether an ingress server is currently healthy for domain
	// on family (4 or 6), as tracked by the fleet record keeper (ADR 0138).
	Serving func(server, domain string, family int) (healthy, known bool)
	// FleetCertificateExpiry returns the current fleet certificate's expiry, if known.
	FleetCertificateExpiry func(context.Context, string) (time.Time, error)
	// DomainCertificate returns the latest certificate status reported by server
	// for domain, or nil before any report arrives. Nil disables the check (C5).
	DomainCertificate func(server, domain string) (cert *dockwellv1.Certificate, connected bool)
	// OnRenewalChange is called (non-blocking) when an active DNS provider move's
	// DNS-01 renewal side changes, so the certificate manager can retry a failing
	// order on the newly authoritative provider right away (ADR 0138, part d1).
	OnRenewalChange func(domain string)
	// Logger logs background DNS move and delegation diagnostics; nil uses slog.Default().
	Logger *slog.Logger

	// cache keeps what a live check reads that changes slowly.
	cache cache
	// drifting is the drift read under way, which another joins (#820).
	drifting          drifting
	moveMu            sync.Mutex
	moveWake          chan struct{}
	moveWakeImmediate bool
	moveFlightMu      sync.Mutex
	moveFlight        map[string]*moveCall
	moveForceAt       map[string]time.Time
	zoneIDErrMu       sync.Mutex
	zoneIDErr         map[string]zoneIDFailure
	// driftedAt is when drift last read each deSEC zone, so drift is paced to
	// its share of the account's day (ADR 0143, section 7).
	driftedMu sync.Mutex
	driftedAt map[string]time.Time
}

var (
	_ revision.Publisher            = (*Publisher)(nil)
	_ revision.CertificatePublisher = (*Publisher)(nil)
	_ revision.PublishCommitter     = (*Publisher)(nil)
)

func (p *Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Comment is what a record Dockwell writes says of itself, so a step run again
// finds it, and a control plane restored from a backup tells its records from those
// made by hand (ADR 0104, section 5).
func (p *Publisher) Comment(routeID string) string {
	return "dockwell " + p.Install + " " + routeID
}

// target is where a route publishes: its provider, its token's API, and its zone.
type target struct {
	guarded                 dnsproviders.Guarded
	connection, fingerprint string
	provider                string
	providerKind            string
	displayName             string
	quotaScope              string
	dns                     dnsproviders.RecordAPI
	proxy                   dnsproviders.ProxyAPI
	tunnels                 dnsproviders.TunnelAPI
	tunnelCaps              *dnsproviders.Cloudflare
	zone                    dnsproviders.Zone
	// cached says it's a live check's, whose reads may be up to 30 seconds old.
	cached bool
}

func (p *Publisher) providerKindOf(ctx context.Context, provider string) string {
	if saved, err := p.Providers.Named(ctx, provider); err == nil && saved.Spec.GetProvider() != "" {
		return saved.Spec.GetProvider()
	}
	return dnsprovider.Cloudflare
}

func (p *Publisher) target(ctx context.Context, provider, name string) (*target, error) {
	saved, err := p.Providers.Named(ctx, provider)
	if errors.Is(err, dnsproviders.ErrNoProvider) {
		return nil, Unreadable{fmt.Errorf("%s names the DNS provider %s, which isn't connected: %w", name, provider, err)}
	}
	if err != nil {
		return nil, err
	}
	return p.targetFrom(ctx, saved, name)
}

func (p *Publisher) targetFrom(ctx context.Context, saved dnsproviders.Saved, name string) (*target, error) {
	provider := saved.Name
	kind := saved.Spec.GetProvider()
	display := dnsprovider.DisplayName(kind)
	if dnsprovider.IsGuarded(kind) {
		return p.guardedTarget(ctx, saved, name)
	}
	tok, err := p.Providers.TokenFor(ctx, saved)
	if err != nil {
		return nil, Unreadable{err}
	}
	api, err := p.Providers.APIFor(kind, tok)
	if err != nil {
		return nil, err
	}
	rec, ok := api.(dnsproviders.RecordAPI)
	if !ok {
		return nil, fmt.Errorf("%s doesn't support publishing domain records", display)
	}
	proxy, _ := api.(dnsproviders.ProxyAPI)
	tunnels, _ := api.(dnsproviders.TunnelAPI)
	tunnelCaps, _ := api.(*dnsproviders.Cloudflare)
	sum := sha256.Sum256([]byte(tok))
	scope := kind + ":" + hex.EncodeToString(sum[:8])
	t := &target{provider: provider, providerKind: kind, displayName: display, quotaScope: scope, dns: rec, proxy: proxy, tunnels: tunnels, tunnelCaps: tunnelCaps}
	if second := saved.Spec.GetTunnelApiToken(); second != "" {
		if api, err := p.Providers.APIFor(kind, second); err == nil {
			if c, ok := api.(dnsproviders.TunnelAPI); ok {
				t.tunnels = c
			}
			if c, ok := api.(*dnsproviders.Cloudflare); ok {
				t.tunnelCaps = c
			}
		}
	}
	zoneName := ""
	for _, z := range saved.Spec.GetZones() {
		if dnsprovider.Covers(z, name) && len(z) > len(zoneName) {
			zoneName = z
		}
	}
	if zoneName == "" {
		return nil, fmt.Errorf("%s is in none of %s's zones, so Dockwell can't publish it there", name, provider)
	}
	// A token's zones change seldom; a new token reads them again.
	zones, err := readFor(p, &target{cached: true, quotaScope: scope}, "zones:"+provider+":"+hex.EncodeToString(sum[:8]), func() ([]dnsproviders.Zone, error) { return rec.Zones(ctx) })
	if err != nil {
		err = fmt.Errorf("can't read %s's zones at %s: %w", provider, display, err)
		if refused(err) {
			err = Unreadable{err}
		}
		return nil, err
	}
	for _, z := range zones {
		if z.Name == zoneName {
			t.zone = z
			return t, nil
		}
	}
	return nil, Unreadable{fmt.Errorf("%s's token doesn't reach %s at %s any more. Check the provider again under Integrations", provider, zoneName, display)}
}

// ErrShared is a tunnel connected from somewhere besides the server it's proved on,
// or from there no more, which Cloudflare sends a zone's names to.
var ErrShared = errors.New("its names go to whichever connection answers")

// ErrUnproven is a tunnel Dockwell can't prove runs on the server alone: run more
// than once there in ways that disagree, unread, or not connected.
var ErrUnproven = errors.New("Dockwell can't prove it runs on the server alone") //nolint:staticcheck // the product's name

// proofFailed is a tunnel's proof refused in words, of a kind (ErrShared or
// ErrUnproven) the drift timer marks.
type proofFailed struct {
	said string
	kind error
}

func (p proofFailed) Error() string        { return p.said }
func (p proofFailed) Is(target error) bool { return target == p.kind }

// handedOver says the record id is Dockwell's own, of another route of the change
// that publishes name no more, while route publishes it now.
func (p *Publisher) handedOver(ctx context.Context, id, route, name string, inChange map[string]*resourcev1.Route) bool {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil || row.RouteID == route {
		return false
	}
	if _, ok := inChange[row.RouteID]; !ok {
		return false
	}
	return publishedElsewhere(inChange, row.RouteID, name, "") == route
}

// AdminCaller says the caller ctx carries is an admin of the install, or that it
// carries none, as the control plane's own work does.
func AdminCaller(ctx context.Context) bool {
	c, ok := place.CallerFrom(ctx)
	return !ok || store.RoleRank(place.Holds(c.Grants, place.Install)) >= store.RoleRank(store.RoleAdmin)
}

// Unreadable is a reason Dockwell can't read what it published at all, short of
// someone fixing it: its provider isn't connected any more, or Cloudflare refuses the
// token. Anything else may pass on its own.
type Unreadable struct{ error }

func (u Unreadable) Unwrap() error { return u.error }

// refused says Cloudflare refused the token, or a right it needs.
func refused(err error) bool {
	var api *dnsproviders.APIError
	return errors.As(err, &api) && (api.Refused() || denied(err))
}

// desired is a record a route's publishing writes.
func desired(name, tunnel string, way resourcev1.RouteWay, facts Facts, comment string) ([]dnsproviders.Record, error) {
	switch way {
	case resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL:
		return []dnsproviders.Record{{Type: "CNAME", Name: name, Content: tunnel + ".cfargotunnel.com", Proxied: true, TTL: 1, Comment: comment}}, nil
	case resourcev1.RouteWay_ROUTE_WAY_PROXY, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS:
		var out []dnsproviders.Record
		for _, a := range facts.Public {
			typ := "A"
			if a.Is6() && !a.Is4In6() {
				typ = "AAAA"
			}
			if slices.ContainsFunc(out, func(r dnsproviders.Record) bool { return r.Type == typ }) {
				continue
			}
			out = append(out, dnsproviders.Record{Type: typ, Name: name, Content: a.Unmap().String(), Proxied: way == resourcev1.RouteWay_ROUTE_WAY_PROXY, TTL: 1, Comment: comment})
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("%s has no public address, so a record can't point at it. Publish %s through a tunnel", facts.Name, name)
		}
		return out, nil
	case resourcev1.RouteWay_ROUTE_WAY_FRONT, resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED, resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL:
	}
	return nil, nil
}

// checkUnproxyIPv4 refuses moving a proxied domain to DNS-only records when no
// serving server has a public IPv4 address. Cloudflare's proxy answers both A
// and AAAA even for an IPv6-only origin, so leaving the proxy without a public
// IPv4 address takes the domain offline for IPv4-only visitors (ADR 0138, B1).
func (p *Publisher) checkUnproxyIPv4(ctx context.Context, r revision.PublishRoute) error {
	servers := r.Servers
	if len(servers) == 0 && r.Server != "" {
		servers = []string{r.Server}
	}
	for _, srv := range servers {
		facts, err := p.Server(ctx, srv)
		if err != nil {
			return err
		}
		for _, a := range facts.Public {
			if !a.Is6() || a.Is4In6() {
				return nil
			}
		}
	}
	if r.After.GetFleet() != nil {
		return fmt.Errorf("%s has no public IPv4 address on any serving server, so IPv4 visitors would get no answer once it leaves Cloudflare's proxy. Give a serving server a public IPv4 address, or move it to another Cloudflare connection and keep the proxy", r.After.GetDomain())
	}
	return fmt.Errorf("%s has no public IPv4 address at its server, so IPv4 visitors would get no answer once it leaves Cloudflare's proxy. Give the server a public IPv4 address, or move it to another Cloudflare connection and keep the proxy", r.After.GetDomain())
}

// checkUnproxyCertificate refuses starting a move off Cloudflare's proxy to
// DNS-only records until every serving server reports an issued automatic
// certificate, for example right after switching away from a custom certificate
// with Use automatic certificate (ADR 0138, C5).
func (p *Publisher) checkUnproxyCertificate(r revision.PublishRoute) error {
	if p.DomainCertificate == nil || r.After.GetTls() == ingress.TLSOff || r.After.GetCustomCert() != nil {
		return nil
	}
	domain := strings.ToLower(strings.TrimSpace(r.After.GetDomain()))
	servers := r.Servers
	if len(servers) == 0 && r.Server != "" {
		servers = []string{r.Server}
	}
	var missing, failed bool
	for _, srv := range servers {
		cert, _ := p.DomainCertificate(srv, domain)
		if cert != nil && cert.GetState() == dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED && !cert.GetCustom() {
			continue
		}
		missing = true
		if cert != nil && cert.GetState() == dockwellv1.CertificateState_CERTIFICATE_STATE_FAILED {
			failed = true
		}
	}
	if !missing {
		return nil
	}
	if failed {
		return &revision.UnreadyCertificateError{
			Domain:  domain,
			Failed:  true,
			Message: domain + "'s automatic certificate failed to issue, so visitors who reach it after it leaves Cloudflare's proxy would get a certificate error. Fix the certificate error on Domains first, or move it to another Cloudflare connection and keep the proxy",
		}
	}
	return &revision.UnreadyCertificateError{
		Domain:  domain,
		Message: domain + "'s automatic certificate isn't issued yet, so visitors who reach it after it leaves Cloudflare's proxy would get a certificate error. Wait until the certificate is issued, then start the move again",
	}
}

// unproxied has each DNS-only address record a move writes for a domain
// published through Cloudflare's proxy ask its own passkey: it shows visitors
// the server's address, and the proxy no longer covers it there (ADR 0138,
// section 8, part b).
func unproxied(steps []resource.Step, domain string) {
	for i := range steps {
		ps := steps[i].Provider
		if ps == nil || ps.Record == nil || ps.Record.Proxied || ps.Record.Type != "A" && ps.Record.Type != "AAAA" {
			continue
		}
		switch ps.Action {
		case resource.ProviderCreateRecord, resource.ProviderReplaceRecord, resource.ProviderTakeOnRecord:
			steps[i].HostAccess = append(steps[i].HostAccess, resource.Access{
				Kind: resource.AccessDNSUnproxy, Path: domain, Detail: ps.Record.Type + " " + ps.Record.Content, Address: ps.Provider, Type: ps.ProviderKind,
			})
		default:
		}
	}
}

// addressLike are the types a CNAME can't sit beside, nor each other beside one.
func addressLike(t string) bool { return t == "A" || t == "AAAA" || t == "CNAME" }

// pastCertificate says name is two labels or more below zone, where Cloudflare's
// free certificate doesn't reach (ADR 0104, Verified 2).
func pastCertificate(zone, name string) bool {
	rest := strings.TrimSuffix(name, "."+zone)
	return rest != name && strings.Contains(rest, ".")
}

// writesWords says what a record Dockwell writes is, naming a tunnel by its name, as
// "CNAME to web-1's tunnel, proxied", never by its ID (the polish round).
func (p *Publisher) writesWords(ctx context.Context, t *target, r dnsproviders.Record) string {
	if r.Type != "CNAME" || !strings.HasSuffix(r.Content, ".cfargotunnel.com") {
		return recordWords(r)
	}
	id := strings.TrimSuffix(r.Content, ".cfargotunnel.com")
	name := id
	if t.tunnels != nil {
		if info, err := readFor(p, t, "info:"+id, func() (dnsproviders.Tunnel, error) {
			return t.tunnels.TunnelByID(ctx, t.zone.Account, id)
		}); err == nil && info.Name != "" {
			name = info.Name
		}
	}
	if r.Proxied {
		return "CNAME to " + name + "'s tunnel, proxied"
	}
	return "CNAME to " + name + "'s tunnel"
}

func recordWords(r dnsproviders.Record) string {
	if r.Proxied {
		return r.Type + " " + r.Content + ", proxied"
	}
	return r.Type + " " + r.Content
}

func step(route revision.PublishRoute, action resource.Action, p resource.ProviderStep, access ...resource.Access) resource.Step {
	return resource.Step{Ref: route.Ref, Decision: resource.Decision{Action: action, Provider: &p, HostAccess: access}}
}

// orphanedRouteReceipt identifies a receipt left at a disconnected provider
// after the route already settled on another provider. It cannot authorize a
// direct provider switch or discard another route's ownership.
func (p *Publisher) orphanedRouteReceipt(ctx context.Context, r revision.PublishRoute, w store.CloudflareRecord) bool {
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if before == nil || after == nil || before.GetProvider() != after.GetProvider() || before.GetMove() != nil || after.GetMove() != nil ||
		w.RouteID != r.ID || w.Provider == after.GetProvider() {
		return false
	}
	_, err := p.Providers.Named(ctx, w.Provider)
	return errors.Is(err, dnsproviders.ErrNoProvider)
}

// Plan works out each route's steps at Cloudflare: what it publishes after the
// change against what Dockwell wrote for it, what Cloudflare holds at its name, and
// what its tunnel's document needs.
func (p *Publisher) Plan(ctx context.Context, changeID string, routes []revision.PublishRoute, providers []revision.PublishProvider) (map[resource.Ref][]resource.Step, error) {
	return p.PlanWithCertificates(ctx, changeID, routes, providers, nil)
}

// PlanWithCertificates plans publishing steps for a change while checking
// shared wildcard certificate edits alongside routes and DNS providers
// (ADR 0138, section 8, part d2).
func (p *Publisher) PlanWithCertificates(ctx context.Context, changeID string, routes []revision.PublishRoute, providers []revision.PublishProvider, certs []revision.PublishCertificate) (map[resource.Ref][]resource.Step, error) {
	var err error
	routes, err = p.prepareMoveRetries(ctx, routes)
	if err != nil {
		return nil, err
	}
	out := map[resource.Ref][]resource.Step{}
	rules := map[string]bool{} // rules a route of this change adds already, by tunnel|hostname
	inChange := map[string]*resourcev1.Route{}
	for i := range routes {
		inChange[routes[i].ID] = routes[i].After
	}
	// What the change's own providers serve after it, by name.
	serving := map[string]*resourcev1.DnsProvider{}
	for _, pp := range providers {
		if pp.Before != nil && pp.After != nil && pp.Before.GetProvider() != pp.After.GetProvider() {
			return nil, fmt.Errorf("a DNS provider's kind can't change from %s to %s once it exists. Connect a new DNS provider instead", dnsprovider.DisplayName(pp.Before.GetProvider()), dnsprovider.DisplayName(pp.After.GetProvider()))
		}
		serving[pp.Ref.Name] = pp.After
	}
	// Unified scope rule (E2, E3, E5, F2, F3, #1156): read all managed DNS
	// records once and validate every route's destination scope and every
	// provider removal/token change before any destination write planning runs.
	var allReceipts []store.CloudflareRecord
	if len(routes) > 0 || len(providers) > 0 {
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			allReceipts, err = tx.CloudflareRecordsAll(ctx)
			return err
		}); err != nil {
			return nil, err
		}
	}
	if len(routes) > 0 {
		receiptsByName := map[string][]store.CloudflareRecord{}
		for i := range allReceipts {
			k := strings.ToLower(allReceipts[i].Name)
			receiptsByName[k] = append(receiptsByName[k], allReceipts[i])
		}
		for i := range routes {
			if err := p.checkGuardedMoves(ctx, routes[i]); err != nil {
				return nil, err
			}
		}
		if err := p.checkScopeRule(ctx, routes, receiptsByName, serving, certs); err != nil {
			return nil, err
		}
	}
	if len(certs) > 0 {
		if err := p.checkMovingCertificateEdits(ctx, certs, routes, serving); err != nil {
			return nil, err
		}
	}
	for i := range routes {
		pub := routes[i].After.GetPublish()
		if name := pub.GetCertificateDnsProvider(); pub.GetReleaseDnsMove() && name != "" {
			if _, edited := serving[name]; edited {
				return nil, errors.New("review changes to the certificate's DNS connection before releasing DNS management")
			}
		}
		steps, err := p.planRoute(ctx, changeID, routes[i], rules, inChange, serving)
		if err != nil {
			if routes[i].Before.GetPublish().GetMove() != nil && !errors.As(err, new(*revision.DNSMoveRefusal)) &&
				!routes[i].After.GetPublish().GetReleaseDnsMove() {
				err = dnsReleaseAdvice(err)
			}
			return nil, err
		}
		out[routes[i].Ref] = steps
	}
	for _, pp := range providers {
		if dnsprovider.IsGuarded(pp.After.GetProvider()) {
			if err := p.checkGuardedProvider(ctx, pp, allReceipts, serving); err != nil {
				return nil, err
			}
		}
		steps, err := p.planProvider(ctx, pp, allReceipts, inChange)
		if err != nil {
			return nil, err
		}
		if len(steps) > 0 {
			out[pp.Ref] = steps
		}
	}
	return out, nil
}

func (p *Publisher) planRoute(ctx context.Context, changeID string, r revision.PublishRoute, rules map[string]bool, inChange map[string]*resourcev1.Route, serving map[string]*resourcev1.DnsProvider) ([]resource.Step, error) {
	if r.After.GetPublish().GetReleaseDnsMove() {
		return p.planReleaseDNSMove(ctx, changeID, r)
	}
	if err := p.checkManualCertificatePin(ctx, r, serving); err != nil {
		return nil, err
	}
	if r.After.GetPublish().GetDisableMoveDnssec() {
		want := proto.CloneOf(r.After)
		want.Publish.DisableMoveDnssec = false
		if !proto.Equal(r.Before, want) {
			return nil, errors.New("turn off DNSSEC in a separate plan while the DNS provider move is active")
		}
		t, err := p.dnssecChangeTarget(ctx, r.After.GetDomain(), r.After.GetPublish().GetProvider())
		if err != nil {
			return nil, err
		}
		ps := resource.ProviderStep{Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderDisableDNSSEC, Target: t.zone.Name, ZoneID: t.zone.ID, Name: t.zone.Name}
		return []resource.Step{step(r, resource.ActionUpdate, ps, resource.Access{Kind: resource.AccessDNSSECOff, Path: t.zone.Name, Address: t.provider, Type: t.providerKind})}, nil
	}

	var written, kept []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		if err := checkEntryRoute(ctx, tx, r); err != nil {
			return err
		}
		var err error
		if written, err = tx.CloudflareRecordsOf(ctx, r.ID); err != nil {
			return err
		}
		kept, err = tx.CloudflarePendingOf(ctx, r.ID)
		return err
	}); err != nil {
		return nil, err
	}
	var steps []resource.Step
	// A server leaving, whether the change drops it or swaps it for another,
	// may leave an address the operator manages published (Q5, B11).
	if r.Before != nil {
		released, err := p.releasedAddresses(ctx, r.ID)
		if err != nil {
			return nil, err
		}
		steps = append(steps, addressDepartureSteps(r, released)...)
	}
	if st, ok := p.certificateProofStep(ctx, r); ok {
		steps = append(steps, st)
	}
	keep := map[string]bool{} // written records this plan keeps, by ID
	beforePub := r.Before.GetPublish()
	afterPub := r.After.GetPublish()
	finishingMove := beforePub.GetMove() != nil && afterPub != nil && afterPub.GetMove() == nil && afterPub.GetProvider() == beforePub.GetMove().GetProvider()
	cancellingMove := beforePub.GetMove() != nil && afterPub != nil && afterPub.GetMove() == nil && afterPub.GetProvider() == beforePub.GetProvider()
	cleanupMode := func(provider string) string {
		switch {
		case cancellingMove && provider == beforePub.GetMove().GetProvider():
			return moveCancelDelete
		case finishingMove && provider == beforePub.GetProvider():
			return moveFinishDelete
		}
		return ""
	}
	// What a move's cleanup deletes or lets go is Dockwell's own record, so
	// its passkey says that, not a takeover (ADR 0138).
	// Each case says what undo does: nothing after Finish, the move again after
	// Cancel, the record again after a dropped server or a removal (Q2).
	accessToRemove := func(mode string, w *store.CloudflareRecord, kind, words string) []resource.Access {
		var k resource.AccessKind
		switch {
		case mode == moveFinishDelete:
			k = resource.AccessDNSMoveDelete
		case mode == moveCancelDelete:
			k = resource.AccessDNSCancelDelete
		case mode == moveDropServer:
			k = resource.AccessDNSDropDelete
		case r.After == nil && beforePub.GetMove() != nil:
			k = resource.AccessDNSRemovalDelete
		default:
			return nil
		}
		return []resource.Access{{Kind: k, Path: w.Name, Detail: words, Address: w.Provider, Type: kind}}
	}
	handOver := func(w *store.CloudflareRecord, kind, words string) resource.Access {
		return resource.Access{Kind: resource.AccessDNSHandOver, Path: w.Name, Detail: words, Address: w.Provider, Type: kind}
	}
	var srcTarget, dstTarget *target
	if afterPub != nil && afterPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT {
		var pre []resource.Step
		var kept map[string]bool
		var err error
		pre, kept, srcTarget, err = p.planWrites(ctx, r, afterPub, written, rules, inChange, serving, nil)
		if err != nil {
			return nil, err
		}
		steps = append(steps, pre...)
		for id := range kept {
			keep[id] = true
		}
		if mv := afterPub.GetMove(); mv != nil {
			leavingProxy := afterPub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && mv.GetWay() == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
			if leavingProxy {
				if err := p.checkUnproxyIPv4(ctx, r); err != nil {
					return nil, err
				}
				if beforePub.GetMove() == nil {
					if err := p.checkUnproxyCertificate(r); err != nil {
						return nil, err
					}
				}
			}
			// Dual-provider live move (ADR 0138): also plan matching fleet
			// records at the destination provider, writing live immediately for
			// servers whose source receipt is already live.
			liveSource := map[string]bool{}
			for i := range written {
				w := &written[i]
				if w.State == store.CloudflarePublished && srcTarget != nil && sameRecordScope(*w, srcTarget) {
					if w.ServerID != "" {
						liveSource[w.ServerID+"|"+w.Type] = true
					}
					liveSource["addr:"+w.Content+"|"+w.Type] = true
				}
			}
			dstPub := &resourcev1.RoutePublish{
				Provider:  mv.GetProvider(),
				Way:       mv.GetWay(),
				TakesOver: mv.GetTakesOver(),
			}
			dstSteps, dstKept, dt, err := p.planWrites(ctx, r, dstPub, written, rules, inChange, serving, liveSource)
			if err != nil {
				return nil, err
			}
			dstTarget = dt
			if leavingProxy {
				unproxied(dstSteps, strings.ToLower(r.After.GetDomain()))
			}
			steps = append(steps, dstSteps...)
			for id := range dstKept {
				keep[id] = true
			}
		}
	}
	// A record made by hand stays replaced only while the route's publish consents to
	// taking it over, by its ID: consent taken away, as by undo, gives it back (the
	// review's H1).
	for i := range written {
		w := &written[i]
		var old dnsproviders.Record
		if !keep[w.ID] || w.Replaced == "" || json.Unmarshal([]byte(w.Replaced), &old) != nil || old.ID == "" {
			continue
		}
		takesOver := afterPub.GetTakesOver()
		if dstTarget != nil && sameRecordScope(*w, dstTarget) {
			takesOver = afterPub.GetMove().GetTakesOver()
		}
		if !slices.ContainsFunc(takesOver, func(t *resourcev1.TakeOver) bool { return t.GetRecordId() == old.ID }) {
			delete(keep, w.ID)
		}
	}
	// Scope published names by (provider, zoneID, name) so backups in an old
	// provider/zone are restored there during a provider cutover instead of
	// being suppressed by a write in the destination provider (C1).
	type recordScope struct{ provider, zoneID, name string }
	published := map[recordScope]bool{}
	for id := range keep {
		if i := slices.IndexFunc(written, func(w store.CloudflareRecord) bool { return w.ID == id }); i >= 0 {
			published[recordScope{written[i].Provider, written[i].ZoneID, strings.ToLower(written[i].Name)}] = true
		}
	}
	for i := range steps {
		if ps := steps[i].Provider; ps != nil && ps.Record != nil {
			published[recordScope{ps.Provider, ps.ZoneID, strings.ToLower(ps.Name)}] = true
		}
	}
	// If finishing a move without release_previous, verify the old provider is
	// reachable before proposing delete steps so the operator gets a crisp fix
	// pointing at Finish and release old records instead of a mid-apply failure.
	if finishingMove && !afterPub.GetReleasePrevious() {
		oldProv := beforePub.GetProvider()
		hasLiveOld := slices.ContainsFunc(written, func(w store.CloudflareRecord) bool {
			return !keep[w.ID] && w.Provider == oldProv && w.State != store.CloudflareWithdrawn && w.TakenOnAt == nil
		})
		if hasLiveOld {
			if _, err := p.target(ctx, oldProv, strings.ToLower(r.After.GetDomain())); err != nil {
				problem := revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_SOURCE_UNREADABLE, Domain: r.After.GetDomain(), From: dnsprovider.DisplayName(p.providerKindOf(ctx, oldProv))}
				return nil, &revision.DNSMoveRefusal{Problem: problem, Message: fmt.Sprintf("can't read %s's DNS records for %s. Fix the connection or finish the move and release old records", problem.From, problem.Domain)}
			}
		}
	}
	// Mirror the reachability check for Cancel without release_move (D5): when
	// the destination provider cannot be reached, guide the operator to Cancel
	// and release new records instead of failing mid-apply.
	if cancellingMove && !afterPub.GetReleaseMove() {
		dstProv := beforePub.GetMove().GetProvider()
		hasLiveNew := slices.ContainsFunc(written, func(w store.CloudflareRecord) bool {
			return !keep[w.ID] && w.Provider == dstProv && w.State != store.CloudflareWithdrawn && (w.TakenOnAt == nil || w.MoveImportTTL > 0)
		})
		if hasLiveNew {
			if _, err := p.target(ctx, dstProv, strings.ToLower(r.After.GetDomain())); err != nil {
				problem := revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE, Domain: r.After.GetDomain(), To: dnsprovider.DisplayName(p.providerKindOf(ctx, dstProv)), Cancel: true}
				return nil, &revision.DNSMoveRefusal{Problem: problem, Message: fmt.Sprintf("can't read %s's DNS records for %s. Fix the connection or cancel the move and release new records", problem.To, problem.Domain)}
			}
		}
	}
	// When removing a domain (r.After == nil), check once per provider holding
	// live receipts whether that provider is unreadable so an admin can release
	// the records with a passkey instead of getting stuck unable to delete (D5).
	unreadableProv := map[string]bool{}
	if r.After == nil {
		checkedProv := map[string]bool{}
		for i := range written {
			w := &written[i]
			if keep[w.ID] || (w.State == store.CloudflareWithdrawn && w.Replaced == "") {
				continue
			}
			if w.State == store.CloudflareUnreadable {
				unreadableProv[w.Provider] = true
				checkedProv[w.Provider] = true
				continue
			}
			if checkedProv[w.Provider] {
				continue
			}
			checkedProv[w.Provider] = true
			if _, err := p.target(ctx, w.Provider, strings.ToLower(w.Name)); errors.As(err, new(Unreadable)) {
				unreadableProv[w.Provider] = true
			}
		}
	}
	// Independent restores can fail on a different provider. Try those before
	// taking off any live records. Copies at inaccessible scopes remain available
	// for manual recovery without tying later changes to that provider.
	removingScope := map[recordScope]bool{}
	for i := range written {
		w := &written[i]
		if !keep[w.ID] {
			removingScope[recordScope{w.Provider, w.ZoneID, strings.ToLower(w.Name)}] = true
		}
	}
	var ownRestores, keptRestores, ownIndependent, keptIndependent []resource.Step
	for i := range kept {
		k := &kept[i]
		sc := recordScope{k.Provider, k.ZoneID, strings.ToLower(k.Name)}
		if published[sc] {
			continue
		}
		ps := resource.ProviderStep{Provider: k.Provider, ProviderKind: recordKindOf(*k), Target: k.Zone, Name: k.Name, ZoneID: k.ZoneID}
		var releaseMode string
		switch {
		case finishingMove && afterPub.GetReleasePrevious() && k.Provider == beforePub.GetProvider():
			releaseMode = moveFinishRelease
		case cancellingMove && afterPub.GetReleaseMove() && k.Provider == beforePub.GetMove().GetProvider():
			releaseMode = moveCancelRelease
		default:
			if _, err := p.zoneOf(ctx, ps); errors.As(err, new(Unreadable)) {
				releaseMode = moveDetachBackup
			} else if err != nil {
				return nil, fmt.Errorf("can't check where to put back the record for %s. Check the DNS connection and plan again: %w", k.Name, err)
			}
		}
		var old dnsproviders.Record
		if json.Unmarshal([]byte(k.Replaced), &old) != nil {
			continue
		}
		if releaseMode != "" {
			ps.Action, ps.Mode = resource.ProviderDeleteRecord, releaseMode
			ps.Record = &resource.ProviderRecord{ID: k.ID, Type: k.Type}
			ps.Was = recordWords(old)
			ps.Routing = "Keeps the record under Integrations, with Put back"
			steps = append(steps, step(r, resource.ActionNone, ps, resource.Access{
				Kind: resource.AccessDNSKeptCopy, Path: k.Name, Detail: ps.Was, Address: k.Provider, Type: ps.ProviderKind,
			}))
			continue
		}
		ps.Action, ps.Pending, ps.To = resource.ProviderRestoreRecord, k.ID, recordWords(old)
		ps.Mode = cleanupMode(k.Provider)
		ps.Record = &resource.ProviderRecord{ID: old.ID, Type: old.Type, Name: old.Name, Content: old.Content, Proxied: old.Proxied, TTL: old.TTL, Comment: old.Comment}
		restore := step(r, resource.ActionDelete, ps)
		consent := beforePub.GetTakesOver()
		if k.Provider == beforePub.GetMove().GetProvider() {
			consent = beforePub.GetMove().GetTakesOver()
		}
		own := old.ID != "" && slices.ContainsFunc(consent, func(t *resourcev1.TakeOver) bool {
			return t.GetRecordId() == old.ID
		})
		afterDeletes := removingScope[sc] || ps.Mode != ""
		switch {
		case own && afterDeletes:
			ownRestores = append(ownRestores, restore)
		case afterDeletes:
			keptRestores = append(keptRestores, restore)
		case own:
			ownIndependent = append(ownIndependent, restore)
		default:
			keptIndependent = append(keptIndependent, restore)
		}
	}
	steps = append(steps, ownIndependent...)
	steps = append(steps, keptIndependent...)
	// What Dockwell wrote that this route doesn't publish any more comes off, after
	// the route is gone from its server, and what it replaced goes back where the route
	// writes nothing any more in that provider/zone. Deleting it keeps that backup
	// first (keepBackup), and putting it back takes it from there.
	for i := range written {
		w := &written[i]
		if keep[w.ID] {
			continue
		}
		wKind := recordKindOf(*w)
		rec := &resource.ProviderRecord{ID: w.ID, Type: w.Type, Name: w.Name, Content: w.Content, Proxied: w.Proxied, TTL: w.TTL, Comment: w.Comment}
		words := recordWords(dnsproviders.Record{Type: w.Type, Content: w.Content, Proxied: w.Proxied})
		if dnsprovider.IsGuarded(wKind) {
			steps = append(steps, step(r, resource.ActionDelete, resource.ProviderStep{Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderDeleteRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec}))
			continue
		}
		if at := cmp.Or(w.MoveImportedAt, w.TakenOnAt); at != nil {
			words += ", made in " + dnsprovider.DisplayName(wKind) + " and taken on " + at.Format("2 January")
		}
		// A domain moved to another route of the change goes on with it, as it is (the
		// review's M1). Keep its provider aligned with the receiving route in the same
		// scope (E7).
		if to := publishedElsewhere(inChange, r.ID, w.Name, ""); to != "" {
			destProv, destKind := w.Provider, wKind
			if next := inChange[to]; next != nil && next.GetPublish().GetProvider() != "" {
				destProv = next.GetPublish().GetProvider()
				destKind = p.providerKindOf(ctx, destProv)
			}
			steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
				Provider: destProv, ProviderKind: destKind, Action: resource.ProviderTakeOnRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec,
				HandOverTo: to, Routing: "It goes on with the route that publishes " + w.Name + " now, as it is",
			}))
			continue
		}
		// Finishing a verified move with release_previous: release old-provider
		// receipts without calling the unreachable old provider (requires admin
		// passkey, ADR 0138).
		if finishingMove && afterPub.GetReleasePrevious() && w.Provider == beforePub.GetProvider() {
			steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
				Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderDeleteRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec,
				Mode: moveFinishRelease, Routing: "Dockwell lets go of the old record without contacting " + dnsprovider.DisplayName(wKind),
			}, handOver(w, wKind, words)))
			continue
		}
		// Cancelling a move with release_move: release new-provider receipts
		// without calling the unreachable destination provider (requires admin
		// passkey and confirmed source delegation, D5).
		if cancellingMove && afterPub.GetReleaseMove() && w.Provider == beforePub.GetMove().GetProvider() {
			steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
				Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderDeleteRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec,
				Mode: moveCancelRelease, Routing: "Dockwell lets go of the new record without contacting " + dnsprovider.DisplayName(wKind),
			}, handOver(w, wKind, words)))
			continue
		}
		// Removing a domain whose DNS provider is unreadable: release its
		// records with admin passkey consent instead of failing mid-apply (D5).
		if (r.After == nil && unreadableProv[w.Provider]) || p.orphanedRouteReceipt(ctx, r, *w) {
			steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
				Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderDeleteRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec,
				Mode: moveReleaseRecord, Routing: "Dockwell can't reach " + dnsprovider.DisplayName(wKind) + " and lets go of the record without contacting it",
			}, handOver(w, wKind, words)))
			continue
		}
		// A name the route still serves keeps its record, let go as it is, unless this
		// undoes the change that wrote it; one taken on is let go by that undo too, as
		// it was there before (the review's H2).
		// Only what was taken on is let go. Dockwell's own record goes as before, unless
		// a rule made by hand that this lets go still sends the name through it (the
		// re-check's A-M3), so nothing of Dockwell's is left at Cloudflare for good.
		undoingIt := r.Reverts != "" && r.Reverts == w.ChangeID
		letGo := w.TakenOnAt != nil && (keepsName(r, w.Name) || undoingIt ||
			(cancellingMove && w.Provider == beforePub.GetMove().GetProvider()) ||
			(finishingMove && w.Provider == beforePub.GetProvider()))
		if !letGo && w.TakenOnAt == nil && keepsName(r, w.Name) && !undoingIt {
			hand, err := p.handRuleLetGo(ctx, r, w.Name)
			if err != nil {
				return nil, err
			}
			letGo = hand
		}
		if letGo {
			mode := letGoRule
			switch {
			case finishingMove && w.Provider == beforePub.GetProvider():
				mode = moveFinishRelease
			case cancellingMove && w.Provider == beforePub.GetMove().GetProvider():
				mode = moveCancelRelease
			}
			var access []resource.Access
			if mode == moveFinishRelease || mode == moveCancelRelease {
				access = []resource.Access{handOver(w, wKind, words)}
			}
			steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
				Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderDeleteRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec,
				Mode: mode, Routing: "Dockwell lets go of it, and it stays as it is",
			}, access...))
			continue
		}
		delMode := cleanupMode(w.Provider)
		if r.After.GetFleet() != nil && beforePub.GetMove() != nil && afterPub.GetMove() != nil && w.ServerID != "" && !slices.Contains(r.Servers, w.ServerID) {
			delMode = moveDropServer
			if w.State != store.CloudflareWithdrawn && !slices.ContainsFunc(written, func(other store.CloudflareRecord) bool {
				return keep[other.ID] && other.Provider == w.Provider && other.ZoneID == w.ZoneID &&
					other.Type == w.Type && other.State == store.CloudflarePublished
			}) {
				return nil, lastMoveRecord(w.Name, w.Type, dnsprovider.DisplayName(wKind))
			}
		}
		steps = append(steps, step(r, resource.ActionDelete, resource.ProviderStep{
			Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderDeleteRecord, Target: w.Zone, Name: w.Name, Was: words, ZoneID: w.ZoneID, Record: rec,
			Mode: delMode,
		}, accessToRemove(delMode, w, wKind, words)...))
		if w.Replaced != "" && !published[recordScope{w.Provider, w.ZoneID, strings.ToLower(w.Name)}] {
			var old dnsproviders.Record
			if json.Unmarshal([]byte(w.Replaced), &old) == nil {
				ownRestores = append(ownRestores, step(r, resource.ActionDelete, resource.ProviderStep{
					Provider: w.Provider, ProviderKind: wKind, Action: resource.ProviderRestoreRecord, Target: w.Zone, Name: w.Name, To: recordWords(old), ZoneID: w.ZoneID,
					Pending: pending(w.ID), Mode: delMode,
					Record: &resource.ProviderRecord{ID: old.ID, Type: old.Type, Name: old.Name, Content: old.Content, Proxied: old.Proxied, TTL: old.TTL, Comment: old.Comment},
				}))
			}
		}
	}
	// A fleet takeover may replace an entire address set. Its reviewed records
	// can be restored beside one another, once the managed records are gone.
	if r.Before.GetFleet() != nil {
		own := slices.Concat(ownIndependent, ownRestores)
		restores := map[recordScope][]resource.ProviderRecord{}
		if r.MoveRestorePeers != "" {
			var saved []resource.ProviderStep
			if err := json.Unmarshal([]byte(r.MoveRestorePeers), &saved); err != nil {
				return nil, err
			}
			for i := range saved {
				ps := &saved[i]
				restores[recordScope{ps.Provider, ps.ZoneID, strings.ToLower(ps.Name)}] = ps.RestorePeers
			}
		}
		for i := range own {
			ps := own[i].Provider
			scope := recordScope{ps.Provider, ps.ZoneID, strings.ToLower(ps.Name)}
			if !slices.Contains(restores[scope], *ps.Record) {
				restores[scope] = append(restores[scope], *ps.Record)
			}
		}
		// Taken-on records let go in the same scope (such as an imported entry
		// record beside a replaced conflict on Cancel) are also expected peers
		// of the restoration set so restoring their sibling succeeds.
		for i := range steps {
			ps := steps[i].Provider
			if ps == nil || ps.Record == nil || ps.Action != resource.ProviderDeleteRecord ||
				(ps.Mode != letGoRule && ps.Mode != moveCancelRelease && ps.Mode != moveFinishRelease) {
				continue
			}
			scope := recordScope{ps.Provider, ps.ZoneID, strings.ToLower(ps.Name)}
			if len(restores[scope]) > 0 && !slices.Contains(restores[scope], *ps.Record) {
				restores[scope] = append(restores[scope], *ps.Record)
			}
		}
		for i := range own {
			ps := own[i].Provider
			ps.RestorePeers = restores[recordScope{ps.Provider, ps.ZoneID, strings.ToLower(ps.Name)}]
		}
	}
	steps = append(steps, ownRestores...)
	steps = append(steps, keptRestores...)
	removal, err := p.planRuleRemoval(ctx, r, inChange)
	if err != nil {
		return nil, err
	}
	return append(steps, removal...), nil
}

// checkScopeRule enforces the unified DNS scope rule across every route in a
// change before destination write planning runs (E2, E3, E5, #1156, ADR 0138):
// a plan may not directly overwrite a domain's (providerKind, zoneID) scope
// while receipts exist in another scope, nor split one domain across two
// unrelated scopes in the same change. Live fleet domain moves use staged
// dual-publishing through RoutePublish.move, verified against public NS
// delegation and destination authoritative nameservers before Cancel or Finish.
func (p *Publisher) checkScopeRule(ctx context.Context, routes []revision.PublishRoute, receiptsByName map[string][]store.CloudflareRecord, serving map[string]*resourcev1.DnsProvider, certs []revision.PublishCertificate) error {
	if err := p.checkBatchScopeRules(ctx, routes, serving, certs); err != nil {
		return err
	}
	type plannedScope struct {
		provider string
		kind     string
		zoneID   string
		saved    dnsproviders.Saved
	}
	planned := map[string]plannedScope{}
	for i := range routes {
		r := routes[i]
		pub := r.After.GetPublish()
		beforePub := r.Before.GetPublish()
		if pub == nil || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			continue
		}
		name := strings.ToLower(r.After.GetDomain())
		existing := receiptsByName[name]
		project := r.Project
		resolveProject := func() error {
			if project != "" {
				return nil
			}
			var err error
			project, err = p.ProjectOf(ctx, r.Environment)
			return err
		}

		// Case 1: Active or starting staged move (RoutePublish.move set, ADR 0138).
		if mv := pub.GetMove(); mv != nil {
			if err := resolveProject(); err != nil {
				return err
			}
			if err := p.checkCloudEntryForMove(ctx, name, pub.GetProvider(), p.providerKindOf(ctx, pub.GetProvider()), mv.GetProvider(), p.providerKindOf(ctx, mv.GetProvider()), mv.GetWay()); err != nil {
				return err
			}
			srcTarget, err := p.resolveProviderTarget(ctx, project, name, pub.GetProvider(), serving)
			if err != nil {
				if beforePub.GetMove() != nil {
					return dnsReleaseAdvice(err)
				}
				return err
			}
			dstTarget, err := p.resolveProviderTarget(ctx, project, name, mv.GetProvider(), serving)
			if err != nil {
				if beforePub.GetMove() != nil {
					return dnsReleaseAdvice(err)
				}
				return err
			}
			if err := validateMoveDestination(r.After.GetDomain(), srcTarget, dstTarget, mv.GetWay()); err != nil {
				return err
			}
			if beforePub.GetMove() == nil {
				// Starting a move: existing receipts must live in srcTarget alone
				// (refuses e.g. undoing a Finish revision where receipts already
				// live in the destination).
				for j := range existing {
					w := existing[j]
					if !sameRecordScope(w, srcTarget) {
						return providerMoveRefusal(r.After.GetDomain(), w.Provider, recordKindOf(w), srcTarget.provider, srcTarget.providerKind, true, false)
					}
				}
			} else {
				// Editing a fleet route while a move is already in progress: keep
				// the same source and destination scopes and reject any third scope.
				if beforePub.GetProvider() != pub.GetProvider() || beforePub.GetMove().GetProvider() != mv.GetProvider() {
					return fmt.Errorf("%s already has a DNS provider move in progress from %s to %s. Finish or cancel that move before choosing another provider",
						r.After.GetDomain(), beforePub.GetProvider(), beforePub.GetMove().GetProvider())
				}
				for j := range existing {
					w := existing[j]
					if !sameRecordScope(w, srcTarget) && !sameRecordScope(w, dstTarget) {
						return providerMoveRefusal(r.After.GetDomain(), w.Provider, recordKindOf(w), dstTarget.provider, dstTarget.providerKind, true, false)
					}
				}
			}
			continue
		}

		// Case 2: Ending an active move (Cancel or Finish, ADR 0138).
		if beforeMove := beforePub.GetMove(); beforeMove != nil {
			if err := resolveProject(); err != nil {
				return err
			}
			afterTarget, err := p.resolveProviderTarget(ctx, project, name, pub.GetProvider(), serving)
			if err != nil {
				return dnsReleaseAdvice(err)
			}
			switch pub.GetProvider() {
			case beforePub.GetProvider():
				// Cancel move: validate scope and run the exact same fresh
				// source-delegation check used at apply time, falling back to
				// persisted move metadata when the destination API is unreadable (D2, D5).
				dstProv := beforeMove.GetProvider()
				var dstTarget *target
				if !pub.GetReleaseMove() {
					dstTarget, _ = p.resolveProviderTarget(ctx, project, name, dstProv, serving)
				}
				for j := range existing {
					w := existing[j]
					inDst := (dstTarget != nil && sameRecordScope(w, dstTarget)) || (dstTarget == nil && w.Provider == dstProv)
					if !sameRecordScope(w, afterTarget) && !inDst {
						return providerMoveRefusal(r.After.GetDomain(), w.Provider, recordKindOf(w), afterTarget.provider, afterTarget.providerKind, r.After.GetFleet() != nil, false)
					}
				}
				if err := p.verifyMoveBeforeCancel(ctx, r, serving); err != nil {
					return err
				}
			case beforeMove.GetProvider():
				// Finish move: every existing receipt must belong to the
				// destination or old source provider, and live delegation,
				// authoritative nameservers, and (for non-release) D1's quiet
				// period must verify right now.
				oldProv := beforePub.GetProvider()
				for j := range existing {
					w := existing[j]
					if !sameRecordScope(w, afterTarget) && w.Provider != oldProv {
						return providerMoveRefusal(r.After.GetDomain(), w.Provider, recordKindOf(w), afterTarget.provider, afterTarget.providerKind, r.After.GetFleet() != nil, false)
					}
				}
				servers := slices.Clone(r.Servers)
				if len(servers) == 0 && r.Server != "" {
					servers = []string{r.Server}
				}
				if err := p.verifyMoveReady(ctx, r.After.GetDomain(), servers, oldProv, afterTarget.provider, beforePub.GetWay(), pub.GetWay(), existing, serving, pub.GetReleasePrevious()); err != nil {
					return err
				}
			default:
				return providerMoveRefusal(r.After.GetDomain(), beforePub.GetProvider(), p.providerKindOf(ctx, beforePub.GetProvider()), afterTarget.provider, afterTarget.providerKind, r.After.GetFleet() != nil, false)
			}
			continue
		}

		// Case 3: Ordinary non-move route edit (ADR 0136 unified scope rule).
		existing = slices.DeleteFunc(slices.Clone(existing), func(w store.CloudflareRecord) bool {
			return p.orphanedRouteReceipt(ctx, r, w)
		})
		prev, hasPrev := planned[name]
		if len(existing) == 0 && !hasPrev {
			// Remember this route's provider without making any network call
			// (so routes outside project reach never contact the provider);
			// zone IDs are resolved lazily only if another route in the same
			// change also publishes this domain.
			provider := pub.GetProvider()
			if saved, err := p.Providers.Named(ctx, provider); err == nil {
				spec := saved.Spec
				if edited, ok := serving[provider]; ok {
					spec = edited
				}
				saved.Spec = spec
				planned[name] = plannedScope{provider: provider, kind: spec.GetProvider(), saved: saved}
			}
			continue
		}
		if err := resolveProject(); err != nil {
			return err
		}
		provider := pub.GetProvider()
		saved, err := p.Providers.Named(ctx, provider)
		if err != nil {
			return Unreadable{fmt.Errorf("%s names the DNS provider %s, which isn't connected", name, provider)}
		}
		spec := saved.Spec
		if edited, ok := serving[provider]; ok {
			spec = edited
		}
		if !dnsprovider.Serves(spec, project) {
			return outsideProject(provider, name)
		}
		destKind := spec.GetProvider()
		isFleet := r.After.GetFleet() != nil && r.Before.GetFleet() != nil
		beforeWay := beforePub.GetWay()
		isTunnel := beforeWay == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL || beforeWay == resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL
		// Refuse cross-kind moves before destination zone or write-mode checks (E5).
		for j := range existing {
			w := existing[j]
			wKind := recordKindOf(w)
			if wKind != destKind {
				return providerMoveRefusal(r.After.GetDomain(), w.Provider, wKind, provider, destKind, isFleet, isTunnel || w.Type == "CNAME")
			}
		}
		if hasPrev && prev.kind != destKind {
			return providerMoveRefusal(r.After.GetDomain(), prev.provider, prev.kind, provider, destKind, isFleet, isTunnel)
		}
		if len(existing) == 0 && hasPrev && prev.provider == provider {
			continue
		}
		saved.Spec = spec
		t, err := p.targetFrom(ctx, saved, name)
		if err != nil {
			return err
		}
		for j := range existing {
			w := existing[j]
			if !sameRecordScope(w, t) {
				return providerMoveRefusal(r.After.GetDomain(), w.Provider, recordKindOf(w), t.provider, t.providerKind, isFleet, isTunnel || w.Type == "CNAME")
			}
		}
		if hasPrev && prev.provider != t.provider {
			if prev.zoneID == "" {
				if pt, perr := p.targetFrom(ctx, prev.saved, name); perr == nil {
					prev.zoneID = pt.zone.ID
				}
			}
			if prev.zoneID != "" && t.zone.ID != "" && prev.zoneID != t.zone.ID {
				return providerMoveRefusal(r.After.GetDomain(), prev.provider, prev.kind, t.provider, t.providerKind, isFleet, isTunnel)
			}
		}
		planned[name] = plannedScope{provider: t.provider, kind: t.providerKind, zoneID: t.zone.ID, saved: saved}
	}
	return nil
}

func dnsReleaseAdvice(err error) error {
	return fmt.Errorf("%w. An install admin can choose Release DNS management in Traffic path", err)
}

func providerMoveRefusal(domain, fromProvider, fromKind, toProvider, toKind string, isFleet, isTunnel bool) error {
	fromName := dnsprovider.DisplayName(fromKind)
	toName := dnsprovider.DisplayName(toKind)
	if err := GuardedMoveRefusal(domain, fromKind, toKind, false); err != nil {
		return err
	}
	if fromName == toName {
		if fromProvider != toProvider {
			fromName = fmt.Sprintf("%s (%s)", fromName, fromProvider)
			toName = fmt.Sprintf("%s (%s)", toName, toProvider)
		} else {
			// Same connection name resolving to a different zone ID (F3):
			// never produce the self-contradictory "at Hetzner. Moving them to Hetzner".
			return &revision.LiveProviderMoveError{
				Domain:       domain,
				FromProvider: fromProvider,
				FromKind:     fromKind,
				ToProvider:   toProvider,
				ToKind:       toKind,
				IsFleet:      isFleet,
				SubReason:    "same_connection_different_zone",
				Message: fmt.Sprintf(
					"%s already has DNS records in another zone at %s (%s). Moving them to a different zone could leave the name with no answer, so Dockwell doesn't move a domain between DNS zones yet",
					domain, fromName, fromProvider,
				),
			}
		}
	}
	if isTunnel {
		return &revision.LiveProviderMoveError{
			Domain:       domain,
			FromProvider: fromProvider,
			FromKind:     fromKind,
			ToProvider:   toProvider,
			ToKind:       toKind,
			IsFleet:      isFleet,
			SubReason:    "tunnel_way",
			Message: fmt.Sprintf(
				"%s already has DNS records at %s through a tunnel. Publish it through Cloudflare's proxy or the server's own HTTPS first, then move it to %s from Traffic path",
				domain, fromName, toName,
			),
		}
	}
	// A domain served from one server moves the same way (ADR 0138, section 8, part b).
	msg := fmt.Sprintf(
		"%s already has DNS records at %s. Open Traffic path to move it to %s following public DNS delegation instead of replacing its provider directly",
		domain, fromName, toName,
	)
	return &revision.LiveProviderMoveError{
		Domain:       domain,
		FromProvider: fromProvider,
		FromKind:     fromKind,
		ToProvider:   toProvider,
		ToKind:       toKind,
		IsFleet:      isFleet,
		Message:      msg,
	}
}

func outsideProject(provider, name string) error {
	return fmt.Errorf("the DNS provider %s doesn't serve this route's project, so %s can't be published through it. Ask an admin to add the project to the provider", provider, name)
}

// planWrites plans what a route publishes: its records, and its tunnel's rule.
// When liveSource is non-nil, pub is the destination of a live DNS provider move
// (ADR 0138) and servers already live at the source write immediately at the
// destination instead of waiting held.
func (p *Publisher) planWrites(ctx context.Context, r revision.PublishRoute, pub *resourcev1.RoutePublish, written []store.CloudflareRecord, rules map[string]bool, inChange map[string]*resourcev1.Route, serving map[string]*resourcev1.DnsProvider, liveSource map[string]bool) ([]resource.Step, map[string]bool, *target, error) {
	name := strings.ToLower(r.After.GetDomain())
	project := r.Project
	if project == "" {
		var err error
		if project, err = p.ProjectOf(ctx, r.Environment); err != nil {
			return nil, nil, nil, err
		}
	}
	provider := pub.GetProvider()
	saved, err := p.Providers.Named(ctx, provider)
	if err != nil {
		return nil, nil, nil, Unreadable{fmt.Errorf("%s names the DNS provider %s, which isn't connected", name, provider)}
	}
	// The change's proposed reach takes precedence over what is saved (ADR 0104).
	spec := saved.Spec
	if edited, ok := serving[provider]; ok {
		spec = edited
	}
	if !dnsprovider.Serves(spec, project) {
		return nil, nil, nil, outsideProject(provider, name)
	}
	saved.Spec = spec
	t, err := p.targetFrom(ctx, saved, name)
	if err != nil {
		return nil, nil, nil, err
	}
	way := pub.GetWay()
	if t.zone.ReadOnly {
		return nil, nil, nil, fmt.Errorf("%s is a secondary zone at %s, so Dockwell can't write records there. Switch it to primary at %s or pick another zone", t.zone.Name, t.displayName, t.displayName)
	}
	if way == resourcev1.RouteWay_ROUTE_WAY_PROXY && t.proxy == nil {
		return nil, nil, nil, fmt.Errorf("%s doesn't proxy traffic. Publish %s with the server's own HTTPS or something else in front", t.displayName, name)
	}
	if (way == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL || way == resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL) && t.tunnels == nil {
		return nil, nil, nil, fmt.Errorf("%s doesn't run tunnels. Publish %s with the server's own HTTPS or something else in front", t.displayName, name)
	}
	if t.proxy != nil && pastCertificate(t.zone.Name, name) && way != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS {
		return nil, nil, nil, fmt.Errorf("%s is past Cloudflare's free certificate, which covers one level below %s. Pick a name one level down, such as %s", name, t.zone.Name,
			strings.ReplaceAll(strings.TrimSuffix(name, "."+t.zone.Name), ".", "-")+"."+t.zone.Name)
	}
	if r.After.GetFleet() != nil {
		switch way {
		case resourcev1.RouteWay_ROUTE_WAY_PROXY, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS:
			steps, keep, err := p.planFleetWrites(ctx, r, pub, t, written, name, way, liveSource)
			return steps, keep, t, err
		case resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL:
			return nil, nil, nil, fmt.Errorf("%s is served from every server, and a tunnel reaches one of them. Publish it through Cloudflare's proxy or the servers' own HTTPS, or serve it from one server", name)
		case resourcev1.RouteWay_ROUTE_WAY_FRONT, resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED:
		}
	}
	facts, err := p.Server(ctx, r.Server)
	if err != nil {
		return nil, nil, nil, err
	}
	comment := p.Comment(r.ID)
	want, err := desired(name, pub.GetTunnel(), way, facts, comment)
	if err != nil {
		if t.tunnels == nil {
			return nil, nil, nil, fmt.Errorf("%s has no public address, so a record can't point at it. Give the server a public address or put something else in front of %s", facts.Name, name)
		}
		return nil, nil, nil, err
	}
	var steps []resource.Step
	if way == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL {
		rule, err := p.planRule(ctx, r, t, pub.GetTunnel(), name, facts, rules)
		if err != nil {
			return nil, nil, nil, err
		}
		steps = append(steps, rule...)
	}
	if t.guarded != nil {
		planned, kept, err := p.planGuarded(ctx, r, t, written, want, nil)
		return planned, kept, t, err
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, name)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, name, err)
	}
	keep := map[string]bool{}
	ours := func(id string) *store.CloudflareRecord {
		i := slices.IndexFunc(written, func(w store.CloudflareRecord) bool {
			return w.ID == id && sameRecordScope(w, t)
		})
		if i < 0 {
			return nil
		}
		return &written[i]
	}
	consented := func(id string) bool {
		return slices.ContainsFunc(pub.GetTakesOver(), func(t *resourcev1.TakeOver) bool { return t.GetRecordId() == id })
	}
	if liveSource == nil {
		var reconnectSteps []resource.Step
		var reconnectKeep map[string]bool
		there, want, reconnectSteps, reconnectKeep, err = p.planReleasedTakeBack(ctx, r, t, name, false, there, want, func(string) string { return r.Server }, ours, consented)
		if err != nil {
			return nil, nil, nil, err
		}
		steps = append(steps, reconnectSteps...)
		for id := range reconnectKeep {
			keep[id] = true
		}
	}
	var adoptByWant map[int]dnsproviders.Record
	var blocking []dnsproviders.Record
	if liveSource != nil {
		// Destination writes for a single-server live DNS provider move use the
		// same matching take-on and structured conflict takeover flow as fleet
		// moves while keeping the generic loop for Dockwell's own records and
		// same-comment crash/release recovery (ADR 0138, B3, C1, C2).
		adoptByWant, blocking, err = planMoveDestinationChecks(t, name, func(c string) bool { return c == comment }, want, there, ours, consented)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	beforeMove := r.Before.GetPublish().GetMove()
	retain := beforeMove != nil && r.After.GetPublish().GetMove() == nil && t.provider == beforeMove.GetProvider()
	for i, d := range want {
		base := resource.ProviderStep{
			Provider: t.provider, ProviderKind: t.providerKind, Target: t.zone.Name, Name: name, To: p.writesWords(ctx, t, d), ZoneID: t.zone.ID,
			Record: &resource.ProviderRecord{Type: d.Type, Name: d.Name, Content: d.Content, Proxied: d.Proxied, TTL: d.TTL, Comment: d.Comment, Server: r.Server},
		}
		if retain {
			if idx := slices.IndexFunc(written, func(w store.CloudflareRecord) bool {
				return w.TakenOnAt != nil && sameRecordScope(w, t) && matchesImportValue(w, d) &&
					slices.ContainsFunc(there, func(x dnsproviders.Record) bool { return matchesImportValue(w, x) })
			}); idx >= 0 {
				w := &written[idx]
				keep[w.ID] = true
				steps = append(steps, retainMoveStep(r, base, w.ID, recordWords(d)))
				continue
			}
		}
		// Ours, as wanted: nothing to write at the provider. If the route
		// switched to an equivalent connection in the same scope, reassign
		// the receipt in place (E7).
		if idx := slices.IndexFunc(there, func(x dnsproviders.Record) bool {
			return ours(x.ID) != nil && x.Type == d.Type && sameCanonicalValue(d.Type, x.Content, d.Content) && x.Proxied == d.Proxied
		}); idx >= 0 {
			x := there[idx]
			keep[x.ID] = true
			if w := ours(x.ID); w != nil && retain && w.TakenOnAt != nil {
				steps = append(steps, retainMoveStep(r, base, x.ID, recordWords(x)))
				continue
			}
			if w := ours(x.ID); w != nil && w.Provider != t.provider {
				steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
					Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderTakeOnRecord, Target: t.zone.Name, Name: name,
					Was: recordWords(x), ZoneID: t.zone.ID,
					Record:     &resource.ProviderRecord{ID: w.ID, Type: w.Type, Name: w.Name, Content: w.Content, Proxied: w.Proxied, TTL: w.TTL, Comment: w.Comment, Server: r.Server},
					HandOverTo: r.ID, Routing: "Reassigned to " + t.provider + " in the same zone",
				}))
			}
			continue
		}
		if x, ok := adoptByWant[i]; ok {
			base.Action, base.Was = resource.ProviderTakeOnRecord, recordWords(x)
			base.Record.ID = x.ID
			base.Record.TTL = x.TTL
			base.Record.Comment = x.Comment
			base.Mode = moveTakeOn
			base.ImportTTL = x.TTL
			base.Routing = "Takes on this matching record without replacing its address"
			steps = append(steps, step(r, resource.ActionCreate, base, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: base.Was, Type: t.providerKind}))
			continue
		}
		var conflict *dnsproviders.Record
		for j := range there {
			x := there[j]
			if !addressLike(x.Type) || x.Type != d.Type && x.Type != "CNAME" && d.Type != "CNAME" {
				continue
			}
			if liveSource != nil && ours(x.ID) == nil && x.Comment != comment {
				// Foreign records at a move destination are already classified into
				// adoptByWant and blocking above; don't let one shadow Dockwell's
				// own record during a mid-move update.
				continue
			}
			if retain && slices.ContainsFunc(written, func(w store.CloudflareRecord) bool {
				return w.TakenOnAt != nil && sameRecordScope(w, t) && matchesImportValue(w, x)
			}) {
				continue
			}
			conflict = &x
			break
		}
		if liveSource != nil && conflict == nil && len(blocking) > 0 {
			x := blocking[0]
			blocking = blocking[1:]
			base.Action, base.Was = resource.ProviderReplaceRecord, recordWords(x)+", made in "+t.displayName
			base.Record.ID = x.ID
			base.ImportTTL = x.TTL
			base.Mode = moveWriteLive
			steps = append(steps, step(r, resource.ActionUpdate, base, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: recordWords(x), Type: t.providerKind}))
			continue
		}
		// Dockwell's own record of a route this change moves the name from goes on with
		// this one, as it is: the other route's step hands it over (the review's M1).
		if conflict != nil && p.handedOver(ctx, conflict.ID, r.ID, name, inChange) {
			if conflict.Type != d.Type || !sameCanonicalValue(d.Type, conflict.Content, d.Content) || conflict.Proxied != d.Proxied {
				return nil, nil, nil, fmt.Errorf("%s moves to this route in this change, published another way. Move it as it is, then change how it's published in another change", name)
			}
			continue
		}
		switch {
		case conflict == nil || conflict.Comment == comment && conflict.Type == d.Type && sameCanonicalValue(d.Type, conflict.Content, d.Content) && conflict.Proxied == d.Proxied:
			// Free, or written for this route by a step a crash cut short (or a
			// released destination record kept with our comment), which writing
			// finds, keeps and records a receipt for. A record of Dockwell's of
			// this type that's gone from there is written again, so it isn't
			// removed as well.
			base.Action = resource.ProviderCreateRecord
			if liveSource != nil {
				base.Mode = moveWriteLive
			}
			steps = append(steps, step(r, resource.ActionCreate, base))
			// A row of this type in the same provider/zone, or of any type whose record
			// is gone, as a replace across types cut short leaves it, is what the write
			// stands for: kept, so what it replaced is carried on, never put back beside
			// it (the re-check's H1a; provider-scoped per H5, Cloudflare zone-ID parity per C5).
			for j := range written {
				if !sameRecordScope(written[j], t) {
					continue
				}
				gone := !slices.ContainsFunc(there, func(x dnsproviders.Record) bool { return x.ID == written[j].ID })
				if written[j].Name == name && (written[j].Type == d.Type || gone) {
					keep[written[j].ID] = true
				}
			}
		case ours(conflict.ID) != nil || conflict.Comment == comment:
			// Ours, written another way, as when the way in or server changed:
			// replaced in place, and what it replaced carried on, not put back.
			base.Action, base.Was = resource.ProviderReplaceRecord, recordWords(*conflict)
			base.Record.ID = conflict.ID
			if liveSource != nil {
				base.Mode = moveWriteLive
			}
			keep[conflict.ID] = true
			steps = append(steps, step(r, resource.ActionUpdate, base))
		case conflict.Type == d.Type && sameCanonicalValue(d.Type, conflict.Content, d.Content) && conflict.Proxied == d.Proxied:
			// Made by hand, and pointing where Dockwell would: taken on, writing
			// nothing, with consent.
			if !consented(conflict.ID) {
				if retain {
					return nil, nil, nil, changedMoveRecord(name, t.displayName)
				}
				return nil, nil, nil, fmt.Errorf("%s has a record at %s made by hand that points here already. An admin can take it on, so Dockwell manages it", name, t.displayName)
			}
			base.Action, base.Was = resource.ProviderTakeOnRecord, recordWords(*conflict)
			base.Record.ID = conflict.ID
			steps = append(steps, step(r, resource.ActionCreate, base, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: recordWords(*conflict), Type: t.providerKind}))
		default:
			if !consented(conflict.ID) {
				if retain {
					return nil, nil, nil, changedMoveRecord(name, t.displayName)
				}
				return nil, nil, nil, fmt.Errorf("%s is taken at %s by a record Dockwell didn't make. An admin can replace it, or pick another name", name, t.displayName)
			}
			base.Action, base.Was = resource.ProviderReplaceRecord, recordWords(*conflict)+", made in "+t.displayName
			base.Record.ID = conflict.ID
			steps = append(steps, step(r, resource.ActionUpdate, base, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: recordWords(*conflict), Type: t.providerKind}))
		}
	}
	for _, x := range blocking {
		words := recordWords(x) + ", made in " + t.displayName
		steps = append(steps, step(r, resource.ActionDelete, resource.ProviderStep{
			Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderDeleteRecord, Target: t.zone.Name, Name: name,
			Was: words, ZoneID: t.zone.ID, Mode: moveRemoveConflict, ImportTTL: x.TTL,
			Record: &resource.ProviderRecord{ID: x.ID, Type: x.Type, Name: x.Name, Content: x.Content, Proxied: x.Proxied, TTL: x.TTL, Comment: x.Comment},
		}, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: recordWords(x), Type: t.providerKind}))
	}
	return steps, keep, t, nil
}

// planReleasedTakeBack matches records at t that this route previously handed
// to the operator on Release DNS management. When reconnecting to a managed
// provider, matching records are taken back via a reviewed DNS_TAKE_BACK step;
// otherwise released records stay the operator's and are omitted from want (ADR
// 0138, B11).
func (p *Publisher) planReleasedTakeBack(
	ctx context.Context,
	r revision.PublishRoute,
	t *target,
	name string,
	fleet bool,
	there []dnsproviders.Record,
	want []dnsproviders.Record,
	serverOf func(content string) string,
	ours func(id string) *store.CloudflareRecord,
	consented func(id string) bool,
) ([]dnsproviders.Record, []dnsproviders.Record, []resource.Step, map[string]bool, error) {
	released, err := p.releasedAddresses(ctx, r.ID)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if len(released) == 0 {
		return there, want, nil, nil, nil
	}
	reconnecting := certificate.RoutePublisher(r.Before) == ""
	keep := map[string]bool{}
	var steps []resource.Step
	there = slices.DeleteFunc(there, func(x dnsproviders.Record) bool {
		if consented(x.ID) || ours(x.ID) != nil {
			return false
		}
		match := slices.ContainsFunc(released, func(m store.ReleasedDNSRecord) bool {
			return m.Provider == t.provider && m.ZoneID == t.zone.ID && strings.EqualFold(m.Name, name) &&
				m.Type == x.Type && m.Proxied == x.Proxied && sameCanonicalValue(m.Type, m.Address, x.Content)
		})
		if !match {
			return false
		}
		i := slices.IndexFunc(want, func(d dnsproviders.Record) bool {
			return d.Type == x.Type && d.Proxied == x.Proxied && sameCanonicalValue(d.Type, d.Content, x.Content)
		})
		if i >= 0 && reconnecting {
			d := want[i]
			ttl := x.TTL
			if fleet {
				ttl = d.TTL
			}
			keep[x.ID] = true
			steps = append(steps, step(r, resource.ActionCreate, resource.ProviderStep{
				Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderTakeOnRecord, Mode: moveReconnect,
				Target: t.zone.Name, Name: name, ZoneID: t.zone.ID, Was: recordWords(x),
				Record:  &resource.ProviderRecord{ID: x.ID, Type: x.Type, Name: x.Name, Content: x.Content, Proxied: x.Proxied, TTL: ttl, Comment: x.Comment, Server: serverOf(d.Content)},
				Routing: "Takes back the record handed to you when DNS management was released, so Dockwell keeps it current again",
			}, resource.Access{Kind: resource.AccessDNSTakeBack, Path: name, Detail: recordWords(x), Address: t.provider, Type: t.providerKind}))
		}
		if i >= 0 {
			want = slices.Delete(want, i, i+1)
		}
		return true
	})
	return there, want, steps, keep, nil
}

// planMoveDestinationChecks classifies pre-existing address records at a live
// DNS move's destination into matching records to take on (adoptByWant) and
// non-matching records (blocking). Any unconsented non-matching records fail
// with a structured MoveDestinationConflictError (ADR 0138, D4, B3).
func planMoveDestinationChecks(
	t *target,
	name string,
	ownComment func(string) bool,
	want, there []dnsproviders.Record,
	ours func(id string) *store.CloudflareRecord,
	consented func(id string) bool,
) (map[int]dnsproviders.Record, []dnsproviders.Record, error) {
	adoptByWant := map[int]dnsproviders.Record{}
	var blocking []dnsproviders.Record
	usedWant := map[int]bool{}
	for _, x := range there {
		if !addressLike(x.Type) || ours(x.ID) != nil || ownComment(x.Comment) {
			continue
		}
		matchedIdx := -1
		for i, d := range want {
			if usedWant[i] {
				continue
			}
			if x.Type == d.Type && sameCanonicalValue(d.Type, x.Content, d.Content) && x.Proxied == d.Proxied {
				// Make sure we don't already own another record for this exact server/type.
				alreadyOwned := slices.ContainsFunc(there, func(y dnsproviders.Record) bool {
					return (ours(y.ID) != nil || ownComment(y.Comment)) && y.Type == d.Type && sameCanonicalValue(d.Type, y.Content, d.Content) && y.Proxied == d.Proxied
				})
				if !alreadyOwned {
					matchedIdx = i
					break
				}
			}
		}
		if matchedIdx >= 0 {
			usedWant[matchedIdx] = true
			adoptByWant[matchedIdx] = x
		} else {
			blocking = append(blocking, x)
		}
	}
	var unconsented []revision.MoveConflictRecord
	var unconsentedWords []string
	for _, x := range blocking {
		if !consented(x.ID) {
			unconsented = append(unconsented, revision.MoveConflictRecord{
				ID: x.ID, Type: x.Type, Content: x.Content, Proxied: x.Proxied,
			})
			unconsentedWords = append(unconsentedWords, recordWords(x))
		}
	}
	if len(unconsented) > 0 {
		return nil, nil, &revision.MoveDestinationConflictError{
			Domain:     name,
			ToProvider: t.provider,
			ToKind:     t.providerKind,
			Records:    unconsented,
			Message: fmt.Sprintf(
				"%s already has conflicting DNS records at %s (%s). Starting the move without replacing them would serve the wrong address when delegation switches. An admin can take over and replace them, or remove them at %s first",
				name, t.displayName, strings.Join(unconsentedWords, ", "), t.displayName,
			),
		}
	}
	return adoptByWant, blocking, nil
}

// FleetTTL is the TTL of a fleet route's records, so a client finds a server that
// left within a minute (ADR 0120). A proxied record's is Cloudflare's own.
const FleetTTL = 60

// planFleetWrites plans a fleet route's records: an A or AAAA record of each
// server it runs on, at its public address, with a 60 s TTL (ADR 0120). What's
// there of Dockwell's already stays, a record of a server taken out while it's
// unhealthy is fleet ingress's to put back, and one of a server the route leaves
// comes off as planRoute takes off what isn't kept.
func (p *Publisher) planFleetWrites(ctx context.Context, r revision.PublishRoute, pub *resourcev1.RoutePublish, t *target, written []store.CloudflareRecord, name string, way resourcev1.RouteWay, liveSource map[string]bool) ([]resource.Step, map[string]bool, error) {
	comment := p.Comment(r.ID)
	servers := slices.Clone(r.Servers)
	if len(servers) == 0 && r.Server != "" {
		servers = []string{r.Server}
	}
	entry, rawOwnsV4, rawOwnsV6, err := p.cloudEntryOwnsDNS(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	if t.guarded != nil && !r.RemovesEntry && (rawOwnsV4 || rawOwnsV6) {
		return nil, nil, guardedCloudRefusal(t.providerKind, name)
	}
	// Limit entry-aware DNS planning to DNS provider move transitions (E2).
	// On DNS-neutral edits (such as port changes) or server removals, preserve
	// existing receipts for every family where CloudEntryOwnsDNS is true (ready,
	// switching, committed removal before its DNS step, or partial fallback) so
	// no plan ever deletes an entry-owned record while the record keeper won't
	// restore direct records (E1). On ServerRemoval, every direct receipt of a
	// server that left is dropped so no live direct record stays unmanaged (V1).
	entryMovePlan := !r.RemovesEntry && !r.ServerRemoval && (liveSource != nil || isEntryMoveTransition(r)) && !isEntryNeutralEdit(r)
	scopeFellBack := func(typ string) bool {
		hasEntryReceipt := false
		hasPublishedDirect := false
		for i := range written {
			w := &written[i]
			if !sameRecordScope(*w, t) || w.Type != typ {
				continue
			}
			if isCloudEntryRecord(*w) {
				hasEntryReceipt = true
			} else if w.State == store.CloudflarePublished {
				hasPublishedDirect = true
			}
		}
		return !hasEntryReceipt && hasPublishedDirect
	}
	preserveV4 := !r.RemovesEntry && rawOwnsV4 && !entryMovePlan
	preserveV6 := !r.RemovesEntry && rawOwnsV6 && !entryMovePlan
	entryOwnsV4 := !r.RemovesEntry && rawOwnsV4 && entryMovePlan && !scopeFellBack("A")
	entryOwnsV6 := !r.RemovesEntry && rawOwnsV6 && entryMovePlan && !scopeFellBack("AAAA")
	var entryComment string
	if !r.RemovesEntry && (rawOwnsV4 || rawOwnsV6) && entry.Marker != "" {
		entryComment = entryRecordComment(entry)
	}
	var want, heldFallback []dnsproviders.Record
	if entryOwnsV4 {
		want = append(want, dnsproviders.Record{Type: "A", Name: name, Content: entry.IPv4, TTL: FleetTTL, Comment: entryComment})
	}
	if entryOwnsV6 {
		want = append(want, dnsproviders.Record{Type: "AAAA", Name: name, Content: entry.IPv6, TTL: FleetTTL, Comment: entryComment})
	}
	ofServer := map[string]string{} // a record's server, by its content
	nameOf := map[string]string{}   // a server's name, by its ID
	for _, server := range servers {
		facts, err := p.Server(ctx, server)
		if err != nil {
			return nil, nil, err
		}
		recs, err := desired(name, "", way, facts, comment)
		if err != nil {
			return nil, nil, fmt.Errorf("%s has no public address, so no record of %s can point at it. Leave it out of the servers that serve %s", facts.Name, name, name)
		}
		for _, d := range recs {
			if !d.Proxied {
				d.TTL = FleetTTL
			}
			if (d.Type == "A" && preserveV4) || (d.Type == "AAAA" && preserveV6) {
				continue
			}
			if (d.Type == "A" && entryOwnsV4) || (d.Type == "AAAA" && entryOwnsV6) {
				if !slices.ContainsFunc(heldFallback, func(x dnsproviders.Record) bool { return x.Type == d.Type && x.Content == d.Content }) {
					heldFallback = append(heldFallback, d)
					ofServer[d.Content], nameOf[server] = server, facts.Name
				}
				continue
			}
			if !slices.ContainsFunc(want, func(x dnsproviders.Record) bool { return x.Type == d.Type && x.Content == d.Content }) {
				want = append(want, d)
				ofServer[d.Content], nameOf[server] = server, facts.Name
			}
		}
	}
	if t.guarded != nil {
		return p.planGuarded(ctx, r, t, written, want, ofServer)
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, name)
	if err != nil {
		return nil, nil, fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, name, err)
	}
	ours := func(id string) *store.CloudflareRecord {
		i := slices.IndexFunc(written, func(w store.CloudflareRecord) bool {
			return w.ID == id && sameRecordScope(w, t)
		})
		if i < 0 {
			return nil
		}
		return &written[i]
	}
	consented := func(id string) bool {
		return slices.ContainsFunc(pub.GetTakesOver(), func(t *resourcev1.TakeOver) bool { return t.GetRecordId() == id })
	}
	ownComment := func(c string) bool {
		return c == comment || (entryComment != "" && c == entryComment)
	}
	keep := map[string]bool{}
	var droppedPublishedDirect []store.CloudflareRecord
	if preserveV4 || preserveV6 {
		for i := range written {
			w := &written[i]
			if !sameRecordScope(*w, t) {
				continue
			}
			if (w.Type == "A" && preserveV4) || (w.Type == "AAAA" && preserveV6) {
				// On a reviewed server removal, drop every direct receipt
				// (published or withdrawn) belonging to a server that left so no
				// live direct record stays behind unmanaged during a partial
				// fallback (E1, V1).
				if r.ServerRemoval && !isCloudEntryRecord(*w) && w.ServerID != "" && !slices.Contains(servers, w.ServerID) {
					if w.State == store.CloudflarePublished {
						droppedPublishedDirect = append(droppedPublishedDirect, *w)
					}
					continue
				}
				keep[w.ID] = true
			}
		}
		for i := range droppedPublishedDirect {
			w := &droppedPublishedDirect[i]
			hasOtherLive := slices.ContainsFunc(written, func(other store.CloudflareRecord) bool {
				return keep[other.ID] && sameRecordScope(other, t) && other.Type == w.Type && other.State == store.CloudflarePublished
			})
			hasLiveEntryAtProvider := entryComment != "" && slices.ContainsFunc(there, func(x dnsproviders.Record) bool {
				return x.Type == w.Type && x.Comment == entryComment
			})
			if !hasOtherLive && !hasLiveEntryAtProvider {
				srvLabel := w.ServerID
				if facts, ferr := p.Server(ctx, w.ServerID); ferr == nil && facts.Name != "" {
					srvLabel = facts.Name
				}
				return nil, nil, fmt.Errorf("%s's %s DNS at %s points only at %s, so removing it would leave no %s address there. Retry the Hetzner Cloud entry's fallback first", name, w.Type, t.displayName, srvLabel, w.Type)
			}
		}
	}
	var steps []resource.Step
	if liveSource == nil {
		var reconnectSteps []resource.Step
		var reconnectKeep map[string]bool
		there, want, reconnectSteps, reconnectKeep, err = p.planReleasedTakeBack(ctx, r, t, name, true, there, want, func(c string) string { return ofServer[c] }, ours, consented)
		if err != nil {
			return nil, nil, err
		}
		steps = append(steps, reconnectSteps...)
		for id := range reconnectKeep {
			keep[id] = true
		}
	}
	// Someone else's address record at the name, or a CNAME, stands in the way of
	// every record, unless an admin agreed to replace it, which the first write does.
	// During a live DNS provider move (liveSource != nil), pre-existing records at
	// the destination that already match one of our servers or Hetzner entry (for
	// example after a zone import scan) are taken on directly with a reviewed plan
	// step, and any non-matching records return a structured
	// MoveDestinationConflictError listing every unconsented record so an admin
	// can take over and replace them (D4, part e).
	adoptByWant := map[int]dnsproviders.Record{}
	beforeMove := r.Before.GetPublish().GetMove()
	retain := beforeMove != nil && r.After.GetPublish().GetMove() == nil && t.provider == beforeMove.GetProvider()
	var blocking []dnsproviders.Record
	if liveSource != nil {
		checkThere := there
		if preserveV4 || preserveV6 {
			checkThere = make([]dnsproviders.Record, 0, len(there))
			for _, x := range there {
				if (x.Type == "A" && preserveV4) || (x.Type == "AAAA" && preserveV6) {
					continue
				}
				checkThere = append(checkThere, x)
			}
		}
		adoptByWant, blocking, err = planMoveDestinationChecks(t, name, ownComment, want, checkThere, ours, consented)
		if err != nil {
			return nil, nil, err
		}
	} else {
		for _, x := range there {
			if (x.Type == "A" && preserveV4) || (x.Type == "AAAA" && preserveV6) {
				continue
			}
			if addressLike(x.Type) && ours(x.ID) == nil && !ownComment(x.Comment) {
				blocking = append(blocking, x)
			}
		}
	}
	if retain {
		blocking = slices.DeleteFunc(blocking, func(x dnsproviders.Record) bool {
			return slices.ContainsFunc(written, func(w store.CloudflareRecord) bool {
				return w.TakenOnAt != nil && sameRecordScope(w, t) && matchesImportValue(w, x)
			})
		})
	}
	for i, d := range want {
		isEntryRec := entryComment != "" && d.Comment == entryComment
		server := ""
		if !isEntryRec {
			server = ofServer[d.Content]
		}
		base := resource.ProviderStep{
			Provider: t.provider, ProviderKind: t.providerKind, Target: t.zone.Name, Name: name, To: p.writesWords(ctx, t, d), ZoneID: t.zone.ID,
			Record: &resource.ProviderRecord{Type: d.Type, Name: d.Name, Content: d.Content, Proxied: d.Proxied, TTL: d.TTL, Comment: d.Comment, Server: server},
		}
		if retain {
			i := slices.IndexFunc(written, func(w store.CloudflareRecord) bool {
				return w.TakenOnAt != nil && sameRecordScope(w, t) && matchesImportValue(w, d) &&
					slices.ContainsFunc(there, func(x dnsproviders.Record) bool { return matchesImportValue(w, x) })
			})
			if i >= 0 {
				w := &written[i]
				keep[w.ID] = true
				steps = append(steps, retainMoveStep(r, base, w.ID, recordWords(d)))
				continue
			}
		}
		if idx := slices.IndexFunc(there, func(x dnsproviders.Record) bool {
			return (ours(x.ID) != nil || x.Comment == d.Comment) && x.Type == d.Type && sameCanonicalValue(d.Type, x.Content, d.Content) && x.Proxied == d.Proxied
		}); idx >= 0 {
			x := there[idx]
			keep[x.ID] = true
			w := ours(x.ID)
			if retain && w != nil && w.TakenOnAt != nil {
				steps = append(steps, retainMoveStep(r, base, x.ID, recordWords(x)))
				continue
			}
			if (x.TTL != d.TTL && !d.Proxied) || w == nil || !w.Fleet || w.ServerID != server || w.Provider != t.provider {
				// Ours, at the TTL of a route on one server, under an equivalent
				// Cloudflare connection name (D3), or without fleet receipt
				// metadata yet (including pre-upgrade Hetzner entry records):
				// update TTL in place (on RRSet providers) or update receipt
				// metadata in place without delete+create (H3, C5, part e).
				base.Action, base.Was = resource.ProviderReplaceRecord, recordWords(x)
				base.Record.ID = x.ID
				steps = append(steps, step(r, resource.ActionUpdate, base))
			}
			continue
		}
		if !isEntryRec {
			if idx := slices.IndexFunc(written, func(w store.CloudflareRecord) bool {
				return (w.State == store.CloudflareWithdrawn || w.State == store.CloudflareWithdrawing) && sameRecordScope(w, t) && w.Type == d.Type && sameCanonicalValue(d.Type, w.Content, d.Content) && w.Proxied == d.Proxied
			}); idx >= 0 {
				w := written[idx]
				keep[w.ID] = true
				if retain && w.TakenOnAt != nil {
					steps = append(steps, retainMoveStep(r, base, w.ID, recordWords(d)))
					continue
				}
				if w.Provider != t.provider || !w.Fleet || w.ServerID != server {
					// Equivalent connection in the same scope: reassign held and
					// withdrawn receipts in place instead of deleting and losing
					// them (E7).
					steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
						Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderTakeOnRecord, Target: t.zone.Name, Name: name,
						Was: recordWords(dnsproviders.Record{Type: w.Type, Content: w.Content, Proxied: w.Proxied}), ZoneID: t.zone.ID,
						Record:     &resource.ProviderRecord{ID: w.ID, Type: w.Type, Name: w.Name, Content: w.Content, Proxied: w.Proxied, TTL: w.TTL, Comment: w.Comment, Server: server},
						HandOverTo: r.ID, Routing: "Reassigned to " + t.provider + " in the same zone",
					}))
				}
				continue
			}
		}
		if x, ok := adoptByWant[i]; ok {
			// Start takes on a matching import with the same consent as Add domain (ADR 0104).
			base.Action, base.Was = resource.ProviderTakeOnRecord, recordWords(x)
			base.Record.ID = x.ID
			base.Record.Comment = x.Comment
			base.Mode = moveTakeOn
			base.ImportTTL = x.TTL
			base.Routing = "Takes on this matching record and applies the fleet TTL without replacing its address"
			steps = append(steps, step(r, resource.ActionCreate, base, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: base.Was, Type: t.providerKind}))
			continue
		}
		if len(blocking) > 0 {
			x := blocking[0]
			if !consented(x.ID) {
				if retain {
					return nil, nil, changedMoveRecord(name, t.displayName)
				}
				return nil, nil, fmt.Errorf("%s is taken at %s by a record Dockwell didn't make. An admin can replace it, or pick another name", name, t.displayName)
			}
			blocking = blocking[1:]
			base.Action, base.Was = resource.ProviderReplaceRecord, recordWords(x)+", made in "+t.displayName
			base.Record.ID = x.ID
			if liveSource != nil {
				base.ImportTTL = x.TTL
				if isEntryRec || liveSource[server+"|"+d.Type] || liveSource["addr:"+d.Content+"|"+d.Type] {
					base.Mode = moveWriteLive
				} else {
					base.Mode = moveWriteHeld
					base.To += ", once " + cmp.Or(nameOf[server], server) + " serves " + name
				}
			}
			steps = append(steps, step(r, resource.ActionUpdate, base, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: recordWords(x), Type: t.providerKind}))
			continue
		}
		// A server's record is written once it serves the domain, with its
		// certificate, which the record keeper checks (ADR 0120). During a live
		// DNS provider move (ADR 0138), entry records and servers already live at
		// the current provider write immediately at the destination so both
		// providers match as soon as Start applies.
		base.Action = resource.ProviderCreateRecord
		if liveSource != nil {
			if isEntryRec || liveSource[server+"|"+d.Type] || liveSource["addr:"+d.Content+"|"+d.Type] {
				base.Mode = moveWriteLive
			} else {
				base.Mode = moveWriteHeld
				base.To += ", once " + cmp.Or(nameOf[server], server) + " serves " + name
			}
		} else if !isEntryRec {
			base.To += ", once " + cmp.Or(nameOf[server], server) + " serves " + name
		}
		steps = append(steps, step(r, resource.ActionCreate, base))
	}
	// Keep or create withdrawn direct-server fallback receipts for families
	// owned by a ready Hetzner Cloud entry so removing the entry or evacuating
	// a server can restore direct DNS at this provider (ADR 0138, part e).
	for _, d := range heldFallback {
		server := ofServer[d.Content]
		if idx := slices.IndexFunc(written, func(w store.CloudflareRecord) bool {
			return (w.State == store.CloudflareWithdrawn || w.State == store.CloudflareWithdrawing) &&
				sameRecordScope(w, t) && w.Type == d.Type && sameCanonicalValue(d.Type, w.Content, d.Content) &&
				w.Proxied == d.Proxied && w.ServerID == server
		}); idx >= 0 {
			w := written[idx]
			keep[w.ID] = true
			if w.Provider != t.provider || !w.Fleet {
				steps = append(steps, step(r, resource.ActionNone, resource.ProviderStep{
					Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderTakeOnRecord, Target: t.zone.Name, Name: name,
					Was: recordWords(dnsproviders.Record{Type: w.Type, Content: w.Content, Proxied: w.Proxied}), ZoneID: t.zone.ID,
					Record:     &resource.ProviderRecord{ID: w.ID, Type: w.Type, Name: w.Name, Content: w.Content, Proxied: w.Proxied, TTL: w.TTL, Comment: w.Comment, Server: server},
					HandOverTo: r.ID, Routing: "Reassigned to " + t.provider + " in the same zone",
				}))
			}
			continue
		}
		base := resource.ProviderStep{
			Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderCreateRecord,
			Target: t.zone.Name, Name: name, ZoneID: t.zone.ID,
			To:     p.writesWords(ctx, t, d) + ", held for direct fallback while the Hetzner Cloud entry is active",
			Record: &resource.ProviderRecord{Type: d.Type, Name: d.Name, Content: d.Content, Proxied: d.Proxied, TTL: d.TTL, Comment: d.Comment, Server: server},
		}
		if liveSource != nil {
			base.Mode = moveWriteHeld
		}
		steps = append(steps, step(r, resource.ActionCreate, base))
	}
	if len(blocking) > 0 {
		if liveSource != nil {
			// All remaining blocking records were consented above; remove them
			// cleanly with pending backups so no stale conflicting target remains.
			for _, x := range blocking {
				words := recordWords(x) + ", made in " + t.displayName
				steps = append(steps, step(r, resource.ActionDelete, resource.ProviderStep{
					Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderDeleteRecord, Target: t.zone.Name, Name: name,
					Was: words, ZoneID: t.zone.ID, Mode: moveRemoveConflict, ImportTTL: x.TTL,
					Record: &resource.ProviderRecord{ID: x.ID, Type: x.Type, Name: x.Name, Content: x.Content, Proxied: x.Proxied, TTL: x.TTL, Comment: x.Comment},
				}, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: name, Detail: recordWords(x), Type: t.providerKind}))
			}
		} else {
			if retain {
				return nil, nil, changedMoveRecord(name, t.displayName)
			}
			return nil, nil, fmt.Errorf("%s has a record at %s Dockwell didn't make, %s, beside the servers' own. An admin can take it over, or remove it in %s", name, t.displayName, recordWords(blocking[0]), t.displayName)
		}
	}
	return steps, keep, nil
}

func retainMoveStep(r revision.PublishRoute, ps resource.ProviderStep, id, words string) resource.Step {
	ps.Action, ps.Mode, ps.Was = resource.ProviderTakeOnRecord, moveRetain, words
	ps.Record.ID = id
	ps.Routing = "Keeps managing the import if it still matches the review. Leaves an edited record at the provider for you to manage"
	return step(r, resource.ActionNone, ps, resource.Access{Kind: resource.AccessCloudflareTakeover, Path: ps.Name, Detail: words, Type: ps.ProviderKind})
}

// planRule plans the rule a route's tunnel needs, once for its zone, or its apex.
func (p *Publisher) planRule(ctx context.Context, r revision.PublishRoute, t *target, tunnel, name string, facts Facts, rules map[string]bool) (_ []resource.Step, err error) {
	// Below an admin, a refusal says the tunnel's name and a fixed reason, never its
	// rules, their services, other names or servers, as the live check does (ADR 0104,
	// section 1, and the re-check's M7a). Applying plans again as the control plane,
	// which is told why.
	tunnelName := tunnel
	defer func() {
		if err != nil && !AdminCaller(ctx) {
			err = fmt.Errorf("can't publish %s through %s now. An admin can see why", name, tunnelName)
		}
	}()
	found, err := p.proveTunnel(ctx, r.Server, t, tunnel, facts)
	if err != nil {
		return nil, err
	}
	account := cmp.Or(found.GetAccountTag(), t.zone.Account)
	info, err := t.tunnels.TunnelByID(ctx, account, tunnel)
	if err != nil {
		return nil, fmt.Errorf("can't read the tunnel at Cloudflare: %w", err)
	}
	tunnelName = info.Name
	cfg, err := t.tunnels.ReadTunnelConfig(ctx, account, tunnel)
	if err != nil {
		return nil, fmt.Errorf("can't read %s's routes at Cloudflare: %w", info.Name, err)
	}
	if cfg.Source == "local" {
		return nil, fmt.Errorf("%s's tunnel is managed in a file, so Dockwell writes nothing at Cloudflare. Publish %s with something else in front", facts.Name, name)
	}
	doc, err := Parse(cfg.Config)
	if err != nil {
		return nil, err
	}
	routing, err := p.routing(ctx, t, tunnel, doc, found.GetReaches(), name)
	if err != nil {
		return nil, err
	}
	need := NeedFor(doc, routing, t.zone.Name, name)
	// The rule for the name made by hand, taken on, moved, put back or let go, as the
	// route's consent says (ADR 0104, section 8).
	hand, handled, err := p.planHandRule(ctx, r, t, account, tunnel, info.Name, name, doc, routing, need)
	if err != nil || handled {
		if handKey := tunnel + "|" + name; err == nil && rules[handKey] {
			return nil, nil
		} else if err == nil {
			rules[handKey] = true
		}
		return hand, err
	}
	switch {
	case need.Refused != nil:
		return nil, fmt.Errorf("can't publish %s through %s: %w", name, info.Name, need.Refused)
	case need.Nothing:
		return hand, nil
	}
	key := tunnel + "|" + need.Rule.Hostname
	if rules[key] {
		return nil, nil
	}
	rules[key] = true
	words := routing.Unless(info.Name, doc.Rules)
	return []resource.Step{step(r, resource.ActionCreate, resource.ProviderStep{
		Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderAddRule, Target: info.Name, Name: need.Rule.Hostname, To: need.Rule.Service, Routing: words,
		Account: account, Tunnel: tunnel, ZoneID: t.zone.ID, Rule: &resource.ProviderRule{Hostname: need.Rule.Hostname, Service: need.Rule.Service},
	}, resource.Access{Kind: resource.AccessTunnelRule, Path: need.Rule.Hostname, Detail: info.Name, Address: need.Rule.Service, Type: words})}, nil
}

// routing gathers what the routing check keeps where it goes: the panel's names,
// the tunnel's own, and the zone's names whose DNS points at the tunnel.
func (p *Publisher) routing(ctx context.Context, t *target, tunnel string, doc *Document, reaches, name string) (Routing, error) {
	rt := Routing{Proxy: cmp.Or(reaches, "http://127.0.0.1:80"), Ours: []string{name}}
	if p.Panel != nil {
		names := p.Panel(ctx)
		rt.Panel, rt.PanelService = names.Names(), names.Service
	}
	for _, r := range doc.Rules {
		if r.Hostname != "" && !strings.Contains(r.Hostname, "*") {
			rt.Names = append(rt.Names, r.Hostname)
		}
	}
	// CNAME lookup runs on the primary DNS record token (t.proxy), never the
	// tunnel-only token (t.tunnels), so split-token Cloudflare setups work (H1).
	if t.proxy != nil {
		pointing, err := readFor(p, t, "pointing:"+t.provider+":"+t.zone.ID+":"+tunnel, func() ([]dnsproviders.Record, error) {
			return t.proxy.RecordsPointingAt(ctx, t.zone, tunnel+".cfargotunnel.com")
		})
		if err != nil {
			return Routing{}, fmt.Errorf("can't read which names point at the tunnel: %w", err)
		}
		for _, rec := range pointing {
			if !strings.EqualFold(rec.Name, name) {
				rt.Names = append(rt.Names, rec.Name)
			}
		}
	}
	return rt, nil
}

// proveTunnel finds the tunnel on the route's server, as its agent reads it now, and
// proves it runs there and nowhere else: every connector Cloudflare lists is one of
// this server's runs of cloudflared, by its connector ID, or, where none could be
// read, comes from one of the server's ways out (ADR 0104, section 3).
func (p *Publisher) proveTunnel(ctx context.Context, server string, t *target, tunnel string, facts Facts) (*dockwellv1.CloudflaredTunnel, error) {
	if p.Tunnels == nil {
		return nil, errors.New("this control plane can't read a server's tunnels")
	}
	if tunnel == "" {
		return nil, fmt.Errorf("%s runs cloudflared Dockwell can't read. Pick a way in under Change", facts.Name)
	}
	found, err := p.Tunnels(ctx, server)
	if err != nil {
		return nil, fmt.Errorf("can't read %s's tunnels: %w", facts.Name, err)
	}
	var here []*dockwellv1.CloudflaredTunnel
	for _, f := range found {
		if f.GetTunnelId() == tunnel {
			here = append(here, f)
		}
	}
	if len(here) == 0 {
		return nil, proofFailed{facts.Name + " doesn't run that tunnel. Pick a way in under Change", ErrShared}
	}
	if slices.ContainsFunc(here, func(f *dockwellv1.CloudflaredTunnel) bool { return f.GetManagedInFile() }) {
		return nil, proofFailed{facts.Name + "'s tunnel is managed in a file, so Dockwell writes nothing at Cloudflare", ErrUnproven}
	}
	// Each run of the tunnel here gets names from Cloudflare, so a rule's service has
	// to reach apps from every one of them: runs that reach apps differently, or say
	// different accounts, leave no one service to write (the review's M2).
	for _, f := range here[1:] {
		if f.GetReaches() != here[0].GetReaches() || f.GetNetworkRange() != here[0].GetNetworkRange() || f.GetAccountTag() != here[0].GetAccountTag() {
			return nil, proofFailed{fmt.Sprintf("the tunnel runs more than once on %s, and its runs reach apps differently, so Dockwell can't pick where its rule sends a name. Keep one of them", facts.Name), ErrUnproven}
		}
	}
	account := cmp.Or(here[0].GetAccountTag(), t.zone.Account)
	connectors, err := readFor(p, t, "connectors:"+tunnel, func() ([]dnsproviders.Connector, error) {
		return t.tunnels.TunnelConnectors(ctx, account, tunnel)
	})
	if err != nil {
		return nil, fmt.Errorf("can't read the tunnel's connections at Cloudflare: %w", err)
	}
	if len(connectors) == 0 {
		return nil, proofFailed{fmt.Sprintf("the tunnel isn't connected from %s now, so Dockwell can't tell it runs there", facts.Name), ErrUnproven}
	}
	ids := map[string]*dockwellv1.CloudflaredTunnel{}
	unread := false
	for _, f := range here {
		if f.GetConnectorId() != "" {
			ids[f.GetConnectorId()] = f
		} else {
			unread = true
		}
	}
	// Addresses stand in for connector IDs only where no run here gave one, and no
	// other server leaves from the same address (ADR 0104, section 3).
	byAddress := len(ids) == 0
	if byAddress && len(facts.SharesWith) > 0 {
		return nil, proofFailed{fmt.Sprintf("%s and %s share an address, so Dockwell can't tell which runs the tunnel", facts.Name, strings.Join(facts.SharesWith, ", ")), ErrUnproven}
	}
	if !byAddress && unread {
		return nil, proofFailed{fmt.Sprintf("the tunnel runs more than once on %s, and Dockwell can't read one of its runs, so it can't tell which is real. Keep one of them", facts.Name), ErrUnproven}
	}
	var proved *dockwellv1.CloudflaredTunnel
	for _, c := range connectors {
		if f, ok := ids[c.ID]; ok {
			proved = cmp.Or(proved, f)
			continue
		}
		if byAddress && len(c.Connections) > 0 && !slices.ContainsFunc(c.Connections, func(conn dnsproviders.Connection) bool { return !slices.Contains(facts.WaysOut, conn.OriginIP) }) {
			continue
		}
		return nil, proofFailed{fmt.Sprintf("the tunnel runs on %s and somewhere else too, so Dockwell can't send a name to one of them", facts.Name), ErrShared}
	}
	if byAddress {
		return here[0], nil
	}
	if proved == nil {
		return nil, proofFailed{fmt.Sprintf("the tunnel isn't connected from %s now, so Dockwell can't tell it runs there", facts.Name), ErrUnproven}
	}
	return proved, nil
}

// removalRouting is what a rule's removal keeps where it goes: the panel's names,
// the tunnel's own, and the zone's names pointing at the tunnel, but for names
// Dockwell wrote, which go with their routes, and leaving, the route's own.
func (p *Publisher) removalRouting(ctx context.Context, t *target, tunnel string, doc *Document, service, leaving string) (Routing, error) {
	rt, err := p.routing(ctx, t, tunnel, doc, service, strings.ToLower(leaving))
	if err != nil {
		return Routing{}, err
	}
	var own []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if t.providerKind == dnsprovider.Cloudflare {
			own, err = tx.CloudflareRecordsIn(ctx, t.zone.ID)
		} else {
			own, err = tx.CloudflareRecordsInProvider(ctx, t.provider, t.zone.ID)
		}
		return err
	}); err != nil {
		return Routing{}, err
	}
	own = slices.DeleteFunc(own, func(r store.CloudflareRecord) bool {
		return !sameRecordScope(r, t)
	})
	rt.Names = slices.DeleteFunc(rt.Names, func(n string) bool {
		return strings.EqualFold(n, leaving) || slices.ContainsFunc(own, func(r store.CloudflareRecord) bool { return strings.EqualFold(r.Name, n) })
	})
	return rt, nil
}

// removalMoves are the names removing rule would send elsewhere, read as Cloudflare
// has its tunnel now.
func (p *Publisher) removalMoves(ctx context.Context, t *target, rule *store.CloudflareRule, leaving string) ([]Moved, error) {
	read, err := t.tunnels.ReadTunnelConfig(ctx, rule.Account, rule.TunnelID)
	if err != nil {
		return nil, fmt.Errorf("can't read the tunnel's routes at Cloudflare: %w", err)
	}
	doc, err := Parse(read.Config)
	if err != nil {
		return nil, err
	}
	i := doc.Index(rule.Hostname, rule.Path)
	if i < 0 {
		return nil, nil
	}
	rt, err := p.removalRouting(ctx, t, rule.TunnelID, doc, rule.Service, leaving)
	if err != nil {
		return nil, err
	}
	after, err := doc.Remove(i)
	if err != nil {
		return nil, err
	}
	return rt.Check(doc.Rules, after.Rules, Edit{At: i}), nil
}

// keptWords says why a rule stays, naming what goes through it.
func keptWords(moved []Moved) string {
	if len(moved) == 1 {
		return moved[0].Name + " goes through it, so it stays"
	}
	return fmt.Sprintf("%s and %d other names go through it, so it stays", moved[0].Name, len(moved)-1)
}

// handRuleLetGo says a rule made by hand that the route took on for name is let go,
// as it still serves the name: the record that sends the name to it is still needed.
func (p *Publisher) handRuleLetGo(ctx context.Context, r revision.PublishRoute, name string) (bool, error) {
	was := r.Before.GetPublish()
	if was.GetWay() != resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL {
		return false, nil
	}
	held, found, err := p.heldRule(ctx, was.GetTunnel(), strings.ToLower(name))
	if err != nil || !found {
		return false, err
	}
	return held.TakenOnAt != nil && held.State != store.CloudflareRuleKept && !readKept(held.Replaced).Moved, nil
}

// recordLetGoAt says the route took on a record made by hand at name, which is let
// go as the route still serves the name: the zone's rule it goes through is still needed.
func (p *Publisher) recordLetGoAt(ctx context.Context, routeID, name string) (bool, error) {
	needed := false
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		recs, err := tx.CloudflareRecordsOf(ctx, routeID)
		for i := range recs {
			if strings.EqualFold(recs[i].Name, name) && recs[i].TakenOnAt != nil && recs[i].Type != store.CloudflarePendingType {
				needed = true
			}
		}
		return err
	})
	return needed, err
}

// planRuleRemoval takes the zone's rule out of a tunnel once no route publishes
// through it in the zone after the change.
func (p *Publisher) planRuleRemoval(ctx context.Context, r revision.PublishRoute, inChange map[string]*resourcev1.Route) ([]resource.Step, error) {
	was := r.Before.GetPublish()
	if was.GetWay() != resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL {
		return nil, nil
	}
	if is := r.After.GetPublish(); is.GetWay() == was.GetWay() && is.GetTunnel() == was.GetTunnel() && strings.EqualFold(r.After.GetDomain(), r.Before.GetDomain()) {
		return nil, nil
	}
	var held []store.CloudflareRule
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		held, err = tx.CloudflareRulesOf(ctx, was.GetTunnel())
		return err
	}); err != nil {
		return nil, err
	}
	name := strings.ToLower(r.Before.GetDomain())
	// The rule for the name made by hand that the route took on or moved comes out,
	// or goes back as it was (ADR 0104, section 8).
	hand, err := p.planHandRuleRemoval(ctx, r, inChange, was.GetTunnel(), name)
	if err != nil {
		return nil, err
	}
	var all map[string]*resourcev1.Route
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		all, err = p.Routes(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	for id, spec := range inChange {
		all[id] = spec
	}
	steps := hand
	for i := range held {
		rule := &held[i]
		// A rule made by hand is the route's own to settle, above. A route that still
		// serves the name, publishing it no more, keeps what brings it in, unless this
		// undoes the change that added it (the review's H2).
		if rule.TakenOnAt != nil || !HostMatches(rule.Hostname, name) {
			continue
		}
		// Dockwell's own zone rule goes as before, unless a record made by hand that
		// this lets go still points the name at the tunnel through it (the re-check's
		// A-M3).
		if keepsName(r, name) && r.Reverts != rule.ChangeID {
			needed, err := p.recordLetGoAt(ctx, r.ID, name)
			if err != nil {
				return nil, err
			}
			if needed {
				continue
			}
		}
		stillUsed := false
		for id, other := range all {
			pub := other.GetPublish()
			if id == r.ID && r.After.GetPublish() == nil || other == nil || pub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL || pub.GetTunnel() != rule.TunnelID {
				continue
			}
			if HostMatches(rule.Hostname, strings.ToLower(other.GetDomain())) {
				stillUsed = true
				break
			}
		}
		if stillUsed {
			continue
		}
		t, err := p.target(ctx, rule.Provider, name)
		if err != nil {
			return nil, err
		}
		tunnelName := rule.TunnelID
		if info, err := t.tunnels.TunnelByID(ctx, rule.Account, rule.TunnelID); err == nil {
			tunnelName = info.Name
		}
		ps := resource.ProviderStep{
			Provider: rule.Provider, ProviderKind: t.providerKind, Action: resource.ProviderRemoveRule, Target: tunnelName, Name: rule.Hostname, Was: rule.Service,
			Account: rule.Account, Tunnel: rule.TunnelID, ZoneID: t.zone.ID, Rule: &resource.ProviderRule{Hostname: rule.Hostname, Path: rule.Path, Service: rule.Service},
		}
		// Names made in Cloudflare that go through the rule keep it, as removing it
		// would move them; the plan says which (the review's M4).
		moved, err := p.removalMoves(ctx, t, rule, name)
		if err != nil {
			return nil, err
		}
		action := resource.ActionDelete
		if len(moved) > 0 {
			action, ps.Action, ps.Routing = resource.ActionNone, resource.ProviderKeepRule, keptWords(moved)
		}
		steps = append(steps, step(r, action, ps))
	}
	return steps, nil
}
