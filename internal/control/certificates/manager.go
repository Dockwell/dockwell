// SPDX-License-Identifier: AGPL-3.0-only

// Package certificates gets certificates by DNS-01 for the control plane, renews
// them, keeps them sealed in the store, and gives each server those its routes
// need (ADR 0088). By default a server has a certificate of its own, with a key of
// its own, for exactly the names its routes prove by DNS; a shared certificate,
// such as a wildcard, is an admin's choice, for the projects it names. A DNS
// provider's token stays here.
package certificates

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/registrylogins"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

// Waiter waits until a record is answered where a CA will look for it: the zone's
// own nameservers.
type Waiter interface {
	Wait(ctx context.Context, name, value string) error
}

// Manager orders, renews and delivers certificates proven by DNS-01 or fleet HTTP-01.
type Manager struct {
	HTTP01 *HTTP01
	DB     *store.DB
	Keeper *secrets.Keeper
	DNS    *dnsproviders.Providers
	// Directory is the ACME directory: Let's Encrypt's unless set.
	Directory string
	// HTTP reaches the CA, with the roots it's trusted by.
	HTTP *http.Client
	// Propagation waits for each challenge record; nil waits for none, as a test's
	// CA reads its own DNS.
	Propagation Waiter
	// PanelDomains are the panel's domains, as it's served and as it's saved, which
	// a certificate that reaches them takes to no server but the control server,
	// whose ID ControlServer says.
	PanelDomains  func() []string
	ControlServer func() string
	Logger        *slog.Logger
	Now           func() time.Time
	// ProviderAPI reaches a saved provider's API by its name: through DNS unless a
	// test's.
	ProviderAPI func(ctx context.Context, name string) (dnsproviders.API, error)
	// Agents are the servers to give certificates to; nil gives none.
	Agents Agents
	// FollowProof is the provider a moving or released single-domain DNS-01
	// route renews through at this renewal, read from public DNS, or "" to
	// keep its provider or pin (ADR 0138). Nil keeps every provider and pin.
	FollowProof func(ctx context.Context, routeID, environment, domain, pinned string) (provider, zoneID string)
	// FollowSharedProof is the provider a shared wildcard certificate resource
	// renews a name through at this renewal when its zone has an active zone
	// batch, read fresh from public DNS, or "" to keep its saved provider
	// (ADR 0138, section 8, part d2). Nil keeps every shared certificate on its
	// saved provider.
	FollowSharedProof func(ctx context.Context, certID, name, pinned string) (provider, zoneID string)

	// pushed is what each server was last given, as its holders and their
	// generations.
	pushedMu sync.Mutex
	pushed   map[string]string

	// retryDomains are domains whose active DNS move changed its renewal side,
	// so any holder backing off from an in-flight failure retries right away.
	// renewHolders queues explicit RenewDomainNow requests (with monotonic IDs)
	// so a concurrent tick writing stateSetting cannot overwrite a renewal
	// requested while it ran, and a tick starting between saving and queuing
	// cannot apply the same request twice (K4).
	retryMu      sync.Mutex
	retryDomains map[string]bool
	renewSeq     uint64
	renewHolders map[Holder]renewRequest
	lastRenewSeq map[Holder]uint64

	once sync.Once
	// working holds a place while a tick runs, so ticks never overlap.
	working sync.Mutex
	// wake has Run look now, as a server left the fleet.
	wake     chan struct{}
	wakeOnce sync.Once
}

// Wake has the manager look at what's due now, rather than at its next tick, as a
// server that left the fleet takes its keys back (ADR 0090).
func (m *Manager) Wake() {
	select {
	case m.wakes() <- struct{}{}:
	default:
	}
}

// RetryDomain clears failure backoff on the next tick for any single-domain
// holder serving domain (for example after an active DNS move switches sides
// while a renewal was in flight) and wakes the manager without blocking
// (ADR 0138, section 8, part d1). Healthy certificates are untouched.
func (m *Manager) RetryDomain(domain string) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return
	}
	m.retryMu.Lock()
	if m.retryDomains == nil {
		m.retryDomains = map[string]bool{}
	}
	m.retryDomains[domain] = true
	m.retryMu.Unlock()
	m.Wake()
}

func (m *Manager) takeRetryDomains() map[string]bool {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	if len(m.retryDomains) == 0 {
		return nil
	}
	out := m.retryDomains
	m.retryDomains = nil
	return out
}

// nameRetried reports whether any domain or zone in retried matches name:
// exact match, wildcard coverage, or a zone-batch flip covering name
// (ADR 0138, parts d1 & d2). Callers still verify the resolved provider
// actually changed to an unfailed side before clearing backoff.
func nameRetried(retried map[string]bool, name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return false
	}
	if retried[low] {
		return true
	}
	host := strings.TrimPrefix(low, "*.")
	isWildcard := host != low
	for d := range retried {
		if certificate.Covers(low, d) || dnsprovider.Covers(d, host) {
			return true
		}
		if isWildcard && dnsprovider.Covers(host, d) {
			return true
		}
	}
	return false
}

type renewRequest struct {
	id  string
	seq uint64
}

func (m *Manager) nextRenewRequest() renewRequest {
	m.retryMu.Lock()
	m.renewSeq++
	seq := m.renewSeq
	m.retryMu.Unlock()
	return renewRequest{
		id:  fmt.Sprintf("%d:%d", m.now().UnixNano(), seq),
		seq: seq,
	}
}

func (m *Manager) queueRenewHolders(holders []Holder, req renewRequest) {
	if len(holders) == 0 || req.id == "" {
		return
	}
	m.retryMu.Lock()
	if m.renewHolders == nil {
		m.renewHolders = map[Holder]renewRequest{}
	}
	if m.lastRenewSeq == nil {
		m.lastRenewSeq = map[Holder]uint64{}
	}
	for _, h := range holders {
		if req.seq <= m.lastRenewSeq[h] {
			continue
		}
		m.lastRenewSeq[h] = req.seq
		m.renewHolders[h] = req
	}
	m.retryMu.Unlock()
}

func (m *Manager) takeRenewHolders() map[Holder]renewRequest {
	m.retryMu.Lock()
	defer m.retryMu.Unlock()
	if len(m.renewHolders) == 0 {
		return nil
	}
	out := m.renewHolders
	m.renewHolders = nil
	return out
}

func (m *Manager) wakes() chan struct{} {
	m.wakeOnce.Do(func() { m.wake = make(chan struct{}, 1) })
	return m.wake
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) logger() *slog.Logger {
	if m.Logger != nil {
		return m.Logger
	}
	return slog.Default()
}

func (m *Manager) controlServer() string {
	if m.ControlServer != nil {
		return m.ControlServer()
	}
	return ""
}

// Every is how often the manager looks at what's due.
const Every = 30 * time.Second

