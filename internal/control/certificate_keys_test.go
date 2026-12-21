// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	logapi "github.com/dockwell/dockwell/internal/control/logs"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// dnsStand is a service on a server, its environment and project, for routes
// proven by DNS.
type dnsStand struct {
	f              *fullServer
	ing            *routesInMemory
	b              *browser
	person, script dockwellv1connect.ChangeServiceClient
	env, project   string
	server         string
}

func newDNSStand(t *testing.T) *dnsStand {
	t.Helper()
	return newDNSStandWith(t, nil)
}

// newDNSStandWith is newDNSStand, with prepare run on the control plane before its
// server joins.
func newDNSStandWith(t *testing.T, prepare func(*fullServer)) *dnsStand {
	t.Helper()
	return newDNSStandOn(t, store.SQLite, prepare)
}

// newDNSStandOn is newDNSStandWith, its control plane on backend.
func newDNSStandOn(t *testing.T, backend store.Backend, prepare func(*fullServer)) *dnsStand {
	t.Helper()
	f := startFullConfig(t, backend, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(c *Config) {
		c.ManualAlerts = false
	})
	if prepare != nil {
		prepare(f)
	}
	b := signedIn(t, f)
	ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
	f.addServerWith(t, func() []resource.Type { return []resource.Type{&host.Driver{}, &route.Driver{Ingress: ing}} })
	s := &dnsStand{f: f, ing: ing, b: b, person: changeClient(b, b.origin)}
	token := createToken(t, b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_WRITE)
	s.script = changeClient(bearer{token: token, rt: b.client.Transport}, b.origin)
	first := importCompose(t, dockwellv1connect.NewComposeServiceClient(b, b.origin, connect.WithProtoJSON()), "services:\n  web:\n    image: ghcr.io/acme/shop:1.4\n", nil, false)
	if got := apply(t, s.person, first); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the service: %v", got)
	}
	s.env = first.GetPlan().GetResources()[0].GetResource().GetScope()
	s.server = first.GetPlan().GetServers()[0].GetServerId()
	_ = f.store.View(t.Context(), func(tx *store.Tx) error {
		e, err := tx.GetResourceByID(t.Context(), s.env)
		if err == nil {
			s.project = e.Scope
		}
		return err
	})
	return s
}

func (s *dnsStand) route(name, domain string) *dockwellv1.Edit {
	return &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: name},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{Domain: domain, Service: "web", Port: 8080, Proof: route.ProofDNS}}},
	}
}

