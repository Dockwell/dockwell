// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type fakeAgent struct {
	mu    sync.Mutex
	loads bool
	fail  bool
	puts  [][]string
	// given are the certificates given, as given, to see their keys cleared.
	given []agentapi.Certificate
}

func (f *fakeAgent) LoadsCertificates() bool { return f.loads }

func (f *fakeAgent) PutCertificates(_ context.Context, certs []agentapi.Certificate) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return 0, errors.New("the stream went away")
	}
	var ids []string
	for i := range certs {
		c := &certs[i]
		if len(c.Key) == 0 || len(c.Chain) == 0 {
			ids = append(ids, c.ID+":empty")
			continue
		}
		ids = append(ids, c.ID)
	}
	f.puts = append(f.puts, ids)
	f.given = append(f.given, certs...)
	return len(certs), nil
}

type fakeAgents map[string]*fakeAgent

func (f fakeAgents) Connected() []string {
	var out []string
	for s := range f {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func (f fakeAgents) Loader(server string) (Loader, bool) {
	a, ok := f[server]
	return a, ok
}

// madeCertificate is a certificate for names from a made-up CA, with its key.
func madeCertificate(t *testing.T, names ...string) *issued {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Made-up CA"}, NotBefore: now, NotAfter: now.Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, SubjectKeyId: []byte{1, 2, 3, 4}}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: serial, DNSNames: names, NotBefore: now, NotAfter: now.Add(80 * 24 * time.Hour)}, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kd, _ := x509.MarshalECPrivateKey(key)
	return &issued{
		Chain: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})) + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		Key:   pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}),
		Names: names, Serial: serial.Text(16), NotAfter: now.Add(80 * 24 * time.Hour), IssuedAt: now,
	}
}

// storeIssued keeps a made-up certificate for holder at generation 1, as an order
// would, and gives back every holder's state.
func storeIssued(t *testing.T, m *Manager, holder string, names ...string) map[string]*held {
	t.Helper()
	var st map[string]*held
	c := madeCertificate(t, names...)
	err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		var err error
		if st, err = states(t.Context(), tx); err != nil {
			return err
		}
		b, err := m.sealTo(t.Context(), tx, holder, 1, c)
		if err != nil {
			return err
		}
		st[holder] = &held{Gen: 1, Names: names, Wanted: names, Serial: c.Serial, NotAfter: c.NotAfter, IssuedAt: c.IssuedAt, RenewAt: c.NotAfter.Add(-30 * 24 * time.Hour)}
		if err := tx.PutSetting(t.Context(), issuedSetting(holder), b); err != nil {
			return err
		}
		return putJSON(t.Context(), tx, stateSetting, st)
	})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func confirm(t *testing.T, m *Manager, pairs map[string][]string) {
	t.Helper()
	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		return revision.ConfirmKeys(t.Context(), tx, pairs)
	}); err != nil {
		t.Fatal(err)
	}
}

func deliveries(t *testing.T, m *Manager) []map[string]any {
	t.Helper()
	var events []store.Event
	_ = m.DB.View(t.Context(), func(tx *store.Tx) error {
		var err error
		events, err = tx.ListEvents(t.Context(), 100)
		return err
	})
	var out []map[string]any
	for i := range events {
		if e := &events[i]; e.Action == ActionDeliver {
			var d map[string]any
			_ = json.Unmarshal([]byte(e.Detail), &d)
			d["server"] = e.Subject
			out = append(out, d)
		}
	}
	return out
}

// A server gets its certificates once an admin has let it have a key, and only if
// its agent loads them; what failed to go goes again, from the store, and each key
// that goes is on the server's timeline; the keys given are cleared after (ADR
// 0088).
func TestCertificatesGoToConfirmedServersAlone(t *testing.T) {
	m := newManager(t)
	agents := fakeAgents{"srv_1": {loads: true}, "srv_2": {loads: true}, "srv_old": {loads: false}}
	m.Agents = agents
	st := storeIssued(t, m, "srv_1", "app.example.com")
	st2 := storeIssued(t, m, "srv_2", "shop.example.com")
	st["srv_2"] = st2["srv_2"]
	wanted := map[Holder]*want{
		"srv_1":   {Holder: "srv_1", Names: []string{"app.example.com"}, Servers: []string{"srv_1"}},
		"srv_2":   {Holder: "srv_2", Names: []string{"shop.example.com"}, Servers: []string{"srv_2"}},
		"srv_old": {Holder: "srv_old", Names: []string{"old.example.com"}, Servers: []string{"srv_old"}},
	}

	// Before an admin lets it have a key, a server is given none: an empty set,
	// which takes away whatever it had.
	m.deliver(t.Context(), wanted, st)
	if got := agents["srv_1"].puts; len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("a server got %v before an admin let it have a key", got)
	}
	agents["srv_1"].puts, agents["srv_2"].puts = nil, nil
	confirm(t, m, map[string][]string{"srv_1": {"srv_1"}, "srv_2": {"srv_2"}, "srv_old": {"srv_old"}})
	agents["srv_2"].fail = true
	m.deliver(t.Context(), wanted, st)
	if got := agents["srv_1"].puts; len(got) != 1 || !slices.Equal(got[0], []string{"srv_1"}) {
		t.Errorf("srv_1 got %v", got)
	}
	if len(agents["srv_old"].puts) != 0 {
		t.Error("an agent that doesn't load certificates was given one")
	}
	for _, c := range agents["srv_1"].given {
		if slices.ContainsFunc(c.Key, func(b byte) bool { return b != 0 }) {
			t.Error("a key given to a server is still in memory after")
		}
	}
	// Nothing changed for srv_1, so nothing goes again; srv_2's failed, so it does.
	agents["srv_2"].fail = false
	m.deliver(t.Context(), wanted, st)
	if len(agents["srv_1"].puts) != 1 || len(agents["srv_2"].puts) != 1 {
		t.Errorf("after a failure: srv_1 %v, srv_2 %v", agents["srv_1"].puts, agents["srv_2"].puts)
	}
	// A reconnected agent is given what it has again.
	m.Reconnected("srv_1")
	m.deliver(t.Context(), wanted, st)
	if len(agents["srv_1"].puts) != 2 {
		t.Errorf("a reconnected agent wasn't given its certificates again: %v", agents["srv_1"].puts)
	}
	if d := deliveries(t, m); len(d) != 2 {
		t.Errorf("%d deliveries on the timeline, want one for each server's new key: %v", len(d), d)
	}
}