// Run looks at what's due every Every, until ctx is done, cleaning up what a crash
// left mid-order first.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(Every)
	defer t.Stop()
	for {
		if err := m.Tick(ctx); err != nil && ctx.Err() == nil {
			m.logger().Warn("can't look at certificates by DNS; it tries again", "error", err.Error())
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.wakes():
		}
	}
}

// Holder names what has a certificate of its own: a server, srv_…, for the names
// its routes prove by DNS, or a shared certificate, crt_….
type Holder = string

// want is what one holder's certificate should cover.
type want struct {
	unchecked []string
	OwnerDNS  bool
	Holder    Holder
	Name      string
	// Shared is true for a shared certificate resource (crt_...), which never
	// drops names already covered by its current certificate on partial failure
	// (ADR 0138, W2).
	Shared bool
	// Names, the provider that proves each, any pinned zone ID from a committed
	// publishing receipt (C12), and WaitAtZone for names handed to an active
	// move's destination whose propagation wait queries the destination zone's
	// assigned nameservers directly (ADR 0138, part d1, D2).
	Names      []string
	Provider   map[string]string
	ZoneID     map[string]string
	WaitAtZone map[string]bool
	// Servers are where its key goes, and Projects whose routes it serves.
	Servers  []string
	Projects map[string]bool
	// Serves are the routes' domains it serves on each server, which Caddy gets no
	// certificate of its own for there.
	Serves map[string][]string
	// Follow is, by name, a moving or released single-domain route whose renewal
	// checks public DNS before ordering.
	Follow map[string]follow
	// Prover is, by name, the DNS provider a fleet route names to prove it: the
	// one publishing it, or the pin of a released one. It says what to fix when
	// that provider can't prove the name.
	Prover map[string]string
}

// follow is a moving or released single-domain route, or a shared wildcard
// certificate resource (sharedCert != ""), for FollowProof / FollowSharedProof.
type follow struct {
	routeID, environment, pinned string
	sharedCert                   string
	released                     bool
}

// wants reads what each holder's certificate should cover, from the routes that
// prove their domains by DNS, the providers and the shared certificates, and the
// zones each provider may write in.
func (m *Manager) wants(ctx context.Context) (map[Holder]*want, map[string][]string, error) {
	out := map[Holder]*want{}
	zones := map[string][]string{}
	var live map[string]string
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		shared, err := m.shared(ctx, tx)
		if err != nil {
			return err
		}
		providers, err := m.providerSpecs(ctx, tx)
		if err != nil {
			return err
		}
		for name, p := range providers {
			zones[name] = p.GetZones()
		}
		routes, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		// A server that's gone gets nothing more, whatever its routes say.
		if live, err = liveServers(ctx, tx); err != nil {
			return err
		}
		// A route left automatic is proven as its last plan applied decided.
		autos, err := revision.Proofs(ctx, tx)
		if err != nil {
			return err
		}
		issued, err := states(ctx, tx)
		if err != nil {
			return err
		}
		now := m.now()
		panels := m.panelDomains()
		for i := range routes {
			r := &routes[i]
			if r.Spec == nil {
				continue
			}
			spec, err := m.Keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			rt, ok := spec.(*resourcev1.Route)
			// A fleet route is proven by DNS, by the control plane alone (ADR 0120).
			if !ok || rt.GetTls() == ingress.TLSOff || rt.GetFleet() == nil && cmp.Or(rt.GetProof(), autos[r.Scope+"/"+r.Name]) != route.ProofDNS {
				continue
			}
			project, err := registrylogins.ProjectOf(ctx, tx, r.Scope)
			if err != nil {
				return err
			}
			placed, err := tx.Placement(ctx, r.ID, r.Revision)
			if err != nil {
				return err
			}
			// The plan that changed the route asked the same question of the
			// store as it left it (ADR 0138).
			held, err := revision.CertificateHeld(ctx, tx, r.ID, rt)
			if err != nil {
				return err
			}
			proof, pinnedZoneID, _ := certificate.RouteProof(providers, rt, project, held)
			// A route that names its DNS provider never falls back to another (H6).
			explicit := certificate.RouteProver(rt) != ""
			// A fleet route keeps the certificate it has while it serves HTTPS,
			// whoever holds its records now: dropping it would leave every server
			// ordering its own for one name (ADR 0138).
			kept := false
			if s := issued[certificate.FleetHolder(rt.GetDomain())]; s != nil && s.Gen > 0 && now.Before(s.NotAfter) {
				kept = true
			}
			for _, server := range placed {
				if _, ok := live[server]; !ok {
					continue
				}
				if rt.GetFleet() != nil {
					if rt.GetFleet().GetOwnerDns() {
						m.placeFleet(out, nil, providers, rt.GetDomain(), project, server, panels, "", true)
						out[certificate.FleetHolder(rt.GetDomain())].OwnerDNS = true
						continue
					}
					m.placeFleet(out, shared, providers, rt.GetDomain(), project, server, panels, proof, kept)
					pinZone(out, rt.GetDomain(), proof, pinnedZoneID)
					if w := out[certificate.FleetHolder(rt.GetDomain())]; w != nil {
						if w.Prover == nil {
							w.Prover = map[string]string{}
						}
						w.Prover[rt.GetDomain()] = certificate.RouteProver(rt)
					}
					if rt.GetPublish().GetMove() != nil {
						followHolder(out, certificate.FleetHolder(rt.GetDomain()), rt.GetDomain(), follow{
							routeID: r.ID, environment: r.Scope, pinned: certificate.RoutePublisher(rt),
						})
					} else if pinned := rt.GetPublish().GetCertificateDnsProvider(); pinned != "" && certificate.RoutePublisher(rt) == "" {
						followHolder(out, certificate.FleetHolder(rt.GetDomain()), rt.GetDomain(), follow{
							routeID: r.ID, environment: r.Scope, pinned: pinned, released: true,
						})
					}
					continue
				}
				if explicit && proof == "" {
					continue
				}
				m.place(out, shared, providers, rt.GetDomain(), project, server, panels, proof)
				pinZone(out, rt.GetDomain(), proof, pinnedZoneID)
				if rt.GetPublish().GetMove() != nil {
					if w := out[server]; w != nil && slices.Contains(w.Names, rt.GetDomain()) {
						followHolder(out, server, rt.GetDomain(), follow{
							routeID: r.ID, environment: r.Scope, pinned: certificate.RoutePublisher(rt),
						})
					}
				}
			}
		}
		return nil
	})
	for h, w := range out {
		// A server's own is called by the server's name.
		if name, ok := live[h]; ok && name != "" {
			w.Name = name
		}
		slices.Sort(w.Names)
		w.Names = slices.Compact(w.Names)
		slices.Sort(w.Servers)
		w.Servers = slices.Compact(w.Servers)
		for server, names := range w.Serves {
			slices.Sort(names)
			w.Serves[server] = slices.Compact(names)
		}
	}
	return out, zones, err
}