func (s *dnsStand) confirmed(t *testing.T) map[string]map[string]bool {
	t.Helper()
	var out map[string]map[string]bool
	if err := s.f.store.View(t.Context(), func(tx *store.Tx) error {
		var err error
		out, err = revision.KeysConfirmed(t.Context(), tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// applyWithPasskey applies ch as the person, with a passkey for it.
func (s *dnsStand) applyWithPasskey(t *testing.T, ch *dockwellv1.Change) error {
	t.Helper()
	proof := rootProof(t, s.b, ch)
	_, err := s.person.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint(), Proof: proof}))
	return err
}

func keyAccess(ch *dockwellv1.Change) []*dockwellv1.HostAccess {
	var out []*dockwellv1.HostAccess
	for _, r := range ch.GetPlan().GetResources() {
		for _, a := range r.GetHostAccess() {
			if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_KEY {
				out = append(out, a)
			}
		}
	}
	return out
}

// The first time a route proven by DNS would take a certificate's key to a server,
// the plan says so, no token applies it, and an admin confirms it with a passkey,
// kept once the change is taken; after that, the server's next names need no one.
// A name no provider proves is refused (ADR 0088).
func TestTheFirstKeyToAServerTakesAnAdminsPasskey(t *testing.T) {
	t.Parallel()
	s := newDNSStand(t)

	// A name no provider proves can get no certificate by DNS, so the plan says
	// what to connect.
	_, err := s.script.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Serve early by DNS", Edits: []*dockwellv1.Edit{s.route("early", "early.example.com")}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "no DNS provider proves it") {
		t.Errorf("a name no provider proves: %v", err)
	}

	apply(t, s.person, propose(t, s.person, "Cloudflare", dnsEdit("cloudflare", &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{s.project}})))
	ch := propose(t, s.script, "Serve app by DNS", s.route("www", "app.example.com"))
	access := keyAccess(ch)
	if len(access) != 1 || access[0].GetPath() != "app.example.com" || access[0].GetAddress() != s.server || access[0].GetDetail() != "" {
		t.Fatalf("the plan names %v, want the first key to the server", access)
	}
	if _, err := s.script.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()})); reasonOf(err) != "needs_session" {
		t.Errorf("a token applied the first key to a server: %v", err)
	}
	if _, err := s.person.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "passkey") {
		t.Fatalf("an admin applied the first key without a passkey: %v", err)
	}
	if c := s.confirmed(t); len(c) != 0 {
		t.Fatalf("a refused apply let a server have keys: %v", c)
	}

	// The engine refuses a plan gone out of date, passkey or not, and nothing is
	// kept of it.
	apply(t, s.person, propose(t, s.person, "Serve app by HTTP", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: "www"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{Domain: "app.example.com", Service: "web", Port: 8080}}},
	}))
	if err := s.applyWithPasskey(t, ch); err == nil {
		t.Fatal("an out-of-date plan applied")
	}
	if c := s.confirmed(t); len(c) != 0 {
		t.Fatalf("a plan the engine refused let a server have keys: %v", c)
	}

	ch = propose(t, s.person, "Serve app by DNS", s.route("www", "app.example.com"))
	w := watch(t, s.person, ch.GetId())
	if err := s.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the route: %v", got)
	}
	if c := s.confirmed(t); len(c) != 1 || len(c[s.server]) != 1 || !c[s.server][s.server] {
		t.Errorf("the confirmed keys are %v, want %s's own", c, s.server)
	}

	// The server's next name proven by DNS asks no one.
	next := propose(t, s.script, "Serve shop by DNS", s.route("shop", "shop.example.com"))
	if a := keyAccess(next); len(a) != 0 {
		t.Errorf("a second name on a confirmed server asks for its key again: %v", a)
	}
	if got := apply(t, s.script, next); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Errorf("a token's second name on a confirmed server: %v", got)
	}
}

// A shared certificate's key going to a server is confirmed for that certificate,
// whatever else the server has, and the plan names the certificate's names; and a
// shared certificate names nothing outside its provider's zones, whose token writes
// there alone (ADR 0088).
func TestASharedCertificatesKeyTakesItsOwnPasskey(t *testing.T) {
	t.Parallel()
	s := newDNSStand(t)
	apply(t, s.person, propose(t, s.person, "Cloudflare", dnsEdit("cloudflare", &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{s.project}})))
	certificate := func(name string, domains ...string) *dockwellv1.Edit {
		return &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "certificate", Name: name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: &resourcev1.DnsCertificate{Domains: domains, DnsProvider: "cloudflare", Projects: []string{s.project}}}},
		}
	}
	_, err := s.person.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Outside", Edits: []*dockwellv1.Edit{certificate("outside", "*.example.com", "app.example.net")}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "app.example.net") {
		t.Errorf("a certificate named a name outside its provider's zones: %v", err)
	}
	if got := apply(t, s.person, propose(t, s.person, "Wildcard", certificate("wild", "*.example.com", "example.com"))); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the wildcard: %v", got)
	}
	var wild string
	if err := s.f.store.View(t.Context(), func(tx *store.Tx) error {
		saved, err := tx.ListKind(t.Context(), "certificate")
		for _, r := range saved {
			if r.Name == "wild" {
				wild = r.ID
			}
		}
		return err
	}); err != nil || wild == "" {
		t.Fatalf("the wildcard's ID: %v", err)
	}
	// The server may have its own certificate's key, and no other.
	if err := s.f.store.Update(t.Context(), func(tx *store.Tx) error {
		return revision.ConfirmKeys(t.Context(), tx, map[string][]string{s.server: {s.server}})
	}); err != nil {
		t.Fatal(err)
	}

	ch := propose(t, s.script, "Serve api by DNS", s.route("api", "api.example.com"))
	access := keyAccess(ch)
	if len(access) != 1 || access[0].GetAddress() != wild || access[0].GetDetail() != "*.example.com, example.com" {
		t.Fatalf("the plan names %v, want the wildcard's key, %s, to the server, by its names", access, wild)
	}
	if _, err := s.script.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()})); reasonOf(err) != "needs_session" {
		t.Errorf("a token sent a shared certificate's key to a server: %v", err)
	}
	ch = propose(t, s.person, "Serve api by DNS", s.route("api", "api.example.com"))
	w := watch(t, s.person, ch.GetId())
	if err := s.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	waitWatch(t, w)
	if c := s.confirmed(t); !c[s.server][wild] || !c[s.server][s.server] {
		t.Errorf("the confirmed keys are %v, want the wildcard's beside the server's own", c)
	}
}