// A shared certificate goes to a server an admin let have that certificate, not
// one let have its own alone; until then the server gets what it may have (ADR
// 0088).
func TestASharedCertificateGoesWhereItWasConfirmed(t *testing.T) {
	m := newManager(t)
	agents := fakeAgents{"srv_1": {loads: true}}
	m.Agents = agents
	st := storeIssued(t, m, "srv_1", "app.example.com")
	st["crt_wild"] = storeIssued(t, m, "crt_wild", "*.example.com")["crt_wild"]
	wanted := map[Holder]*want{
		"srv_1":    {Holder: "srv_1", Name: "hz-1", Names: []string{"app.example.com"}, Servers: []string{"srv_1"}, Serves: map[string][]string{"srv_1": {"app.example.com"}}},
		"crt_wild": {Holder: "crt_wild", Name: "wild", Names: []string{"*.example.com"}, Servers: []string{"srv_1"}, Serves: map[string][]string{"srv_1": {"api.example.com", "shop.example.com"}}},
	}
	confirm(t, m, map[string][]string{"srv_1": {"srv_1"}})
	m.deliver(t.Context(), wanted, st)
	if got := agents["srv_1"].puts; len(got) != 1 || !slices.Equal(got[0], []string{"srv_1"}) {
		t.Fatalf("a server let have its own certificate got %v", got)
	}
	confirm(t, m, map[string][]string{"srv_1": {"crt_wild"}})
	m.deliver(t.Context(), wanted, st)
	if got := agents["srv_1"].puts; len(got) != 2 || !slices.Equal(got[1], []string{"crt_wild", "srv_1"}) {
		t.Errorf("once let have the wildcard, it got %v", got)
	}
	// Each says its name and the routes' domains it serves there.
	for _, c := range agents["srv_1"].given[1:] {
		w := wanted[c.ID]
		if c.Name != w.Name || !slices.Equal(c.Serves, w.Serves["srv_1"]) {
			t.Errorf("%s went as %q serving %v", c.ID, c.Name, c.Serves)
		}
	}
	// Serving another route is news to the server, though the key isn't.
	wanted["crt_wild"].Serves["srv_1"] = append(wanted["crt_wild"].Serves["srv_1"], "www.example.com")
	m.deliver(t.Context(), wanted, st)
	if got := agents["srv_1"].puts; len(got) != 3 {
		t.Errorf("a route the wildcard serves now didn't reach the server: %v", got)
	}
}

// Each key a server gets is on its timeline once, by its serial, whatever restarts:
// the same key again isn't, and a new one is, even where its holder began again at
// the first generation; and the event names the certificate's names (ADR 0088).
func TestEachKeyIsOnTheTimelineOnce(t *testing.T) {
	m := newManager(t)
	agents := fakeAgents{"srv_1": {loads: true}}
	m.Agents = agents
	wanted := map[Holder]*want{"crt_wild": {Holder: "crt_wild", Names: []string{"*.example.com", "example.com"}, Servers: []string{"srv_1"}}}
	confirm(t, m, map[string][]string{"srv_1": {"crt_wild"}})
	st := storeIssued(t, m, "crt_wild", "*.example.com", "example.com")
	m.deliver(t.Context(), wanted, st)
	d := deliveries(t, m)
	if len(d) != 1 || d[0]["serial"] != st["crt_wild"].Serial || d[0]["server"] != "srv_1" || fmt.Sprint(d[0]["names"]) != "[*.example.com example.com]" {
		t.Fatalf("the timeline holds %v", d)
	}
	// The control plane restarts: a manager of its own gives the same key again,
	// and the timeline doesn't say so twice.
	again := &Manager{DB: m.DB, Keeper: m.Keeper, Agents: agents}
	again.deliver(t.Context(), wanted, st)
	if len(agents["srv_1"].puts) != 2 || len(deliveries(t, m)) != 1 {
		t.Errorf("after a restart: given %v, timeline %v", agents["srv_1"].puts, deliveries(t, m))
	}
	// The certificate went and came back, so its generation began again, with a
	// new key.
	st = storeIssued(t, m, "crt_wild", "*.example.com", "example.com")
	again.deliver(t.Context(), wanted, st)
	if d := deliveries(t, m); len(d) != 2 {
		t.Errorf("a new key at the same generation isn't on the timeline: %v", d)
	}
}

// A key is on record as a server's before it's sent, so a send that may have reached
// the agent and lost its answer still has the key revoked if the server goes; the
// server's timeline says it got it once its agent says so, and only then (ADR 0090).
func TestAKeySentIsRecordedBeforeItGoes(t *testing.T) {
	m := newManager(t)
	agents := fakeAgents{"srv_1": {loads: true, fail: true}}
	m.Agents = agents
	wanted := map[Holder]*want{"crt_wild": {Holder: "crt_wild", Names: []string{"*.example.com"}, Servers: []string{"srv_1"}}}
	confirm(t, m, map[string][]string{"srv_1": {"crt_wild"}})
	st := storeIssued(t, m, "crt_wild", "*.example.com")
	m.deliver(t.Context(), wanted, st)
	_, gv := read(t, m)
	if g := gv[st["crt_wild"].Serial]; g == nil || !slices.Equal(g.Servers, []string{"srv_1"}) || len(g.Delivered) != 0 {
		t.Fatalf("after a send that lost its answer, given %+v", g)
	}
	if d := deliveries(t, m); len(d) != 0 {
		t.Errorf("the timeline says a key was taken that wasn't: %v", d)
	}
	agents["srv_1"].fail = false
	m.deliver(t.Context(), wanted, st)
	m.deliver(t.Context(), wanted, st)
	_, gv = read(t, m)
	if g := gv[st["crt_wild"].Serial]; !slices.Equal(g.Servers, []string{"srv_1"}) || !slices.Equal(g.Delivered, []string{"srv_1"}) {
		t.Errorf("once taken, given %+v", g)
	}
	if d := deliveries(t, m); len(d) != 1 {
		t.Errorf("once taken, the timeline holds %v", d)
	}
}