// panelDomains are the panel's domains, served and saved.
func (m *Manager) panelDomains() []string {
	if m.PanelDomains != nil {
		return m.PanelDomains()
	}
	return nil
}

func (m *Manager) shared(ctx context.Context, tx *store.Tx) ([]certificate.Shared, error) {
	stored, err := tx.ListKind(ctx, string(certificate.Kind))
	if err != nil {
		return nil, err
	}
	var out []certificate.Shared
	for i := range stored {
		r := &stored[i]
		if r.Spec == nil {
			continue
		}
		spec, err := m.Keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, err
		}
		if c, ok := spec.(*resourcev1.DnsCertificate); ok {
			out = append(out, certificate.Shared{ID: r.ID, Name: r.Name, Spec: c})
		}
	}
	slices.SortFunc(out, func(a, b certificate.Shared) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// providerSpecs are the providers' specs, by name, for their zones and projects:
// their tokens go no further than an order.
func (m *Manager) providerSpecs(ctx context.Context, tx *store.Tx) (map[string]*resourcev1.DnsProvider, error) {
	stored, err := tx.ListKind(ctx, string(dnsprovider.Kind))
	if err != nil {
		return nil, err
	}
	out := map[string]*resourcev1.DnsProvider{}
	for i := range stored {
		r := &stored[i]
		if r.Spec == nil {
			continue
		}
		spec, err := m.Keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, err
		}
		if p, ok := spec.(*resourcev1.DnsProvider); ok {
			dnsprovider.ClearCredentials(p)
			out[r.Name] = p
		}
	}
	return out, nil
}

func followHolder(out map[Holder]*want, h Holder, domain string, f follow) {
	if w := out[h]; w != nil {
		if w.Follow == nil {
			w.Follow = map[string]follow{}
		}
		w.Follow[domain] = f
	}
}

// followDelegation has a moving or released single-domain route's renewal, or
// a shared wildcard certificate whose zone has an active zone batch, go through
// the provider public DNS points at now when authorized (ADR 0138, parts d1 & d2).
func (m *Manager) followDelegation(ctx context.Context, w *want) {
	if m.FollowProof == nil && m.FollowSharedProof == nil {
		return
	}
	type sharedDecision struct {
		provider string
		zoneID   string
	}
	sharedCache := map[string]sharedDecision{}
	for _, name := range slices.Sorted(maps.Keys(w.Follow)) {
		f := w.Follow[name]
		var provider, zoneID string
		if f.sharedCert != "" {
			if dec, ok := sharedCache[f.sharedCert]; ok {
				provider, zoneID = dec.provider, dec.zoneID
			} else if m.FollowSharedProof != nil {
				// W2: resolve one provider per shared certificate per pass so
				// SANs on the same certificate never split providers mid-order.
				provider, zoneID = m.FollowSharedProof(ctx, f.sharedCert, name, f.pinned)
				sharedCache[f.sharedCert] = sharedDecision{provider: provider, zoneID: zoneID}
			}
		} else if m.FollowProof != nil {
			provider, zoneID = m.FollowProof(ctx, f.routeID, f.environment, name, f.pinned)
		}
		if provider != "" {
			w.Provider[name] = provider
			if w.ZoneID == nil {
				w.ZoneID = map[string]string{}
			}
			w.ZoneID[name] = zoneID
			// D2: only names handed to an active move's destination use WaitAt
			// against the destination zone's assigned nameservers; every other
			// DNS-01 order (including released routes) keeps Wait unchanged.
			if !f.released {
				if w.WaitAtZone == nil {
					w.WaitAtZone = map[string]bool{}
				}
				w.WaitAtZone[name] = true
			}
		} else {
			delete(w.WaitAtZone, name)
		}
	}
}

func pinZone(out map[Holder]*want, domain, provider, zoneID string) {
	if provider == "" || zoneID == "" {
		return
	}
	for _, w := range out {
		if w.Provider[domain] == provider {
			if w.ZoneID == nil {
				w.ZoneID = map[string]string{}
			}
			w.ZoneID[domain] = zoneID
		}
	}
}

// place puts a route's domain on server under the certificate that serves it there:
// a shared one that covers it and serves its project, as certificate.Serving picks,
// whose names its provider's zones hold, and otherwise the server's own, through a
// provider that holds its zone and proves its project's names.
func (m *Manager) place(out map[Holder]*want, shared []certificate.Shared, specs map[string]*resourcev1.DnsProvider, domain, project, server string, panels []string, published string) {
	if c, ok := certificate.Serving(shared, domain, project, server, m.controlServer(), panels); ok {
		p := specs[c.Spec.GetDnsProvider()]
		if p == nil || certificate.Outside(c.Spec.GetDomains(), p.GetZones()) != "" {
			return
		}
		w := out[c.ID]
		if w == nil {
			w = &want{Holder: c.ID, Name: c.Name, Shared: true, Names: c.Spec.GetDomains(), Provider: map[string]string{}, ZoneID: map[string]string{}, Projects: map[string]bool{}, Serves: map[string][]string{}}
			for _, n := range w.Names {
				w.Provider[n] = c.Spec.GetDnsProvider()
			}
			out[c.ID] = w
			for _, n := range w.Names {
				followHolder(out, c.ID, n, follow{sharedCert: c.ID, pinned: c.Spec.GetDnsProvider()})
			}
		}
		w.Servers = append(w.Servers, server)
		w.Projects[project] = true
		w.Serves[server] = append(w.Serves[server], domain)
		return
	}
	provider := certificate.ProvingProvider(specs, domain, project, published)
	if provider == "" {
		return
	}
	w := out[server]
	if w == nil {
		w = &want{Holder: server, Name: server, Provider: map[string]string{}, ZoneID: map[string]string{}, Projects: map[string]bool{}, Serves: map[string][]string{}}
		out[server] = w
	}
	w.Projects[project] = true
	if len(w.Names) >= certificate.MaxNames && !slices.Contains(w.Names, domain) {
		return
	}
	w.Names = append(w.Names, domain)
	w.Provider[domain] = provider
	w.Servers = []string{server}
	w.Serves[server] = append(w.Serves[server], domain)
}