// A route proven by DNS, through a provider that proves its project's names, is on
// its server's own certificate, which ListCertificates names for the server, and
// says where it stands, never its key; to those who read its project alone (ADR
// 0088).
func TestAServersOwnCertificateIsListed(t *testing.T) {
	t.Parallel()
	s := newDNSStand(t)
	apply(t, s.person, propose(t, s.person, "Cloudflare", dnsEdit("cloudflare", &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{s.project}})))
	ch := propose(t, s.person, "Serve app by DNS", s.route("www", "app.example.com"))
	w := watch(t, s.person, ch.GetId())
	if err := s.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	waitWatch(t, w)
	dc := dockwellv1connect.NewDomainServiceClient(s.b, s.b.origin, connect.WithProtoJSON())
	list := func() []*dockwellv1.CertificateInfo {
		t.Helper()
		listed, err := dc.ListCertificates(t.Context(), connect.NewRequest(&dockwellv1.ListCertificatesRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		return listed.Msg.GetCertificates()
	}
	server := ch.GetPlan().GetServers()[0]
	c := list()
	if len(c) != 1 || c[0].GetId() != server.GetServerId() || c[0].GetName() != server.GetServerName() || strings.Join(c[0].GetDomains(), ",") != "app.example.com" || c[0].GetDnsProvider() != "cloudflare" {
		t.Fatalf("listed %v", c)
	}
	if st := c[0].GetState(); st != dockwellv1.CertificateState_CERTIFICATE_STATE_PENDING && st != dockwellv1.CertificateState_CERTIFICATE_STATE_FAILED {
		t.Errorf("a certificate no CA issued reads %v", st)
	}

	hold := aMember(t, s.f)
	hold(in("prj_somewhere", store.RoleDeveloper))
	if c := list(); len(c) != 0 {
		t.Errorf("a developer of another project lists %v", c)
	}
	hold(in(s.project, store.RoleViewer))
	if c := list(); len(c) != 1 {
		t.Errorf("a viewer of its project lists %v", c)
	}
	hold(in(store.Install, store.RoleViewer))
	if c := list(); len(c) != 1 {
		t.Errorf("a viewer of the install lists %v", c)
	}
}

// certLoader keeps each set an agent loads into its ingress, in order: the control
// plane's own delivery gives the agent its whole set too, an empty one for a server
// with none, whenever its tick finds the agent connected (#641).
type certLoader struct {
	mu   sync.Mutex
	sets [][]ingress.DNSCert
}

func (l *certLoader) PutCertificates(_ context.Context, certs []ingress.DNSCert) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sets = append(l.sets, certs)
	return len(certs), nil
}

func (l *certLoader) HearControlPlane(func() bool) {}