// Q1: a fleet certificate already issued stays wanted, and goes on to its
// servers, while no provider proves its domain now; it is never ordered through
// a provider that can't prove it, and says why it can't renew.
func TestAnIssuedFleetCertificateIsKeptWithoutProof(t *testing.T) {
	m := newManager(t)
	agents := fakeAgents{"srv_1": {loads: true}}
	m.Agents = agents
	const domain = "app.example.com"
	holder := certificate.FleetHolder(domain)
	storeIssued(t, m, holder, domain)
	confirm(t, m, map[string][]string{"srv_1": {holder}})
	out := map[Holder]*want{}
	m.placeFleet(out, nil, nil, domain, "prj_shop", "srv_1", nil, "", false)
	if len(out) != 0 {
		t.Fatalf("an unproven fleet route with no certificate was wanted: %+v", out)
	}
	m.placeFleet(out, nil, nil, domain, "prj_shop", "srv_1", nil, "", true)
	if w := out[holder]; w == nil || w.unproven() != domain {
		t.Fatalf("the issued fleet certificate wasn't kept: %+v", out)
	}
	if err := m.tick(t.Context(), out, nil); err != nil {
		t.Fatal(err)
	}
	var st map[string]*held
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		var err error
		st, err = states(t.Context(), tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	confirm(t, m, map[string][]string{"srv_1": {holder}})
	m.deliver(t.Context(), out, st)
	if got := agents["srv_1"].puts; len(got) == 0 || !slices.Equal(got[len(got)-1], []string{holder}) {
		t.Fatalf("the kept certificate didn't reach its server: %+v", got)
	}
	if s := st[holder]; s == nil || s.Gen != 1 || !strings.HasPrefix(s.Message, unprovenPrefix) {
		t.Fatalf("the kept certificate's state: %+v", s)
	}
}

// Q4: a released fleet domain's renewal asks public DNS again, and follows it
// when it can tell; otherwise the reviewed pin stays.
func TestReleasedRenewalFollowsPublicDNS(t *testing.T) {
	m := newManager(t)
	const domain = "app.example.com"
	w := &want{
		Names: []string{domain}, Provider: map[string]string{domain: "cloudflare"}, ZoneID: map[string]string{domain: "cf-zone"},
		Follow: map[string]follow{domain: {routeID: "rte_1", environment: "env_1", pinned: "cloudflare"}},
	}
	m.followDelegation(t.Context(), w)
	if w.Provider[domain] != "cloudflare" {
		t.Fatalf("with no way to read public DNS the pin moved: %+v", w.Provider)
	}
	asked := ""
	m.FollowProof = func(_ context.Context, routeID, environment, name, pinned string) (string, string) {
		asked = routeID + "/" + environment + "/" + name + "/" + pinned
		return "", ""
	}
	m.followDelegation(t.Context(), w)
	if asked != "rte_1/env_1/app.example.com/cloudflare" || w.Provider[domain] != "cloudflare" {
		t.Fatalf("a check that couldn't tell moved the pin, or asked %q: %+v", asked, w.Provider)
	}
	m.FollowProof = func(context.Context, string, string, string, string) (string, string) { return "hetzner", "hz-zone" }
	m.followDelegation(t.Context(), w)
	if w.Provider[domain] != "hetzner" || w.ZoneID[domain] != "hz-zone" {
		t.Fatalf("renewal didn't follow public DNS: %+v %+v", w.Provider, w.ZoneID)
	}
}

// R2: the fix a kept certificate's message names is the one that applies.
func TestUnprovenMessageNamesTheFixThatApplies(t *testing.T) {
	for _, tc := range []struct {
		prover   string
		released bool
		want     string
	}{
		{"cloudflare", false, "Add its project to cloudflare under Integrations"},
		{"hetzner", true, "Add its project to hetzner under Integrations, or choose Renew through in Traffic path"},
		{"", false, "Connect the DNS provider for its zone under Integrations, naming its project"},
	} {
		got := unprovenMessage("app.example.com", tc.prover, tc.released)
		if !strings.HasPrefix(got, unprovenPrefix+"app.example.com: ") || !strings.HasSuffix(got, tc.want) || strings.Contains(got, "move certificate proof") {
			t.Errorf("unprovenMessage(%q, %v) = %q", tc.prover, tc.released, got)
		}
	}
}

// ADR 0138, section 8, part d1: active single-domain DNS moves (both fleet and
// single-server DNS-01) register Follow with released=false, while routes
// covered by a shared wildcard certificate stay out of scope (part d2).
func TestActiveMoveFollowsDelegationAndSkipsWildcards(t *testing.T) {
	t.Parallel()
	db, _ := storetest.Open(t, store.SQLite)
	logger := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(t.Context(), db, logger); err != nil {
		t.Fatal(err)
	}
	reg := resource.NewRegistry(scope.ProjectType{}, scope.EnvironmentType{}, dnsprovider.Type{}, certificate.Type{}, &service.Driver{}, &route.Driver{})
	keeper := secretstest.Keeper(db, reg)
	eng := revision.New(db, reg, offlineAgents{}, keeper, logger)
	eng.SetPublisher(nopPublisher{})
	m := &Manager{DB: db, Keeper: keeper, ControlServer: func() string { return "srv_control" }}

	now := time.Now()
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.CreateServer(t.Context(), store.Server{ID: "srv_1", Name: "web-1", CreatedAt: now, CertSerial: "x", CertNotAfter: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	var orgID string
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		org, err := tx.Organization(t.Context())
		orgID = org.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	apply := func(summary string, edits ...revision.Edit) {
		t.Helper()
		p, err := eng.Propose(t.Context(), revision.Proposal{Summary: summary, Actor: "usr_test", Edits: edits})
		if err != nil {
			t.Fatalf("%s propose: %v", summary, err)
		}
		if err := eng.Apply(t.Context(), p.Change); err != nil {
			t.Fatalf("%s apply: %v", summary, err)
		}
	}
	apply("Create project", revision.Edit{
		Ref:  resource.Ref{Kind: scope.ProjectKind, Scope: orgID, Name: "shop"},
		Spec: &resourcev1.Project{DisplayName: "Shop"},
	})
	var prjID string
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(scope.ProjectKind), orgID, "shop")
		prjID = r.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	apply("Create environment", revision.Edit{
		Ref:  resource.Ref{Kind: scope.EnvironmentKind, Scope: prjID, Name: "prod"},
		Spec: &resourcev1.Environment{DisplayName: "Prod"},
	})
	var envID string
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		r, err := tx.GetResource(t.Context(), string(scope.EnvironmentKind), prjID, "prod")
		envID = r.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	move := &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}
	apply("Add providers, wildcard and moving routes",
		revision.Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: envID, Name: "web"},
			Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:alpine"}}},
			Servers: []string{"srv_1"},
		},
		revision.Edit{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cloudflare"},
			Spec: &resourcev1.DnsProvider{
				Provider: "cloudflare", ApiToken: "cf-token-0123456789abcdefghijklmnopqrstuvwxyz",
				Zones: []string{"example.com", "example.org"}, Projects: []string{prjID},
			},
		},
		revision.Edit{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "hetzner"},
			Spec: &resourcev1.DnsProvider{
				Provider: "hetzner", ApiToken: "hz-token-0123456789abcdefghijklmnopqrstuvwxyz",
				Zones: []string{"example.com", "example.org"}, Projects: []string{prjID},
			},
		},
		revision.Edit{
			Ref: resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: "wild-cert"},
			Spec: &resourcev1.DnsCertificate{
				Domains: []string{"*.example.org"}, DnsProvider: "cloudflare", Projects: []string{prjID},
			},
		},
		revision.Edit{
			Ref: resource.Ref{Kind: route.Kind, Scope: envID, Name: "fleet"},
			Spec: &resourcev1.Route{
				Domain: "fleet.example.com", Service: "web", Port: 8080,
				Fleet:   &resourcev1.RouteFleet{},
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, Move: move},
			},
			Servers: []string{"srv_1"},
		},
		revision.Edit{
			Ref: resource.Ref{Kind: route.Kind, Scope: envID, Name: "single"},
			Spec: &resourcev1.Route{
				Domain: "single.example.com", Service: "web", Port: 8080, Proof: route.ProofDNS,
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, Move: move},
			},
			Servers: []string{"srv_1"},
		},
		revision.Edit{
			Ref: resource.Ref{Kind: route.Kind, Scope: envID, Name: "wild"},
			Spec: &resourcev1.Route{
				Domain: "app.example.org", Service: "web", Port: 8080,
				Fleet:   &resourcev1.RouteFleet{},
				Publish: &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, Move: move},
			},
			Servers: []string{"srv_1"},
		},
	)
	var fleetID, singleID, wildCertID string
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		r1, err := tx.GetResource(t.Context(), string(route.Kind), envID, "fleet")
		if err != nil {
			return err
		}
		r2, err := tx.GetResource(t.Context(), string(route.Kind), envID, "single")
		if err != nil {
			return err
		}
		c1, err := tx.GetResource(t.Context(), string(certificate.Kind), orgID, "wild-cert")
		if err != nil {
			return err
		}
		fleetID, singleID, wildCertID = r1.ID, r2.ID, c1.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	wanted, _, err := m.wants(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fw := wanted[certificate.FleetHolder("fleet.example.com")]
	if fw == nil || fw.Follow["fleet.example.com"].routeID != fleetID || fw.Follow["fleet.example.com"].released {
		t.Fatalf("fleet moving route follow = %+v, want routeID=%s released=false", fw, fleetID)
	}
	sw := wanted["srv_1"]
	if sw == nil || sw.Follow["single.example.com"].routeID != singleID || sw.Follow["single.example.com"].released {
		t.Fatalf("single-server DNS-01 moving route follow = %+v, want routeID=%s released=false", sw, singleID)
	}
	cw := wanted[wildCertID]
	if cw == nil || cw.Follow["*.example.org"].sharedCert != wildCertID || cw.Follow["*.example.org"].pinned != "cloudflare" || cw.Follow["*.example.org"].released {
		t.Fatalf("shared wildcard certificate follow = %+v, want sharedCert=%s pinned=cloudflare released=false", cw, wildCertID)
	}
}