// placeFleet puts a fleet route's domain on server under its own certificate,
// issued once for every server that serves it, unless a shared one covers it there
// (ADR 0120). provider is what certificate.RouteProof picked. With none, a
// certificate already issued stays wanted, with no provider to renew through,
// so every server keeps it until it ends (ADR 0138).
func (m *Manager) placeFleet(out map[Holder]*want, shared []certificate.Shared, specs map[string]*resourcev1.DnsProvider, domain, project, server string, panels []string, provider string, kept bool) {
	if _, ok := certificate.Serving(shared, domain, project, server, m.controlServer(), panels); ok {
		m.place(out, shared, specs, domain, project, server, panels, provider)
		return
	}
	if provider == "" && !kept {
		return
	}
	h := certificate.FleetHolder(domain)
	w := out[h]
	if w == nil {
		w = &want{Holder: h, Name: domain, Names: []string{domain}, Provider: map[string]string{domain: provider}, ZoneID: map[string]string{}, Projects: map[string]bool{}, Serves: map[string][]string{}}
		out[h] = w
	}
	w.Projects[project] = true
	w.Servers = append(w.Servers, server)
	w.Serves[server] = append(w.Serves[server], domain)
}

// Tick orders what's due, renews what's in its window, and forgets what's no
// longer wanted, then gives each server what it needs, and revokes the keys of
// servers that are gone.
func (m *Manager) Tick(ctx context.Context) error {
	m.working.Lock()
	defer m.working.Unlock()
	if dnsproviders.CheckWrites(ctx, m.DB) == nil {
		m.once.Do(func() { m.cleanupNoted(ctx) })
	}
	// What a compromised server had goes first, whatever else this tick can do.
	m.revokeCompromised(ctx)
	wanted, zones, err := m.wants(ctx)
	if err != nil {
		return err
	}
	return m.tick(ctx, wanted, zones)
}

