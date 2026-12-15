// SPDX-License-Identifier: AGPL-3.0-only

package certificate

import (
	"slices"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// A certificate's names are written as DNS names them, with a wildcard only as a
// whole first label, and what no authority issues is refused, saying what to write.
func TestACertificatesNames(t *testing.T) {
	c := &resourcev1.DnsCertificate{Domains: []string{"Example.com.", "*.EXAMPLE.com"}, DnsProvider: "cloudflare"}
	if err := (Type{}).Validate(c); err != nil || !slices.Equal(c.GetDomains(), []string{"*.example.com", "example.com"}) {
		t.Errorf("domains = %q, %v", c.GetDomains(), err)
	}
	for _, c := range []struct {
		c    *resourcev1.DnsCertificate
		says string
	}{
		{&resourcev1.DnsCertificate{DnsProvider: "cloudflare"}, "needs the names"},
		{&resourcev1.DnsCertificate{Domains: []string{"example.com"}}, "needs the DNS provider"},
		{&resourcev1.DnsCertificate{Domains: []string{"a.*.example.com"}, DnsProvider: "cloudflare"}, "first label"},
		{&resourcev1.DnsCertificate{Domains: []string{"*example.com"}, DnsProvider: "cloudflare"}, "first label"},
		{&resourcev1.DnsCertificate{Domains: []string{"*.com"}, DnsProvider: "cloudflare"}, "first label"},
		{&resourcev1.DnsCertificate{Domains: []string{"nas.home.local"}, DnsProvider: "cloudflare"}, "public domain"},
		{&resourcev1.DnsCertificate{Domains: []string{"example.com", "EXAMPLE.COM"}, DnsProvider: "cloudflare"}, "named twice"},
		{&resourcev1.DnsCertificate{Domains: []string{"example.com"}, DnsProvider: "Cloud Flare"}, "DNS provider"},
		{&resourcev1.DnsCertificate{Domains: []string{"example.com"}, DnsProvider: "cloudflare", Projects: []string{"shop"}}, "project's ID"},
	} {
		if err := (Type{}).Validate(c.c); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("Validate(%v) = %v, want %q", c.c, err, c.says)
		}
	}
	var many []string
	for i := range MaxNames + 1 {
		many = append(many, "n"+strings.Repeat("a", i%60+1)+string(rune('a'+i/60))+".example.com")
	}
	if err := (Type{}).Validate(&resourcev1.DnsCertificate{Domains: many, DnsProvider: "cloudflare"}); err == nil {
		t.Error("a certificate past 100 names was taken")
	}
}