// ADR 0138, section 8, part d2: a shared wildcard holder calls
// FollowSharedProof (not FollowProof), marks WaitAtZone, pins its destination
// zone ID for wildcard names (*.example.com), and wakes on zone/covered-domain
// RetryDomain while preserving backoff, hourly cap and cooldown.
func TestSharedWildcardFollowsDelegationWaitAtPinnedZoneAndBackoff(t *testing.T) {
	t.Parallel()
	const tok = "hz-wild-token-0123456789abcdefghijklmnopqrstuvwxyz"
	fake := hztest.New(tok, "example.com")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	m := newManager(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }

	api := &dnsproviders.Hetzner{Token: tok, Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	zones, err := api.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %v, %v", zones, err)
	}
	zoneID := zones[0].ID

	// 1. FollowSharedProof hands both *.example.com and example.com on one
	// shared certificate to hetzner in a single call per pass (W2: never splits
	// providers across SANs within one order even if live delegation oscillates).
	var singleCalls, sharedCalls int
	m.FollowProof = func(context.Context, string, string, string, string) (string, string) {
		singleCalls++
		return "", ""
	}
	handedOff := true
	oscillate := true
	m.FollowSharedProof = func(_ context.Context, certID, _ string, pinned string) (string, string) {
		sharedCalls++
		if certID == "crt_wild" && pinned == "cloudflare" && handedOff {
			if oscillate && sharedCalls > 1 {
				// If followDelegation wrongly called FollowSharedProof twice in
				// one pass, the second SAN would split back to source!
				return "", ""
			}
			return "hetzner", zoneID
		}
		return "", ""
	}
	w := &want{
		Holder:   "crt_wild",
		Name:     "example-wild",
		Shared:   true,
		Names:    []string{"*.example.com", "example.com"},
		Provider: map[string]string{"*.example.com": "cloudflare", "example.com": "cloudflare"},
		ZoneID:   map[string]string{},
		Follow: map[string]follow{
			"*.example.com": {sharedCert: "crt_wild", pinned: "cloudflare"},
			"example.com":   {sharedCert: "crt_wild", pinned: "cloudflare"},
		},
	}
	m.followDelegation(t.Context(), w)
	if singleCalls != 0 || sharedCalls != 1 {
		t.Fatalf("calls: single=%d shared=%d, want 0, 1 (memoized per sharedCert)", singleCalls, sharedCalls)
	}
	if w.Provider["*.example.com"] != "hetzner" || w.ZoneID["*.example.com"] != zoneID || !w.WaitAtZone["*.example.com"] ||
		w.Provider["example.com"] != "hetzner" || w.ZoneID["example.com"] != zoneID || !w.WaitAtZone["example.com"] {
		t.Fatalf("handed off want = %+v", w)
	}
	oscillate = false

	// 2. solver.write enforces exact identifier pinnedZones (and never lets a
	// wildcard authorization cross-read an apex pin).
	sGood := &solver{
		m:           m,
		providers:   map[string]dnsproviders.API{"hetzner": api},
		zones:       map[string][]dnsproviders.Zone{"hetzner": zones},
		pinnedZones: map[string]string{"example.com": "cf-source-zone", "*.example.com": zoneID},
	}
	defer sGood.cleanup(t.Context())
	if ns, err := sGood.write(t.Context(), "hetzner", "*.example.com", "wild-tok"); err != nil || len(ns) == 0 {
		t.Fatalf("write pinned match = (%v, %v)", ns, err)
	}
	sNoWildPin := &solver{
		m:           m,
		providers:   map[string]dnsproviders.API{"hetzner": api},
		zones:       map[string][]dnsproviders.Zone{"hetzner": zones},
		pinnedZones: map[string]string{"example.com": "cf-source-zone"},
	}
	defer sNoWildPin.cleanup(t.Context())
	if ns, err := sNoWildPin.write(t.Context(), "hetzner", "*.example.com", "wild-tok-2"); err != nil || len(ns) == 0 {
		t.Fatalf("wildcard write should not cross-read apex pin: (%v, %v)", ns, err)
	}
	sBad := &solver{
		m:           m,
		providers:   map[string]dnsproviders.API{"hetzner": api},
		zones:       map[string][]dnsproviders.Zone{"hetzner": zones},
		pinnedZones: map[string]string{"*.example.com": "wrong-zone-id"},
	}
	if _, err := sBad.write(t.Context(), "hetzner", "*.example.com", "wild-tok"); err == nil || !strings.Contains(err.Error(), "pinned zone") {
		t.Fatalf("write pinned mismatch = %v, want pinned zone error", err)
	}

	// 3. Returning to source clears WaitAtZone.
	handedOff = false
	w.Provider["*.example.com"] = "cloudflare"
	m.followDelegation(t.Context(), w)
	if w.Provider["*.example.com"] != "cloudflare" || w.WaitAtZone["*.example.com"] {
		t.Fatalf("returned want = %+v, want cloudflare and WaitAtZone=false", w)
	}

	// 4. RetryDomain(zone) wakes a backed-off *.example.com holder ONLY when
	// FollowSharedProof moves to an unfailed provider, keeping Failures intact.
	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		return putJSON(t.Context(), tx, stateSetting, map[string]*held{
			"crt_wild": {
				Gen: 1, Names: []string{"*.example.com"}, Wanted: []string{"*.example.com"},
				NotAfter: now.Add(20 * 24 * time.Hour), RenewAt: now.Add(-time.Hour),
				Failures: 3, Next: now.Add(8 * time.Minute), Message: "DNS-01 failed",
				FailedProviders: map[string][]string{"*.example.com": {"cloudflare"}},
			},
		})
	}); err != nil {
		t.Fatal(err)
	}
	orders := 0
	m.ProviderAPI = func(_ context.Context, provider string) (dnsproviders.API, error) {
		orders++
		return nil, errors.New("order attempted on " + provider)
	}
	makeWildWanted := func() map[Holder]*want {
		return map[Holder]*want{
			"crt_wild": {
				Holder:   "crt_wild",
				Name:     "example-wild",
				Names:    []string{"*.example.com"},
				Provider: map[string]string{"*.example.com": "cloudflare"},
				ZoneID:   map[string]string{},
				Follow:   map[string]follow{"*.example.com": {sharedCert: "crt_wild", pinned: "cloudflare"}},
			},
		}
	}
	// While still on failed provider ("cloudflare"), RetryDomain("example.com") does NOT bypass backoff.
	handedOff = false
	m.RetryDomain("example.com")
	if err := m.tick(t.Context(), makeWildWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 0 {
		t.Fatalf("orders on still-failed side = %d, want 0", orders)
	}
	// Once delegation switches to unfailed provider ("hetzner"), RetryDomain("example.com") clears Next while keeping Failures intact.
	handedOff = true
	m.RetryDomain("example.com")
	if err := m.tick(t.Context(), makeWildWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 1 {
		t.Fatalf("orders after flip to hetzner = %d, want 1", orders)
	}
	var after *held
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		st, err := states(t.Context(), tx)
		after = st["crt_wild"]
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if after == nil || after.Failures != 4 || !strings.Contains(after.Message, "hetzner") {
		t.Fatalf("after retry state = %+v, want Failures=4 on hetzner", after)
	}
	// Immediate second flip within the 1h cooldown does NOT bypass backoff.
	m.RetryDomain("app.example.com")
	if err := m.tick(t.Context(), makeWildWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 1 {
		t.Fatalf("orders within 1h cooldown = %d, want 1", orders)
	}
}

// ADR 0138, section 8, part d1 (D1): RetryDomain clears only the current wait
// (keeping Failures intact so backoff keeps doubling), and only when the newly
// resolved provider differs from the side that last failed. Healthy holders are
// untouched.
func TestRetryDomainClearsBackoffAndLeavesHealthyAlone(t *testing.T) {
	t.Parallel()
	m := newManager(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }

	const failingDomain = "retry-fail.example.com"
	const healthyDomain = "retry-ok.example.com"
	failHolder := certificate.FleetHolder(failingDomain)
	okHolder := certificate.FleetHolder(healthyDomain)

	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		return putJSON(t.Context(), tx, stateSetting, map[string]*held{
			failHolder: {
				Gen: 1, Names: []string{failingDomain}, Wanted: []string{failingDomain},
				NotAfter: now.Add(20 * 24 * time.Hour), RenewAt: now.Add(-time.Hour),
				Failures: 3, Next: now.Add(8 * time.Minute), Message: "DNS-01 failed",
				FailedProviders: map[string][]string{failingDomain: {"cloudflare"}},
			},
			okHolder: {
				Gen: 1, Names: []string{healthyDomain}, Wanted: []string{healthyDomain},
				NotAfter: now.Add(60 * 24 * time.Hour), RenewAt: now.Add(30 * time.Hour * 24),
			},
		})
	}); err != nil {
		t.Fatal(err)
	}

	var followed []string
	var nextProvider string
	m.FollowProof = func(_ context.Context, _, _, name, _ string) (string, string) {
		followed = append(followed, name)
		return nextProvider, ""
	}
	var ordered []string
	m.ProviderAPI = func(_ context.Context, provider string) (dnsproviders.API, error) {
		ordered = append(ordered, provider)
		return nil, errors.New("stop after follow")
	}

	makeWanted := func() map[Holder]*want {
		return map[Holder]*want{
			failHolder: {
				Holder: failHolder, Name: failingDomain, Names: []string{failingDomain},
				Provider: map[string]string{failingDomain: "cloudflare"}, ZoneID: map[string]string{},
				Follow: map[string]follow{failingDomain: {routeID: "rte_1", environment: "env_1", pinned: "cloudflare"}},
			},
			okHolder: {
				Holder: okHolder, Name: healthyDomain, Names: []string{healthyDomain},
				Provider: map[string]string{healthyDomain: "cloudflare"}, ZoneID: map[string]string{},
				Follow: map[string]follow{healthyDomain: {routeID: "rte_2", environment: "env_1", pinned: "cloudflare"}},
			},
		}
	}

	// Without RetryDomain, failHolder stays in backoff and FollowProof is not called.
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if len(followed) != 0 || len(ordered) != 0 {
		t.Fatalf("without RetryDomain, backed-off holder ran FollowProof=%v ordered=%v", followed, ordered)
	}

	// With RetryDomain while FollowProof still points at the same failed side
	// ("cloudflare"), the wait is NOT cleared and no order is attempted.
	m.RetryDomain(failingDomain)
	m.RetryDomain(healthyDomain)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(followed, []string{failingDomain}) || len(ordered) != 0 {
		t.Fatalf("same-side RetryDomain followed=%v ordered=%v, want [%s] and no order", followed, ordered, failingDomain)
	}

	// Once FollowProof switches to a different provider ("hetzner"), RetryDomain
	// clears the wait and retries immediately while keeping Failures intact (3 -> 4).
	nextProvider = "hetzner"
	followed = nil
	m.RetryDomain(failingDomain)
	m.RetryDomain(healthyDomain)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(followed, []string{failingDomain}) || !slices.Equal(ordered, []string{"hetzner"}) {
		t.Fatalf("switched-side RetryDomain followed=%v ordered=%v, want [%s] and [hetzner]", followed, ordered, failingDomain)
	}
	var st map[string]*held
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		var err error
		st, err = states(t.Context(), tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := st[failHolder].Failures; got != 4 {
		t.Fatalf("Failures after switched-side failed retry = %d, want 4 (preserved, not reset)", got)
	}
	if got := st[failHolder].FailedProviders[failingDomain]; !slices.Equal(got, []string{"cloudflare", "hetzner"}) {
		t.Fatalf("FailedProviders after hetzner failure = %v, want [cloudflare hetzner]", got)
	}

	// Even past retryClearCooldown, flipping back to cloudflare (which already
	// failed since the last success) must NOT bypass backoff (K1).
	now = now.Add(2 * time.Hour)
	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		st[failHolder].Next = now.Add(time.Hour)
		return putJSON(t.Context(), tx, stateSetting, st)
	}); err != nil {
		t.Fatal(err)
	}
	nextProvider = ""
	ordered = nil
	followed = nil
	m.RetryDomain(failingDomain)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(followed, []string{failingDomain}) || len(ordered) != 0 {
		t.Fatalf("flip back to already-failed side followed=%v ordered=%v, want [%s] and no order", followed, ordered, failingDomain)
	}
}