// tick is Tick for what's wanted.
func (m *Manager) tick(ctx context.Context, wanted map[Holder]*want, zones map[string][]string) error {
	var st map[string]*held
	var ledger map[string][]countedIssuance
	var gv map[string]*given
	var live map[string]string
	var compromised map[string]bool
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if st, err = states(ctx, tx); err != nil {
			return err
		}
		if gv, err = givenKeys(ctx, tx); err != nil {
			return err
		}
		if live, err = liveServers(ctx, tx); err != nil {
			return err
		}
		if compromised, err = compromisedOf(ctx, tx, gv, live); err != nil {
			return err
		}
		ledger, err = issuances(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	now := m.now()
	retried := m.takeRetryDomains()
	renewNow := m.takeRenewHolders()
	m.markGone(gv, st, live, compromised)
	holders := make([]Holder, 0, len(wanted))
	for h := range wanted {
		holders = append(holders, h)
	}
	slices.Sort(holders)
	for _, h := range holders {
		w, s := wanted[h], st[h]
		if s == nil {
			s = &held{}
			st[h] = s
		}
		s.RecentOrders = pruneRecentOrders(s.RecentOrders, now)
		if req := renewNow[h]; req.id != "" && s.RenewID != req.id {
			s.Next = time.Time{}
			s.RenewAt = time.Time{}
			s.LastOrder = time.Time{}
			s.Rekey = true
			s.RenewID = req.id
		}
		m.checkWindow(ctx, h, s, now)
		followed := false
		if len(retried) > 0 && slices.ContainsFunc(w.Names, func(n string) bool { return nameRetried(retried, n) }) {
			droppedRetry := slices.ContainsFunc(s.Dropped, func(n string) bool { return nameRetried(retried, n) })
			waiting := now.Before(s.Next) || (droppedRetry && now.Before(s.LastOrder.Add(orderEvery)))
			need := 1
			if droppedRetry && len(w.Names) > 1 {
				need = 2
			}
			underHourlyLimit := len(s.RecentOrders)+need <= maxTriesPerHour
			cooldownPassed := s.RetryClearedAt.IsZero() || !now.Before(s.RetryClearedAt.Add(retryClearCooldown))
			if (s.Failures > 0 || droppedRetry) && waiting && underHourlyLimit && cooldownPassed {
				m.followDelegation(ctx, w)
				followed = true
				switched := slices.ContainsFunc(w.Names, func(n string) bool {
					if !nameRetried(retried, n) {
						return false
					}
					failed := s.FailedProviders[n]
					cur := w.Provider[n]
					return len(failed) > 0 && cur != "" && !slices.Contains(failed, cur)
				})
				if switched {
					// D1/K1: keep Failures intact so backoff keeps doubling if the
					// new side fails too; bypass the current wait only toward a
					// provider that hasn't failed since the last success, while
					// honoring backoff's 5-tries-per-hour promise and a 1-hour
					// per-holder cooldown backstop.
					s.Next = time.Time{}
					if droppedRetry {
						s.LastOrder = time.Time{}
					}
					s.RetryClearedAt = now
				}
			}
		}
		due := dueNow(s, w.Names, now)
		// Each renewal asks public DNS again which provider proves a moving or
		// released single-domain route (ADR 0138).
		if due && !followed {
			m.followDelegation(ctx, w)
		}
		if name := w.unproven(); name != "" {
			s.WeeklyWait = nil
			s.Message = unprovenMessage(name, w.Prover[name], w.Follow[name].released)
			continue
		} else if strings.HasPrefix(s.Message, unprovenPrefix) {
			s.Message = ""
		}
		if !due {
			if s.Rekey || !now.Before(s.Next) {
				s.WeeklyWait = nil
			}
			continue
		}
		// A key a server that's gone had is replaced whatever the week's count.
		s.WeeklyWait = nil
		if wait := atCap(ledger, w.Names, now); wait != nil && !s.Rekey {
			s.WeeklyWait = wait
			continue
		}
		m.issue(ctx, w, s, zones, ledger, gv)
	}
	// What's no longer wanted goes, with its key, kept apart where a server had it
	// until it's revoked or ends.
	var gone []Holder
	for h := range st {
		if wanted[h] == nil {
			gone = append(gone, h)
		}
	}
	if err := m.DB.Update(ctx, func(tx *store.Tx) error {
		for _, h := range gone {
			if err := retire(ctx, tx, gv, h, st[h].Serial); err != nil {
				return err
			}
			delete(st, h)
			if err := tx.DeleteSetting(ctx, issuedSetting(h)); err != nil {
				return err
			}
		}
		if err := pruneGiven(ctx, tx, gv, now); err != nil {
			return err
		}
		if err := putJSON(ctx, tx, issuancesSetting, prune(ledger, now)); err != nil {
			return err
		}
		if err := m.forgetRemoved(ctx, tx); err != nil {
			return err
		}
		if err := putJSON(ctx, tx, givenSetting, gv); err != nil {
			return err
		}
		return putJSON(ctx, tx, stateSetting, st)
	}); err != nil {
		return err
	}
	m.deliver(ctx, wanted, st)
	m.revokeDue(ctx, wanted, st)
	return nil
}

// unproven is a name of w that no provider proves now, as a fleet certificate
// kept while its route's DNS has no provider to prove it.
func (w *want) unproven() string {
	if w.OwnerDNS {
		return ""
	}
	for _, n := range w.Names {
		if w.Provider[n] == "" {
			return n
		}
	}
	return ""
}

const unprovenPrefix = "Can't renew "

// unprovenMessage says why a kept fleet certificate can't renew, and the fix
// that applies: the connection the route names, and, for a released domain,
// Renew through (R2).
func unprovenMessage(name, prover string, released bool) string {
	out := unprovenPrefix + name + ": no connected DNS provider proves it for its project now, so the current certificate stays in use until it ends. "
	switch {
	case prover == "":
		out += "Connect the DNS provider for its zone under Integrations, naming its project"
	case released:
		out += "Add its project to " + prover + " under Integrations, or choose Renew through in Traffic path"
	default:
		out += "Add its project to " + prover + " under Integrations"
	}
	return out
}

// liveServers are the servers that may connect, in the store and not revoked, with
// their names, by ID.
func liveServers(ctx context.Context, tx *store.Tx) (map[string]string, error) {
	servers, err := tx.ListServers(ctx)
	if err != nil {
		return nil, err
	}
	live := map[string]string{}
	for i := range servers {
		if servers[i].RevokedAt == nil {
			live[servers[i].ID] = servers[i].Name
		}
	}
	return live, nil
}

// compromisedOf are the servers that had a key and are gone, removed as servers
// that may be compromised (ADR 0090).
func compromisedOf(ctx context.Context, tx *store.Tx, gv map[string]*given, live map[string]string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, g := range gv {
		for _, s := range g.Servers {
			if _, ok := live[s]; ok {
				continue
			}
			if _, seen := out[s]; seen {
				continue
			}
			_, err := tx.GetSetting(ctx, store.SettingCompromised(s))
			switch {
			case errors.Is(err, store.ErrNotFound):
				out[s] = false
			case err != nil:
				return nil, err
			default:
				out[s] = true
			}
		}
	}
	return out, nil
}

// markGone takes each server that's gone off the keys it had, to be revoked, and
// has the holder of each key still in use order another at once (ADR 0088). A key
// a server removed as compromised had is revoked without waiting for that
// (ADR 0090).
func (m *Manager) markGone(gv map[string]*given, st map[string]*held, live map[string]string, compromised map[string]bool) {
	for serial, g := range gv {
		var gone []string
		g.Servers = slices.DeleteFunc(g.Servers, func(s string) bool {
			if _, ok := live[s]; ok {
				return false
			}
			gone = append(gone, s)
			return true
		})
		if len(gone) == 0 {
			continue
		}
		g.Gone = append(g.Gone, gone...)
		g.Compromised = g.Compromised || slices.ContainsFunc(gone, func(s string) bool { return compromised[s] })
		if s := st[g.Holder]; s != nil && s.Serial == serial {
			s.Rekey = true
		}
		m.logger().Warn("a server that had a certificate's key is gone, so the key is replaced and revoked", "servers", strings.Join(gone, ","), "holder", g.Holder, "serial", serial)
	}
}

// pruneGiven forgets the keys whose certificates have ended, as there's nothing
// left to revoke, with their kept copies.
func pruneGiven(ctx context.Context, tx *store.Tx, gv map[string]*given, now time.Time) error {
	for serial, g := range gv {
		if now.Before(g.NotAfter) {
			continue
		}
		if g.Retired {
			if err := tx.DeleteSetting(ctx, retiredSetting(serial)); err != nil {
				return err
			}
		}
		delete(gv, serial)
	}
	return nil
}

// dueNow says whether a holder's certificate, as s stands, is ordered now for names:
// never yet issued, a server that had its key gone, its names changed, one dropped,
// or time to renew. Attempts wait out backoff and the hourly limit. Name changes
// also wait an hour after the last order so routes coming and going preserve the CA's limits.
func dueNow(s *held, names []string, now time.Time) bool {
	due := s.Gen == 0 || s.Rekey || !slices.Equal(s.Wanted, names) || len(s.Dropped) > 0 || !now.Before(s.RenewAt)
	switch {
	case !due || now.Before(s.Next) || len(s.RecentOrders) >= maxTriesPerHour:
		return false
	case s.Gen > 0 && !s.Rekey && now.Before(s.LastOrder.Add(orderEvery)) && now.Before(s.RenewAt):
		return false
	}
	return true
}

// orderEvery is how often one holder's certificate is ordered again for names that
// changed, at most, droppedEvery how often for a name whose proof failed, and
// retryClearCooldown bounds DNS move side-change bypasses (D1, K1), and
// maxTriesPerHour bounds all attempts for a holder.
const (
	orderEvery         = time.Hour
	droppedEvery       = 24 * time.Hour
	retryClearCooldown = time.Hour
	maxTriesPerHour    = 5
)

const (
	// weeklyCap counts only certificates the CA issues for a registered domain
	// in a week. Dockwell leaves room under Let's Encrypt's 50 for Caddy and the
	// panel. Per-holder backoff and the five attempts per hour separately limit
	// failed orders to stay within Let's Encrypt's five failed validations per
	// hostname per hour.
	weeklyCap = 20
	orderWeek = 7 * 24 * time.Hour
)

// WeeklyWait says which registered domain is at the cap, which names used
// it, and when enough issuances age out for another attempt.
type WeeklyWait struct {
	Domain      string    `json:"domain"`
	Names       []string  `json:"names,omitempty"`
	RetryAt     time.Time `json:"retry_at"`
	IssuedCount uint32    `json:"issued_count"`
}

// Message describes the wait and, where visible, names the contributing certificates.
func (w *WeeklyWait) Message(showNames bool) string {
	fact := fmt.Sprintf("%d certificates issued for %s this week, reaching Dockwell's weekly limit.", w.IssuedCount, w.Domain)
	if showNames && len(w.Names) > 0 {
		fact += " Names on those certificates include " + strings.Join(w.Names, ", ") + "."
	}
	return fact + " This certificate has to wait. Dockwell retries automatically when a spot opens."
}

func weeklyWait(domain string, entries []countedIssuance, now time.Time) *WeeklyWait {
	if len(entries) < weeklyCap {
		return nil
	}
	var times []time.Time
	for _, o := range entries {
		if now.Sub(o.At) < orderWeek {
			times = append(times, o.At)
		}
	}
	if len(times) < weeklyCap {
		return nil
	}
	slices.SortFunc(times, time.Time.Compare)
	w := &WeeklyWait{Domain: domain, RetryAt: times[len(times)-weeklyCap].Add(orderWeek)}
	names := map[string]bool{}
	for _, o := range entries {
		if now.Sub(o.At) < orderWeek {
			w.IssuedCount++
			for _, n := range o.Names {
				names[n] = true
			}
		}
	}
	for n := range names {
		w.Names = append(w.Names, n)
	}
	slices.Sort(w.Names)
	return w
}

// registered is a name's registered domain, as Let's Encrypt counts its limits.
func registered(name string) string {
	host := strings.TrimPrefix(name, "*.")
	if r, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return r
	}
	return host
}