// An agent that loads certificates by DNS says so as it connects, and what the
// control plane gives it, sealed to its stream, opens there whole (ADR 0088).
func TestCertificatesReachAnAgentThatLoadsThem(t *testing.T) {
	t.Parallel()
	f := startFullConfig(t, store.SQLite, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(c *Config) {
		c.ManualAlerts = false
	})
	l := &certLoader{}
	f.certLoader = l
	f.addServerWith(t, nil)
	server := f.lastDocker.id.ServerID
	session, ok := f.agents.Session(server)
	if !ok || !session.LoadsCertificates() {
		t.Fatalf("the agent's session: %v, loads certificates %v", ok, ok && session.LoadsCertificates())
	}
	loaded, err := session.PutCertificates(t.Context(), []agentapi.Certificate{{
		ID: "crt_wild", Name: "wild", Names: []string{"*.example.com"}, Serves: []string{"api.example.com"}, Chain: []byte("CHAIN"), Key: []byte("KEY"),
	}})
	if err != nil || loaded != 1 {
		t.Fatalf("loaded %d: %v", loaded, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// The set it was sent arrived whole, whatever else the control plane's own
	// delivery gave the agent before or after it.
	whole := func(set []ingress.DNSCert) bool {
		return len(set) == 1 && set[0].Name == "wild" && string(set[0].Chain) == "CHAIN" && string(set[0].Key) == "KEY" &&
			slices.Equal(set[0].Serves, []string{"api.example.com"})
	}
	if !slices.ContainsFunc(l.sets, whole) {
		t.Errorf("the agent loaded %+v", l.sets)
	}
}

// A route left automatic is proven by DNS where HTTP can't reach its server, as
// behind a tunnel, and a provider proves its name: the plan says so, sends the
// server's first key with a passkey, and its certificate is wanted once applied.
// Where DNS points at the server, it's proven by HTTP, as before (ADR 0088).
func TestARouteLeftAutomaticBehindATunnelIsProvenByDNS(t *testing.T) {
	t.Parallel()
	s := newDNSStand(t)
	apply(t, s.person, propose(t, s.person, "Cloudflare", dnsEdit("cloudflare", &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, Projects: []string{s.project}})))
	automatic := func(name, domain string) *dockwellv1.Edit {
		return &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: s.env, Name: name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: &resourcev1.Route{Domain: domain, Service: "web", Port: 8080}}},
		}
	}
	s.ing.mu.Lock()
	s.ing.check = &resource.DomainCheck{State: resource.DomainElsewhere, Found: []string{"198.51.100.20"}}
	s.ing.mu.Unlock()
	ch := propose(t, s.person, "Serve app", automatic("www", "app.example.com"))
	if !slices.ContainsFunc(ch.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool {
		return n.GetReason() == "proof_by_dns" && strings.Contains(n.GetMessage(), "points elsewhere")
	}) {
		t.Errorf("the plan doesn't say it's proven by DNS: %v", ch.GetPlan().GetNotes())
	}
	if a := keyAccess(ch); len(a) != 1 || a[0].GetPath() != "app.example.com" {
		t.Fatalf("the plan names %v, want the first key to the server", a)
	}
	w := watch(t, s.person, ch.GetId())
	if err := s.applyWithPasskey(t, ch); err != nil {
		t.Fatal(err)
	}
	waitWatch(t, w)

	s.ing.mu.Lock()
	s.ing.check = &resource.DomainCheck{State: resource.DomainHere}
	s.ing.mu.Unlock()
	api := propose(t, s.script, "Serve api", automatic("api", "api.example.com"))
	if a := keyAccess(api); len(a) != 0 || slices.ContainsFunc(api.GetPlan().GetNotes(), func(n *dockwellv1.PlanNote) bool { return n.GetReason() == "proof_by_dns" }) {
		t.Errorf("a route whose DNS points here: %v, %v", a, api.GetPlan().GetNotes())
	}
	if got := apply(t, s.script, api); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the route by HTTP: %v", got)
	}

	var proofs map[string]string
	_ = s.f.store.View(t.Context(), func(tx *store.Tx) error {
		var err error
		proofs, err = revision.Proofs(t.Context(), tx)
		return err
	})
	if proofs[s.env+"/www"] != "dns" || proofs[s.env+"/api"] != "http" {
		t.Errorf("kept %v", proofs)
	}
	dc := dockwellv1connect.NewDomainServiceClient(s.b, s.b.origin, connect.WithProtoJSON())
	listed, err := dc.ListCertificates(t.Context(), connect.NewRequest(&dockwellv1.ListCertificatesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if c := listed.Msg.GetCertificates(); len(c) != 1 || strings.Join(c[0].GetDomains(), ",") != "app.example.com" {
		t.Errorf("wanted by DNS: %v", c)
	}
}