// ADR 0138, section 8, part d1 (D1, K1): flapping delegation calling RetryDomain
// and late switches after backoff spent its 5 tries must honor backoff's
// 5-tries-per-hour promise and backoff's long-run rate without exhausting the
// registered domain's weekly cap for other names.
func TestRetryDomainFlapDoesNotBypassBackoffOrWeeklyCap(t *testing.T) {
	t.Parallel()
	const moving, other = "moving.example.com", "other.example.com"
	mh, oh := certificate.FleetHolder(moving), certificate.FleetHolder(other)

	runSim := func(t *testing.T, minutes int, followFn func(minute int) string, retryFn func(minute int) bool) (orderTimes []time.Time, orderProviders []string, otherMsg string) {
		t.Helper()
		m := newManager(t)
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		m.Now = func() time.Time { return now }
		otherRenewAt := now.Add(2 * time.Hour)
		if minutes > 180 {
			// Have other.example.com become due near the end of the 24 h window
			// to check that the moving name's repeated failures leave it room.
			otherRenewAt = now.Add(time.Duration(minutes-1) * time.Minute)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return putJSON(t.Context(), tx, stateSetting, map[string]*held{
				mh: {Gen: 1, Names: []string{moving}, Wanted: []string{moving}, NotAfter: now.Add(20 * 24 * time.Hour), RenewAt: now.Add(-time.Hour)},
				oh: {Gen: 1, Names: []string{other}, Wanted: []string{other}, NotAfter: now.Add(25 * 24 * time.Hour), RenewAt: otherRenewAt},
			})
		}); err != nil {
			t.Fatal(err)
		}
		var tickIdx int
		m.FollowProof = func(context.Context, string, string, string, string) (string, string) {
			return followFn(tickIdx), ""
		}
		var lastAttemptedProvider string
		m.ProviderAPI = func(_ context.Context, provider string) (dnsproviders.API, error) {
			lastAttemptedProvider = provider
			return nil, errors.New("write fails")
		}
		for tickIdx = range minutes {
			wanted := map[Holder]*want{
				mh: {
					Holder: mh, Name: moving, Names: []string{moving},
					Provider: map[string]string{moving: "cloudflare"}, ZoneID: map[string]string{},
					Follow: map[string]follow{moving: {routeID: "rte_1", environment: "env_1", pinned: "cloudflare"}},
				},
				oh: {
					Holder: oh, Name: other, Names: []string{other},
					Provider: map[string]string{other: "cloudflare"}, ZoneID: map[string]string{},
				},
			}
			var beforeCount int
			_ = m.DB.View(t.Context(), func(tx *store.Tx) error {
				st, _ := states(t.Context(), tx)
				if st[mh] != nil {
					beforeCount = st[mh].Failures
				}
				return nil
			})
			lastAttemptedProvider = ""
			if retryFn(tickIdx) {
				m.RetryDomain(moving)
			}
			if err := m.tick(t.Context(), wanted, nil); err != nil {
				t.Fatal(err)
			}
			var afterCount int
			_ = m.DB.View(t.Context(), func(tx *store.Tx) error {
				st, _ := states(t.Context(), tx)
				if st[mh] != nil {
					afterCount = st[mh].Failures
				}
				return nil
			})
			if afterCount < beforeCount {
				t.Fatalf("tick %d: Failures dropped from %d to %d", tickIdx, beforeCount, afterCount)
			}
			if afterCount > beforeCount {
				orderTimes = append(orderTimes, now)
				orderProviders = append(orderProviders, lastAttemptedProvider)
			}
			now = now.Add(time.Minute)
		}
		var st map[string]*held
		if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
			var err error
			st, err = states(t.Context(), tx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return orderTimes, orderProviders, st[oh].Message
	}

	assertMax5PerHour := func(t *testing.T, times []time.Time) {
		t.Helper()
		for i, start := range times {
			inHour := 0
			for _, ts := range times[i:] {
				if ts.Sub(start) < time.Hour {
					inHour++
				}
			}
			if inHour > 5 {
				t.Fatalf("moving domain made %d orders within 1 hour starting at %s (times=%v), exceeds 5-per-hour promise", inHour, start.Format(time.TimeOnly), times)
			}
		}
	}

	t.Run("same_side_repro", func(t *testing.T) {
		t.Parallel()
		times, _, otherMsg := runSim(t, 180, func(int) string { return "" }, func(int) bool { return true })
		assertMax5PerHour(t, times)
		if len(times) > 7 {
			t.Fatalf("same_side_repro made %d orders in 3 h, want <= 7", len(times))
		}
		if strings.HasPrefix(otherMsg, "Waiting: Dockwell has ordered") {
			t.Fatalf("unrelated holder %s was blocked by weekly cap: %q", other, otherMsg)
		}
	})

	t.Run("alternating_sides_flap", func(t *testing.T) {
		t.Parallel()
		times, _, otherMsg := runSim(t, 180, func(min int) string {
			if min%2 == 1 {
				return "hetzner"
			}
			return ""
		}, func(int) bool { return true })
		assertMax5PerHour(t, times)
		if len(times) > 7 {
			t.Fatalf("alternating_sides_flap made %d orders in 3 h, want <= 7", len(times))
		}
		if strings.HasPrefix(otherMsg, "Waiting: Dockwell has ordered") {
			t.Fatalf("unrelated holder %s was blocked by weekly cap: %q", other, otherMsg)
		}
	})

	// K1 case 1: a single genuine switch after backoff already spent its 5 tries
	// in the first hour (minutes 0, 2, 6, 14, 30) must NOT add a 6th try in that
	// hour at minute 31; it tries the destination once the wait opens at minute 62.
	t.Run("late_switch_after_5_failures", func(t *testing.T) {
		t.Parallel()
		times, providers, _ := runSim(t, 90, func(min int) string {
			if min >= 31 {
				return "hetzner"
			}
			return ""
		}, func(min int) bool { return min == 31 })
		assertMax5PerHour(t, times)
		base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		if len(times) != 6 {
			t.Fatalf("late_switch_after_5_failures orders = %v (%v), want 6 total (5 in hour 1, 1 at min 62)", times, providers)
		}
		if got := times[5].Sub(base); got != 62*time.Minute {
			t.Fatalf("6th order landed at +%s, want +62m (no 6th try in the first hour)", got)
		}
		if providers[5] != "hetzner" {
			t.Fatalf("6th order used %q, want hetzner", providers[5])
		}
	})

	// Once the sliding hour drops below 5 tries (after failure #6 at minute 62,
	// only 4 orders fall in (3, 63]), switching to an untried side at minute 63
	// bypasses the 64-minute wait immediately while still keeping <= 5 per hour.
	t.Run("late_switch_after_6_failures_recovers_immediately", func(t *testing.T) {
		t.Parallel()
		times, providers, _ := runSim(t, 90, func(min int) string {
			if min >= 63 {
				return "hetzner"
			}
			return ""
		}, func(min int) bool { return min == 63 })
		assertMax5PerHour(t, times)
		base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		if len(times) != 7 || times[6].Sub(base) != 63*time.Minute || providers[6] != "hetzner" {
			t.Fatalf("orders = %v (%v), want immediate hetzner try at +63m", times, providers)
		}
	})

	// K1 case 2: sustained hourly conclusive flips for 24 h while both sides fail
	// must stay at the order count pure backoff allows (11 in 24 h), not double it.
	t.Run("hourly_flips_24h", func(t *testing.T) {
		t.Parallel()
		baselineTimes, _, _ := runSim(t, 24*60, func(int) string { return "" }, func(int) bool { return false })
		times, _, otherMsg := runSim(t, 24*60, func(min int) string {
			if (min/61)%2 == 1 {
				return "hetzner"
			}
			return ""
		}, func(min int) bool { return min > 0 && min%61 == 0 })
		assertMax5PerHour(t, times)
		if len(times) > len(baselineTimes) {
			t.Fatalf("hourly_flips_24h made %d orders in 24 h, exceeds pure backoff's %d (times=%v)", len(times), len(baselineTimes), times)
		}
		if strings.HasPrefix(otherMsg, "Waiting: Dockwell has ordered") {
			t.Fatalf("unrelated holder %s was blocked by weekly cap: %q", other, otherMsg)
		}
	})
}