// atCap returns the wait for the first registered domain at its weekly limit.
func atCap(ledger map[string][]countedIssuance, names []string, now time.Time) *WeeklyWait {
	for _, n := range names {
		r := registered(n)
		if wait := weeklyWait(r, ledger[r], now); wait != nil {
			return wait
		}
	}
	return nil
}

// prune keeps the issuances of the last week.
func prune(ledger map[string][]countedIssuance, now time.Time) map[string][]countedIssuance {
	out := map[string][]countedIssuance{}
	for r, times := range ledger {
		for _, t := range times {
			if now.Sub(t.At) < orderWeek {
				out[r] = append(out[r], t)
			}
		}
	}
	return out
}

// countIssuance counts one issued certificate for each registered domain it covers.
func countIssuance(ledger map[string][]countedIssuance, names []string, now time.Time) {
	byDomain := map[string][]string{}
	for _, n := range names {
		r := registered(n)
		byDomain[r] = append(byDomain[r], n)
	}
	for r, domainNames := range byDomain {
		ledger[r] = append(ledger[r], countedIssuance{At: now, Names: domainNames})
	}
}

// forgetRemoved drops what an admin let servers that are gone have.
func (m *Manager) forgetRemoved(ctx context.Context, tx *store.Tx) error {
	confirmed, err := revision.KeysConfirmed(ctx, tx)
	if err != nil || len(confirmed) == 0 {
		return err
	}
	live, err := liveServers(ctx, tx)
	if err != nil {
		return err
	}
	var gone []string
	for s := range confirmed {
		if _, ok := live[s]; !ok {
			gone = append(gone, s)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	return revision.ForgetKeys(ctx, tx, gone...)
}

// checkWindow asks the CA when to renew what's issued, once a day, as ARI's window
// can move (RFC 9773).
func (m *Manager) checkWindow(ctx context.Context, h Holder, s *held, now time.Time) {
	if s.Gen == 0 || now.Before(s.WindowNext) {
		return
	}
	s.WindowNext = now.Add(24 * time.Hour)
	_, _, chainPEM, err := m.issuedParts(ctx, h)
	if err != nil {
		return
	}
	leaf := leafOf(chainPEM)
	if leaf == nil {
		return
	}
	start, end, retry, ok := m.renewalWindow(ctx, leaf)
	if retry > 0 {
		s.WindowNext = now.Add(max(retry, time.Hour))
	}
	if ok {
		s.RenewAt = windowAt(start, end)
	}
}

// issue orders w's certificate, records it on success, and backs off on failure. A
// name whose authorization fails is dropped, with why, and the rest ordered.
func (m *Manager) issue(ctx context.Context, w *want, s *held, zones map[string][]string, ledger map[string][]countedIssuance, gv map[string]*given) {
	now := m.now()
	names := slices.Clone(w.Names)
	// Wanted stays the names of what's issued until an order for these succeeds, so
	// a failed one is tried again.
	s.LastOrder = now
	s.RecentOrders = append(pruneRecentOrders(s.RecentOrders, now), now)
	record := func(at time.Time) {
		countIssuance(ledger, names, at)
	}
	var dropped []string
	got, err := m.orderFor(ctx, w, names, zones, record)
	retryAt := m.now()
	s.RecentOrders = pruneRecentOrders(s.RecentOrders, retryAt)
	var failed *authzFailed
	canDrop := errors.As(err, &failed) && len(failed.Names) < len(names) && len(s.RecentOrders) < maxTriesPerHour
	if canDrop && protectSharedDrop(w, s, failed.Names, now) {
		canDrop = false
	}
	if canDrop {
		dropped = failed.Names
		names = slices.DeleteFunc(names, func(n string) bool { return slices.Contains(dropped, n) })
		if wait := atCap(ledger, names, retryAt); wait != nil {
			s.WeeklyWait = wait
		} else {
			s.RecentOrders = append(s.RecentOrders, retryAt)
			got, err = m.orderFor(ctx, w, names, zones, record)
		}
	}
	prevRetryClearedAt := s.RetryClearedAt
	prevFailed := s.FailedProviders
	prevRecentOrders := s.RecentOrders
	prevRenewID := s.RenewID
	if err != nil {
		s.Failures++
		s.Message = sentence(err.Error())
		s.WaitingOn, s.Unchecked = waitingOn(err), w.unchecked
		s.Next = now.Add(backoff(s.Failures))
		if s.WeeklyWait != nil && s.Next.After(s.WeeklyWait.RetryAt) {
			s.WeeklyWait.RetryAt = s.Next
		}
		s.FailedProviders = addFailedProviders(s.FailedProviders, w, w.Names)
		m.logger().Warn("can't get a certificate by DNS; it tries again", "holder", w.Holder, "names", strings.Join(w.Names, ","), "again_in", s.Next.Sub(now).String(), "error", err.Error())
		return
	}
	defer clear(got.Key)
	start, end, hasWindow := time.Time{}, time.Time{}, false
	if leaf := leafOf([]byte(got.Chain)); leaf != nil {
		start, end, _, hasWindow = m.renewalWindow(ctx, leaf)
	}
	gen := s.Gen + 1
	err = m.DB.Update(ctx, func(tx *store.Tx) error {
		// The one it replaces is kept apart where a server had it.
		if err := retire(ctx, tx, gv, w.Holder, s.Serial); err != nil {
			return err
		}
		if err := putJSON(ctx, tx, givenSetting, gv); err != nil {
			return err
		}
		b, err := m.sealTo(ctx, tx, w.Holder, gen, got)
		if err != nil {
			return err
		}
		return tx.PutSetting(ctx, issuedSetting(w.Holder), b)
	})
	if err != nil {
		s.Failures++
		s.Message = sentence(err.Error())
		s.Next = now.Add(backoff(s.Failures))
		s.FailedProviders = addFailedProviders(s.FailedProviders, w, w.Names)
		return
	}
	at := renewAt(got, start, end, hasWindow)
	*s = held{
		Gen: gen, Names: got.Names, Wanted: slices.Clone(w.Names), Serial: got.Serial, NotAfter: got.NotAfter, IssuedAt: got.IssuedAt,
		RenewAt: at, WindowNext: now.Add(24 * time.Hour), LastOrder: now, RecentOrders: prevRecentOrders, RenewID: prevRenewID,
	}
	s.Proof = "dns"
	if w.OwnerDNS {
		s.Proof = "http-01"
		s.Unchecked = w.unchecked
	}
	if len(dropped) > 0 {
		// What failed is tried again once a day, with the rest, as a new order.
		s.Dropped = dropped
		s.Message = fmt.Sprintf("Issued without %s: %s", strings.Join(dropped, ", "), sentence(failed.Err.Error()))
		s.Next = now.Add(droppedEvery)
		s.FailedProviders = mergeFailedProviders(prevFailed, w, dropped)
		s.RetryClearedAt = prevRetryClearedAt
	}
	m.logger().Info("got a certificate by DNS", "holder", w.Holder, "names", strings.Join(got.Names, ","), "until", got.NotAfter.Format(time.DateOnly))
}

// apiOf reaches the API of the saved provider called name.
func (m *Manager) apiOf(ctx context.Context, name string) (dnsproviders.API, error) {
	if m.ProviderAPI != nil {
		return m.ProviderAPI(ctx, name)
	}
	p, err := m.DNS.Named(ctx, name)
	if err != nil {
		return nil, err
	}
	tok, err := m.DNS.TokenFor(ctx, p)
	if err != nil {
		return nil, err
	}
	return m.DNS.APIFor(p.Spec.GetProvider(), tok)
}

// addFailedProviders records the provider that tried each name in names into
// prev, preserving providers that already failed earlier in this streak (K1).
func addFailedProviders(prev map[string][]string, w *want, names []string) map[string][]string {
	out := make(map[string][]string, len(prev)+len(names))
	for k, v := range prev {
		out[k] = slices.Clone(v)
	}
	for _, n := range names {
		if p := w.Provider[n]; p != "" && !slices.Contains(out[n], p) {
			out[n] = append(out[n], p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeFailedProviders carries forward prior failed providers only for names
// that were dropped again, adding the provider that just failed for each (K1).
func mergeFailedProviders(prev map[string][]string, w *want, dropped []string) map[string][]string {
	out := make(map[string][]string, len(dropped))
	for _, n := range dropped {
		list := slices.Clone(prev[n])
		if p := w.Provider[n]; p != "" && !slices.Contains(list, p) {
			list = append(list, p)
		}
		if len(list) > 0 {
			out[n] = list
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// pruneRecentOrders keeps a holder's order attempts from the last hour.
func pruneRecentOrders(times []time.Time, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range times {
		if now.Sub(t) < time.Hour {
			out = append(out, t)
		}
	}
	return out
}

// orderFor reaches each provider names need, in the zones it was saved with alone,
// and orders.
func (m *Manager) orderFor(ctx context.Context, w *want, names []string, saved map[string][]string, onIssued func(time.Time)) (*issued, error) {
	s := &solver{
		m:           m,
		providers:   map[string]dnsproviders.API{},
		guarded:     map[string]dnsproviders.Guarded{},
		guardedKind: map[string]string{},
		zones:       map[string][]dnsproviders.Zone{},
		pinnedZones: w.ZoneID,
		waitAtZone:  w.WaitAtZone,
	}
	if w.OwnerDNS {
		if m.HTTP01 == nil {
			return nil, errors.New("HTTP-01 is unavailable")
		}
		s.http01 = m.HTTP01
		w.unchecked = nil
		s.unchecked = func(ip string) { w.unchecked = append(w.unchecked, ip) }
	}
	for _, name := range names {
		if w.OwnerDNS {
			break
		}
		p := w.Provider[name]
		if s.providers[p] != nil || s.guarded[p] != nil {
			continue
		}
		if m.DNS != nil && m.ProviderAPI == nil {
			conn, err := m.DNS.Named(ctx, p)
			if err != nil {
				return nil, err
			}
			if dnsprovider.IsGuarded(conn.Spec.GetProvider()) {
				g, err := m.DNS.OpenGuarded(dnsproviders.WithShare(ctx, dnsproviders.ShareDNS01), conn)
				if err != nil {
					return nil, err
				}
				s.guardedKind[p] = conn.Spec.GetProvider()
				var hosts []string
				for _, domain := range names {
					if w.Provider[domain] == p {
						hosts = append(hosts, strings.TrimPrefix(domain, "*."))
					}
				}
				zs, err := dnsproviders.ZonesFor(dnsproviders.WithShare(ctx, dnsproviders.ShareDNS01), g, hosts)
				if err != nil {
					return nil, err
				}
				s.guarded[p] = g
				for _, z := range zs {
					if saved[p] == nil || slices.Contains(saved[p], z.Name) {
						s.zones[p] = append(s.zones[p], z)
					}
				}
				continue
			}
		}
		api, err := m.apiOf(ctx, p)
		if err != nil {
			return nil, err
		}
		reached, err := api.Zones(ctx)
		if err != nil {
			return nil, err
		}
		allowed := saved[p]
		var zones []dnsproviders.Zone
		for _, z := range reached {
			if allowed == nil || slices.Contains(allowed, z.Name) {
				zones = append(zones, z)
			}
		}
		s.providers[p], s.zones[p] = api, zones
	}
	c, err := m.client(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, orderTimeout)
	defer cancel()
	return m.order(ctx, c, names, func(name string) string { return w.Provider[name] }, s, onIssued)
}

// orderTimeout bounds one order: its records' propagation and the CA's checks.
const orderTimeout = 5 * time.Minute

// backoff is how long after its nth failure a holder waits: from 2 minutes, doubling
// to 6 hours, so no more than 5 tries an hour, under Let's Encrypt's limit on failed
// validations.
func backoff(failures int) time.Duration {
	d := 2 * time.Minute
	for i := 1; i < failures && d < 6*time.Hour; i++ {
		d *= 2
	}
	return min(d, 6*time.Hour)
}

func leafOf(chain []byte) *x509.Certificate {
	b, _ := pem.Decode(chain)
	if b == nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}

func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func noteChallenge(ctx context.Context, tx *store.Tx, n noted) error {
	list, err := journal(ctx, tx)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, func(o noted) bool {
		// A retry without an ID cannot retire a previously confirmed
		// receipt. Distinct confirmed IDs each need their own cleanup.
		return (o.ID == "" || o.ID == n.ID) && o.Provider == n.Provider && o.ZoneID == n.ZoneID && o.Name == n.Name && o.Value == n.Value
	})
	return putJSON(ctx, tx, journalSetting, append(list, n))
}

func (n noted) matches(o noted) bool {
	return n.Provider == o.Provider && n.ZoneID == o.ZoneID && n.Name == o.Name &&
		n.Value == o.Value && n.ID == o.ID && n.At.Equal(o.At)
}

func forgetChallenge(ctx context.Context, tx *store.Tx, n noted) error {
	list, err := journal(ctx, tx)
	if err != nil {
		return err
	}
	list = slices.DeleteFunc(list, n.matches)
	return putJSON(ctx, tx, journalSetting, list)
}

// removeChallenge never infers ownership from a proof value after a lost
// response. A later record at the same name may belong to someone else.
func (m *Manager) removeChallenge(ctx context.Context, api dnsproviders.API, n noted) error {
	return dnsproviders.WithLeases(ctx, m.DB, n.Provider, n.ZoneID, []dnsproviders.RRSet{{Name: n.Name, Type: "TXT"}}, func(ctx context.Context, lease *dnsproviders.Leases) error {
		zone := dnsproviders.Zone{ID: n.ZoneID, Name: n.Zone}
		if n.ID != "" && api != nil {
			// A second cleanup must not reuse a retired receipt. Hetzner
			// assigns the same ID to a later, identical proof.
			var active bool
			err := lease.Commit(ctx, func(tx *store.Tx) error {
				list, err := journal(ctx, tx)
				active = slices.ContainsFunc(list, n.matches)
				return err
			})
			if err != nil || !active {
				return err
			}
			matches, err := dnsproviders.OwnsChallenge(ctx, api, zone, n.ID, n.Name, n.Value)
			if err != nil {
				return err
			}
			if matches {
				if err := api.Delete(ctx, zone, n.ID); err != nil {
					return err
				}
			}
		}
		return lease.Commit(ctx, func(tx *store.Tx) error { return forgetChallenge(ctx, tx, n) })
	})
}

// cleanupNoted reconciles a crash mid-order using only confirmed record IDs.
func (m *Manager) cleanupNoted(ctx context.Context) {
	var list []noted
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		list, err = journal(ctx, tx)
		return err
	}); err != nil || len(list) == 0 {
		return
	}
	for _, n := range list {
		api, err := m.apiOf(ctx, n.Provider)
		if err != nil && !errors.Is(err, dnsproviders.ErrNoProvider) {
			continue
		}
		if err := m.removeChallenge(ctx, api, n); err != nil {
			m.logger().Warn("Dockwell couldn't remove a challenge record after a restart. Check the record at the provider", "name", n.Name, "error", err.Error())
		}
	}
}

// errNotIssued is a holder with no certificate yet.
var errNotIssued = errors.New("no certificate yet")

// issuedParts opens holder's certificate: its key, names and chain.
func (m *Manager) issuedParts(ctx context.Context, holder Holder) (key []byte, names []string, chain []byte, err error) {
	err = m.DB.View(ctx, func(tx *store.Tx) error {
		st, err := states(ctx, tx)
		if err != nil {
			return err
		}
		s := st[holder]
		if s == nil || s.Gen == 0 {
			return errNotIssued
		}
		c, err := m.loadIssued(ctx, tx, holder, s.Gen)
		if err != nil {
			return err
		}
		if c == nil {
			return errNotIssued
		}
		key, names, chain = c.Key, c.Names, []byte(c.Chain)
		return nil
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the certificate of %s: %w", holder, err)
	}
	return key, names, chain, nil
}

// sharedDropProtectMargin is how close to expiry a shared certificate must get
// before partial-order fallback may drop a previously covered failing name so
// the remaining names are not stranded on an expired certificate (U2).
const sharedDropProtectMargin = 72 * time.Hour

// protectSharedDrop reports whether partial-order fallback must refuse to drop
// failedNames from a shared certificate holder: true only while the currently
// issued certificate is still valid with at least sharedDropProtectMargin left
// and already covers at least one failing name (W2, U2).
func protectSharedDrop(w *want, s *held, failedNames []string, now time.Time) bool {
	if (!w.Shared && !strings.HasPrefix(w.Holder, "crt_")) || s.NotAfter.IsZero() || !now.Before(s.NotAfter.Add(-sharedDropProtectMargin)) {
		return false
	}
	for _, fn := range failedNames {
		if slices.ContainsFunc(s.Names, func(cur string) bool { return strings.EqualFold(cur, fn) }) {
			return true
		}
	}
	return false
}

// Standing is where one certificate by DNS stands, for the API: nothing secret.
type Standing struct {
	// Holder is a shared certificate's ID, crt_…, or a server's, srv_…, for its own.
	Holder     Holder
	Name       string
	Names      []string
	Dropped    []string
	Provider   string
	Issued     bool
	Failed     bool
	NotAfter   time.Time
	Message    string
	Next       time.Time
	WeeklyWait *WeeklyWait
	// Projects are those whose routes it serves.
	Projects []string
}

// FleetExpiry returns the expiry of the certificate currently held for domain.
func (m *Manager) FleetExpiry(ctx context.Context, domain string) (time.Time, error) {
	var expiry time.Time
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		all, err := states(ctx, tx)
		if s := all[certificate.FleetHolder(domain)]; s != nil {
			expiry = s.NotAfter
		}
		return err
	})
	return expiry, err
}

// WeeklyWaits says which routes are waiting for the weekly cap on each server.
func (m *Manager) WeeklyWaits(ctx context.Context) (map[string]map[string]*WeeklyWait, error) {
	var blocked map[string]*held
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		blocked, err = states(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	for h, s := range blocked {
		if s == nil || s.WeeklyWait == nil {
			delete(blocked, h)
		}
	}
	if len(blocked) == 0 {
		return nil, nil
	}
	wanted, _, err := m.wants(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]*WeeklyWait{}
	for h, s := range blocked {
		if w := wanted[h]; w != nil {
			for server, domains := range w.Serves {
				if out[server] == nil {
					out[server] = map[string]*WeeklyWait{}
				}
				for _, domain := range domains {
					out[server][domain] = s.WeeklyWait
				}
			}
		}
	}
	return out, nil
}

// List says where each certificate by DNS stands: those wanted now, issued or not.
func (m *Manager) List(ctx context.Context) ([]Standing, error) {
	wanted, _, err := m.wants(ctx)
	if err != nil {
		return nil, err
	}
	var st map[string]*held
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		st, err = states(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	now := m.now()
	out := make([]Standing, 0, len(wanted))
	for h, w := range wanted {
		s := st[h]
		if s == nil {
			s = &held{}
		}
		providers := map[string]bool{}
		for _, n := range w.Names {
			providers[w.Provider[n]] = true
		}
		var names []string
		for p := range providers {
			names = append(names, p)
		}
		slices.Sort(names)
		var projects []string
		for p := range w.Projects {
			projects = append(projects, p)
		}
		slices.Sort(projects)
		one := Standing{Holder: h, Name: w.Name, Names: w.Names, Dropped: slices.Clone(s.Dropped), Provider: strings.Join(names, ", "), Message: s.Message, Projects: projects}
		switch {
		case s.Gen > 0 && now.Before(s.NotAfter):
			one.Issued, one.NotAfter, one.Next = true, s.NotAfter, s.RenewAt
			if s.Message != "" {
				one.Next = s.Next
			}
		case s.Message != "":
			one.Failed, one.Next = true, s.Next
		default:
			one.Next = s.Next
		}
		if s.WeeklyWait != nil {
			one.WeeklyWait = s.WeeklyWait
			one.Failed = false
			one.Message = s.WeeklyWait.Message(true)
			one.Next = s.WeeklyWait.RetryAt
		}
		out = append(out, one)
	}
	slices.SortFunc(out, func(a, b Standing) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}