// A wildcard covers one label, as an authority issues it.
func TestWhatACertificateCovers(t *testing.T) {
	for _, c := range []struct {
		name, host string
		want       bool
	}{
		{"*.example.com", "app.example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "a.b.example.com", false},
		{"*.example.com", "app.example.org", false},
		{"example.com", "example.com", true},
		{"example.com", "app.example.com", false},
	} {
		if got := Covers(c.name, c.host); got != c.want {
			t.Errorf("Covers(%s, %s) = %v", c.name, c.host, got)
		}
	}
	if z := ZoneOf([]string{"example.com", "eu.example.com"}, "*.eu.example.com"); z != "eu.example.com" {
		t.Errorf("ZoneOf = %q", z)
	}
	if z := ZoneOf([]string{"example.org"}, "app.example.com"); z != "" {
		t.Errorf("ZoneOf a name in no zone = %q", z)
	}
}

// Names that reach the panel's domain, as served or as saved, keep a shared
// certificate on the control server: a wildcard over it, the domain itself, and a
// name under it, whose key would set the panel's cookies (ADR 0088).
func TestWhatTouchesThePanel(t *testing.T) {
	panels := []string{"panel.example.com", "", "admin.example.org"}
	for _, c := range []struct {
		names []string
		want  bool
	}{
		{[]string{"*.example.com"}, true},
		{[]string{"panel.example.com"}, true},
		{[]string{"eu.panel.example.com"}, true},
		{[]string{"*.panel.example.com"}, true},
		{[]string{"shop.example.org", "admin.example.org"}, true},
		{[]string{"*.eu.example.com"}, false},
		{[]string{"shop.example.com", "panelexample.com"}, false},
	} {
		if got := TouchesPanel(c.names, panels); got != c.want {
			t.Errorf("TouchesPanel(%v) = %v", c.names, got)
		}
	}
	shared := []Shared{
		{ID: "crt_saved", Spec: &resourcev1.DnsCertificate{Domains: []string{"*.example.org"}, Projects: []string{"prj_shop"}}},
		{ID: "crt_eu", Spec: &resourcev1.DnsCertificate{Domains: []string{"*.eu.example.com"}, Projects: []string{"prj_shop"}}},
	}
	if c, ok := Serving(shared, "shop.example.org", "prj_shop", "srv_1", "srv_control", panels); ok {
		t.Errorf("a wildcard over the panel's saved domain serves another server: %s", c.ID)
	}
	if c, ok := Serving(shared, "shop.example.org", "prj_shop", "srv_control", "srv_control", panels); !ok || c.ID != "crt_saved" {
		t.Errorf("the control server's route under it: %v %v", c.ID, ok)
	}
	if c, ok := Serving(shared, "app.eu.example.com", "prj_shop", "srv_1", "srv_control", panels); !ok || c.ID != "crt_eu" {
		t.Errorf("a wildcard away from the panel: %v %v", c.ID, ok)
	}
	if _, ok := Serving(shared, "app.eu.example.com", "prj_blog", "srv_1", "srv_control", panels); ok {
		t.Error("a shared certificate served a project it doesn't name")
	}
}

// Deferred item 1: Serving prefers an exact single-wildcard certificate over a
// broader multi-domain certificate that sorts earlier in shared.
func TestServingPrefersExactWildcardOverBroaderCert(t *testing.T) {
	shared := []Shared{
		{
			ID:   "crt_a_broad",
			Name: "a-broad",
			Spec: &resourcev1.DnsCertificate{
				Domains:  []string{"app.example.com", "*.preview.example.com"},
				Projects: []string{"prj_shop"},
			},
		},
		{
			ID:   "crt_z_exact",
			Name: "z-preview-exact",
			Spec: &resourcev1.DnsCertificate{
				Domains:  []string{"*.preview.example.com"},
				Projects: []string{"prj_shop"},
			},
		},
	}
	c, ok := Serving(shared, "pr42-g1-web-123456.preview.example.com", "prj_shop", "srv_1", "srv_control", nil)
	if !ok || c.ID != "crt_z_exact" {
		t.Fatalf("Serving = (%q, %v), want crt_z_exact", c.ID, ok)
	}
	// Exact host still beats exact wildcard.
	shared = append(shared, Shared{
		ID:   "crt_host",
		Name: "host",
		Spec: &resourcev1.DnsCertificate{
			Domains:  []string{"pr42-g1-web-123456.preview.example.com"},
			Projects: []string{"prj_shop"},
		},
	})
	c, ok = Serving(shared, "pr42-g1-web-123456.preview.example.com", "prj_shop", "srv_1", "srv_control", nil)
	if !ok || c.ID != "crt_host" {
		t.Fatalf("Serving with exact host = (%q, %v), want crt_host", c.ID, ok)
	}
}

func TestANameOutsideTheZones(t *testing.T) {
	zones := []string{"example.com"}
	if n := Outside([]string{"*.example.com", "example.com"}, zones); n != "" {
		t.Errorf("Outside = %q", n)
	}
	if n := Outside([]string{"*.example.com", "app.example.net"}, zones); n != "app.example.net" {
		t.Errorf("Outside = %q, want the name in no zone", n)
	}
}

// H6: ProvingProvider honors the route's chosen publisher, picks a unique
// covering project-scoped provider, and returns "" + tied names on a tie rather
// than picking alphabetically.
func TestProvingProviderHonorsChoiceAndRefusesAlphabeticalTie(t *testing.T) {
	providers := map[string]*resourcev1.DnsProvider{
		"cloudflare": {Provider: "cloudflare", Zones: []string{"example.com"}, Projects: []string{"prj_1"}},
		"hetzner":    {Provider: "hetzner", Zones: []string{"example.com"}, Projects: []string{"prj_1"}},
	}
	// Chosen provider wins even when another provider sorts earlier alphabetically.
	if got := ProvingProvider(providers, "app.example.com", "prj_1", "hetzner"); got != "hetzner" {
		t.Fatalf("ProvingProvider(publisher=hetzner) = %q, want hetzner", got)
	}
	// On a tie with no chosen publisher, return "" and both tied names (never pick cloudflare alphabetically).
	picked, tied := ProvingProviderChoice(providers, "app.example.com", "prj_1", "")
	if picked != "" || len(tied) != 2 || tied[0] != "cloudflare" || tied[1] != "hetzner" {
		t.Fatalf("ProvingProviderChoice(tie) = %q, %v; want empty picked and [cloudflare hetzner]", picked, tied)
	}
	if got := ProvingProvider(providers, "app.example.com", "prj_1", ""); got != "" {
		t.Fatalf("ProvingProvider(tie) = %q, want empty", got)
	}
	// A more specific zone breaks the tie cleanly.
	providers["hetzner"].Zones = []string{"sub.example.com"}
	if got := ProvingProvider(providers, "app.sub.example.com", "prj_1", ""); got != "hetzner" {
		t.Fatalf("ProvingProvider(more specific zone) = %q, want hetzner", got)
	}
}

// Q1: RouteProof is the one question the certificate manager and a plan ask.
// Every-project reach proves only a name the route holds at that provider;
// a released route proves through its pin; nothing falls back past an explicit
// provider.
func TestRouteProofFollowsTheRoutesHoldOnItsName(t *testing.T) {
	t.Parallel()
	every := &resourcev1.DnsProvider{Provider: "hetzner", Zones: []string{"example.com"}, EveryProject: true}
	named := &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, Projects: []string{"prj_1"}}
	both := &resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"example.com"}, EveryProject: true, Projects: []string{"prj_1"}}
	published := func(provider string) *resourcev1.Route {
		return &resourcev1.Route{Domain: "app.example.com", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{Provider: provider, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}}
	}
	released := func(pin, zone string) *resourcev1.Route {
		return &resourcev1.Route{Domain: "app.example.com", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
			Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, CertificateDnsProvider: pin, CertificateDnsZoneId: zone,
		}}
	}
	for _, tc := range []struct {
		name      string
		providers map[string]*resourcev1.DnsProvider
		route     *resourcev1.Route
		held      Held
		want      string
		zone      string
	}{
		{"every-project publisher with a receipt", map[string]*resourcev1.DnsProvider{"hetzner": every}, published("hetzner"), Held{"hetzner": "z1"}, "hetzner", "z1"},
		{"every-project publisher holding nothing", map[string]*resourcev1.DnsProvider{"hetzner": every}, published("hetzner"), nil, "", ""},
		{"every-project publisher, held elsewhere only", map[string]*resourcev1.DnsProvider{"hetzner": every, "cloudflare": named}, published("hetzner"), Held{"cloudflare": "z2"}, "", ""},
		{"named publisher holding nothing yet", map[string]*resourcev1.DnsProvider{"cloudflare": named}, published("cloudflare"), nil, "cloudflare", ""},
		{"every-project publisher that also names the project", map[string]*resourcev1.DnsProvider{"cloudflare": both}, published("cloudflare"), nil, "cloudflare", ""},
		{"released to an every-project pin", map[string]*resourcev1.DnsProvider{"hetzner": every}, released("hetzner", "z1"), nil, "hetzner", "z1"},
		{"pin to a disconnected provider", map[string]*resourcev1.DnsProvider{"cloudflare": named}, released("hetzner", "z1"), nil, "", ""},
		{"a pin never overrides a publisher", map[string]*resourcev1.DnsProvider{"hetzner": every, "cloudflare": named}, func() *resourcev1.Route {
			r := published("cloudflare")
			r.Publish.CertificateDnsProvider = "hetzner"
			return r
		}(), nil, "cloudflare", ""},
		{"no publisher, one named provider", map[string]*resourcev1.DnsProvider{"cloudflare": named, "hetzner": every}, released("", ""), nil, "cloudflare", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, zone, _ := RouteProof(tc.providers, tc.route, "prj_1", tc.held)
			if got != tc.want || zone != tc.zone {
				t.Fatalf("RouteProof = (%q, %q), want (%q, %q)", got, zone, tc.want, tc.zone)
			}
		})
	}
}