// ADR 0138, section 8, part d1 (K4): a RenewDomainNow request applies once even
// when a tick starts between saving it to DB and queuing it in memory, and still
// recovers if a stale tick overwrote its DB write.
func TestRenewDomainNowAppliesOnceAcrossTickInterleaving(t *testing.T) {
	t.Parallel()
	m := newManager(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	const domain = "app.example.com"
	h := certificate.FleetHolder(domain)

	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		return putJSON(t.Context(), tx, stateSetting, map[string]*held{
			h: {
				Gen: 1, Names: []string{domain}, Wanted: []string{domain},
				NotAfter: now.Add(60 * 24 * time.Hour), RenewAt: now.Add(30 * 24 * time.Hour),
				LastOrder: now,
			},
		})
	}); err != nil {
		t.Fatal(err)
	}

	orders := 0
	m.ProviderAPI = func(context.Context, string) (dnsproviders.API, error) {
		orders++
		return nil, errors.New("stop after order attempt")
	}
	makeWanted := func() map[Holder]*want {
		return map[Holder]*want{
			h: {
				Holder: h, Name: domain, Names: []string{domain},
				Provider: map[string]string{domain: "cloudflare"}, ZoneID: map[string]string{},
			},
		}
	}

	// Interleaving 1 (K4): RenewDomainNow commits DB (req1), then tick 1 runs
	// BEFORE queueRenewHolders runs. Tick 1 applies req1 from DB (orders=1).
	req1 := m.nextRenewRequest()
	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		st, err := states(t.Context(), tx)
		if err != nil {
			return err
		}
		st[h].Next = time.Time{}
		st[h].RenewAt = time.Time{}
		st[h].LastOrder = time.Time{}
		st[h].Rekey = true
		st[h].RenewID = req1.id
		return putJSON(t.Context(), tx, stateSetting, st)
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 1 {
		t.Fatalf("after tick 1, orders = %d, want 1", orders)
	}

	// Now RenewDomainNow's queue call runs and tick 2 starts at the same instant.
	// Tick 2 must see s.RenewID == req1.id and NOT clear Next or order a second time.
	m.queueRenewHolders([]Holder{h}, req1)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 1 {
		t.Fatalf("after delayed queue + tick 2, orders = %d, want 1 (must not double-apply)", orders)
	}

	// Same check if tick 1 succeeded (Rekey cleared, RenewAt far out, RenewID
	// preserved on the newly issued held record): a delayed queue for the same
	// request must NOT set Rekey=true and order a second certificate.
	reqSucc := m.nextRenewRequest()
	if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
		st, err := states(t.Context(), tx)
		if err != nil {
			return err
		}
		st[h] = &held{
			Gen: 2, Names: []string{domain}, Wanted: []string{domain},
			NotAfter: now.Add(90 * 24 * time.Hour), RenewAt: now.Add(60 * 24 * time.Hour),
			LastOrder: now, RenewID: reqSucc.id,
		}
		return putJSON(t.Context(), tx, stateSetting, st)
	}); err != nil {
		t.Fatal(err)
	}
	m.queueRenewHolders([]Holder{h}, reqSucc)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 1 {
		t.Fatalf("after post-success delayed queue, orders = %d, want 1", orders)
	}

	// Interleaving 2: a newer RenewDomainNow (req2) whose DB write was clobbered
	// by a stale tick still applies once from the in-memory queue, even with a
	// fixed clock where now hasn't moved.
	req2 := m.nextRenewRequest()
	m.queueRenewHolders([]Holder{h}, req2)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 2 {
		t.Fatalf("after req2 recovery tick, orders = %d, want 2", orders)
	}

	// Interleaving 3: a stale older request queued out of order (req1.seq < req2.seq)
	// is ignored and does not trigger another order.
	m.queueRenewHolders([]Holder{h}, req1)
	if err := m.tick(t.Context(), makeWanted(), nil); err != nil {
		t.Fatal(err)
	}
	if orders != 2 {
		t.Fatalf("after stale req1 re-queue, orders = %d, want 2", orders)
	}
}

// ADR 0138, section 8, part d1 (D2): followDelegation marks WaitAtZone ONLY for
// active move handoffs (!released), never for released manual-DNS routes or
// non-handed-off orders.
func TestFollowDelegationSetsWaitAtZoneOnlyForActiveMoveHandoff(t *testing.T) {
	t.Parallel()
	m := newManager(t)
	m.FollowProof = func(_ context.Context, _, _, name, _ string) (string, string) {
		switch name {
		case "active-handed.example.com", "released-follow.example.com":
			return "hetzner", "1001"
		default:
			return "", ""
		}
	}
	w := &want{
		Holder:   "srv_1",
		Names:    []string{"active-handed.example.com", "active-source.example.com", "released-follow.example.com", "plain.example.com"},
		Provider: map[string]string{"active-handed.example.com": "cloudflare", "active-source.example.com": "cloudflare", "released-follow.example.com": "cloudflare", "plain.example.com": "cloudflare"},
		ZoneID:   map[string]string{},
		Follow: map[string]follow{
			"active-handed.example.com":   {routeID: "rte_1", environment: "env_1", pinned: "cloudflare", released: false},
			"active-source.example.com":   {routeID: "rte_2", environment: "env_1", pinned: "cloudflare", released: false},
			"released-follow.example.com": {routeID: "rte_3", environment: "env_1", pinned: "cloudflare", released: true},
		},
	}
	m.followDelegation(t.Context(), w)
	if !w.WaitAtZone["active-handed.example.com"] {
		t.Fatal("active-handed.example.com should set WaitAtZone=true")
	}
	for _, name := range []string{"active-source.example.com", "released-follow.example.com", "plain.example.com"} {
		if w.WaitAtZone[name] {
			t.Fatalf("%s unexpectedly set WaitAtZone=true", name)
		}
	}
}

// ADR 0138, section 8, part d1 (D2, D7): runtime test of Nameservers.WaitAt,
// Wait, and waitServers covering slow polling, missing nameserver timeout
// diagnostics, and empty-list fallback to Wait.
func TestNameserversWaitAtAndWaitRuntime(t *testing.T) {
	t.Parallel()
	// 1. Slow nameserver answers on 2nd poll -> WaitAt succeeds.
	polls := map[string]int{}
	w := Nameservers{
		Within: 200 * time.Millisecond,
		Every:  5 * time.Millisecond,
		check: func(_ context.Context, ns, name, value string) bool {
			if name != "_acme-challenge.app.example.com" || value != "tok-1" {
				return false
			}
			polls[ns]++
			return ns == "ns1.hetzner.com" || polls[ns] >= 2
		},
	}
	if err := w.WaitAt(t.Context(), []string{"ns1.hetzner.com", "ns2.hetzner.com"}, "_acme-challenge.app.example.com", "tok-1"); err != nil {
		t.Fatalf("WaitAt with slow secondary: %v", err)
	}
	if polls["ns1.hetzner.com"] != 1 || polls["ns2.hetzner.com"] != 2 {
		t.Fatalf("poll counts = %v, want ns1=1 ns2=2", polls)
	}

	// 2. Missing nameserver never answers -> times out naming only the missing server.
	wTimeout := Nameservers{
		Within: 30 * time.Millisecond,
		Every:  5 * time.Millisecond,
		check: func(_ context.Context, ns, _, _ string) bool {
			return ns == "ns1.hetzner.com"
		},
	}
	err := wTimeout.WaitAt(t.Context(), []string{"ns1.hetzner.com", "ns2.hetzner.com"}, "_acme-challenge.app.example.com", "tok-2")
	if err == nil || !strings.Contains(err.Error(), "the zone's nameservers ns2.hetzner.com didn't answer _acme-challenge.app.example.com's challenge record within") {
		t.Fatalf("WaitAt timeout err = %v, want missing ns2 diagnostic", err)
	}

	// 3. Empty nameservers passed to WaitAt falls back to Wait (lookupNS).
	var lookedUp []string
	var asked []string
	wFallback := Nameservers{
		Within: 100 * time.Millisecond,
		Every:  5 * time.Millisecond,
		lookupNS: func(_ context.Context, name string) ([]string, error) {
			lookedUp = append(lookedUp, name)
			return []string{"ada.ns.cloudflare.com"}, nil
		},
		check: func(_ context.Context, ns, _, _ string) bool {
			asked = append(asked, ns)
			return true
		},
	}
	if err := wFallback.WaitAt(t.Context(), nil, "_acme-challenge.app.example.com", "tok-3"); err != nil {
		t.Fatalf("WaitAt empty fallback: %v", err)
	}
	if !slices.Equal(lookedUp, []string{"_acme-challenge.app.example.com"}) || !slices.Equal(asked, []string{"ada.ns.cloudflare.com"}) {
		t.Fatalf("fallback lookupNS=%v asked=%v", lookedUp, asked)
	}
}

// ADR 0138, section 8, part d1: solver.write returns the written zone's
// assigned authoritative nameservers so handed-off move propagation waits don't
// stall on a host resolver caching the retiring provider's NS records.
func TestSolverWriteReturnsZoneNameservers(t *testing.T) {
	t.Parallel()
	const tok = "hz-waitat-token-0123456789abcdefghijklmnopqrstuvwxyz"
	fake := hztest.New(tok, "example.com")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	m := newManager(t)
	api := &dnsproviders.Hetzner{Token: tok, Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	zones, err := api.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %v, %v", zones, err)
	}
	s := &solver{
		m:         m,
		providers: map[string]dnsproviders.API{"hetzner": api},
		zones:     map[string][]dnsproviders.Zone{"hetzner": zones},
	}
	defer s.cleanup(t.Context())
	ns, err := s.write(t.Context(), "hetzner", "app.example.com", "challenge-val")
	if err != nil {
		t.Fatalf("solver.write: %v", err)
	}
	if !slices.Equal(dnsproviders.NormalizeNameservers(ns), dnsproviders.HetznerDefaultNameservers) {
		t.Fatalf("solver.write returned nameservers %v, want %v", ns, dnsproviders.HetznerDefaultNameservers)
	}
	// Verify Nameservers implements nameserverWaiter.
	var w Waiter = Nameservers{}
	if _, ok := w.(nameserverWaiter); !ok {
		t.Fatal("Nameservers does not implement nameserverWaiter")
	}
}

type offlineAgents struct{}

func (offlineAgents) Agent(string) (resource.Agent, bool) { return nopAgent{}, true }

type nopAgent struct{}

func (nopAgent) Plan(_ context.Context, desired []resource.Desired) ([]resource.Step, error) {
	out := make([]resource.Step, len(desired))
	for i := range desired {
		out[i] = resource.Step{Ref: desired[i].Ref, Action: resource.ActionCreate}
	}
	return out, nil
}
func (nopAgent) Apply(context.Context, resource.Step, proto.Message) error { return nil }
func (nopAgent) Observe(_ context.Context, refs []resource.Ref) ([]proto.Message, error) {
	return make([]proto.Message, len(refs)), nil
}

type nopPublisher struct{}

func (nopPublisher) Plan(context.Context, string, []revision.PublishRoute, []revision.PublishProvider) (map[resource.Ref][]resource.Step, error) {
	return nil, nil
}

func (nopPublisher) Apply(context.Context, string, revision.PublishRoute, resource.ProviderStep) (string, error) {
	return "", nil
}

// U2: the shared-certificate no-drop rule protects covered names while the
// current certificate has at least 72h of validity left, and allows dropping a
// failing name once near expiry or expired so the other names are not stranded.
func TestProtectSharedDropRespectsExpiryMargin(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sharedWant := &want{Holder: "crt_wild", Shared: true, Names: []string{"*.example.com", "*.example.org"}}
	nonSharedWant := &want{Holder: "srv_1", Names: []string{"app.example.com", "shop.example.org"}}

	for _, tc := range []struct {
		name   string
		w      *want
		s      *held
		failed []string
		want   bool
	}{
		{
			name:   "valid with 10d left protects covered name",
			w:      sharedWant,
			s:      &held{Gen: 1, Names: []string{"*.example.com", "*.example.org"}, NotAfter: now.Add(10 * 24 * time.Hour)},
			failed: []string{"*.example.com"},
			want:   true,
		},
		{
			name:   "within 72h margin allows drop",
			w:      sharedWant,
			s:      &held{Gen: 1, Names: []string{"*.example.com", "*.example.org"}, NotAfter: now.Add(48 * time.Hour)},
			failed: []string{"*.example.com"},
			want:   false,
		},
		{
			name:   "already expired allows drop",
			w:      sharedWant,
			s:      &held{Gen: 1, Names: []string{"*.example.com", "*.example.org"}, NotAfter: now.Add(-1 * time.Hour)},
			failed: []string{"*.example.com"},
			want:   false,
		},
		{
			name:   "newly added uncovered name allows drop even with margin",
			w:      sharedWant,
			s:      &held{Gen: 1, Names: []string{"*.example.org"}, NotAfter: now.Add(30 * 24 * time.Hour)},
			failed: []string{"*.example.com"},
			want:   false,
		},
		{
			name:   "first issuance with zero NotAfter allows drop",
			w:      sharedWant,
			s:      &held{},
			failed: []string{"*.example.com"},
			want:   false,
		},
		{
			name:   "non-shared server holder keeps drop behavior",
			w:      nonSharedWant,
			s:      &held{Gen: 1, Names: []string{"app.example.com", "shop.example.org"}, NotAfter: now.Add(30 * 24 * time.Hour)},
			failed: []string{"app.example.com"},
			want:   false,
		},
	} {
		if got := protectSharedDrop(tc.w, tc.s, tc.failed, now); got != tc.want {
			t.Errorf("%s: protectSharedDrop = %v, want %v", tc.name, got, tc.want)
		}
	}
}
