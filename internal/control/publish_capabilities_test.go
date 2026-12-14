// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/store"
)

// tunnelToken is a second token, for tunnels alone.
const tunnelToken = "cf-tunnel-token-s3cret-0123456789abcdefg"

func capabilityOf(r *dockwellv1.CheckDnsProviderResponse, c dockwellv1.Capability) *dockwellv1.ProviderCapability {
	for _, pc := range r.GetCapabilities() {
		if pc.GetCapability() == c {
			return pc
		}
	}
	return nil
}

// A provider's check says what its token can do for publishing, each right on its
// own, read from its own record, with each zone's SSL mode and account; a second
// token answers for tunnels; no token is in any answer (ADR 0104, section 6).
func TestTheCheckSaysWhatATokenCanPublish(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	dc := dockwellv1connect.NewDomainServiceClient(b, b.origin, connect.WithProtoJSON())
	cf := f.cloudflare
	cf.Tokens[dnsToken] = cftest.Token{
		Reads: []string{"example.com", "example.org"}, Writes: []string{"example.com", "example.org"}, Account: true,
		Rights: []string{"Zone Read", "DNS Write", "Zone Settings Read", "Account API Tokens Read"},
	}
	cf.SSL = map[string]string{"example.org": "flexible"}
	cf.AddTunnel(&cftest.Tunnel{ID: "327d9d41-b009-413d-8494-7eeeefb3ed2a", Name: "web-1"})
	cf.AddTunnel(&cftest.Tunnel{ID: "427d9d41-b009-413d-8494-7eeeefb3ed2a", Name: "web-2"})

	got, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{Provider: "cloudflare", ApiToken: dnsToken, Zones: []string{"example.com", "example.org"}}))
	if err != nil {
		t.Fatal(err)
	}
	m := got.Msg
	if own := capabilityOf(m, dockwellv1.Capability_CAPABILITY_OWN_RIGHTS); own.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_HAS {
		t.Errorf("own rights: %v", own)
	}
	tun := capabilityOf(m, dockwellv1.Capability_CAPABILITY_TUNNELS)
	if tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS || tun.GetDetail() != "The token lacks Cloudflare Tunnel edit" ||
		tun.GetFixUrl() != "https://dash.cloudflare.com/"+cftest.Account+"/api-tokens" {
		t.Errorf("tunnels: %v", tun)
	}
	if m.GetMakesTokens() {
		t.Error("a token without API Tokens Write doesn't make tokens")
	}
	for _, z := range m.GetZones() {
		want := map[string]string{"example.com": "full", "example.org": "flexible"}[z.GetZone()]
		if z.GetSslMode() != want || z.GetAccountId() != cftest.Account || !z.GetWrites() {
			t.Errorf("zone %v", z)
		}
	}

	// Saved with a second token for tunnels, the check of the saved provider has it
	// answer for them, and nothing shows either token.
	cf.Tokens[tunnelToken] = cftest.Token{Reads: []string{"example.com"}, Account: true, Rights: []string{"Cloudflare Tunnel Write", "Account API Tokens Read"}}
	c := changeClient(b, b.origin)
	apply(t, c, propose(t, c, "Write DNS and publish through Cloudflare", dnsEdit("cloudflare", &resourcev1.DnsProvider{
		Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: dnsToken, TunnelApiToken: tunnelToken,
	})))
	saved, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{Name: "cloudflare", Zones: []string{"example.com"}}))
	if err != nil {
		t.Fatal(err)
	}
	if tun := capabilityOf(saved.Msg, dockwellv1.Capability_CAPABILITY_TUNNELS); tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_HAS || saved.Msg.GetTunnels() != 2 {
		t.Errorf("with a second token: %v, %d tunnels", tun, saved.Msg.GetTunnels())
	}
	listed, err := dc.ListDnsProviders(t.Context(), connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{}))
	if err != nil || len(listed.Msg.GetProviders()) != 1 || !listed.Msg.GetProviders()[0].GetTunnelApiTokenSet() {
		t.Fatalf("listed: %v %v", listed, err)
	}
	for _, msg := range []proto.Message{m, saved.Msg, listed.Msg} {
		text := protojson.Format(msg)
		if strings.Contains(text, dnsToken) || strings.Contains(text, tunnelToken) {
			t.Fatalf("a token in an answer: %s", text)
		}
	}

	// Typing a second tunnel token before saving checks it live without saving it.
	typed, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider:       "cloudflare",
		ApiToken:       dnsToken,
		TunnelApiToken: tunnelToken,
		Zones:          []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider with typed tunnel token: %v", err)
	}
	if tun := capabilityOf(typed.Msg, dockwellv1.Capability_CAPABILITY_TUNNELS); tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_HAS || typed.Msg.GetTunnels() != 2 {
		t.Errorf("typed second token: %v, %d tunnels", tun, typed.Msg.GetTunnels())
	}
	if text := protojson.Format(typed.Msg); strings.Contains(text, dnsToken) || strings.Contains(text, tunnelToken) {
		t.Fatalf("a typed token leaked in answer: %s", text)
	}

	// Clearing the saved second token during a check falls back to the main token for tunnels.
	cleared, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Name:                "cloudflare",
		Zones:               []string{"example.com"},
		ClearTunnelApiToken: true,
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider with clear_tunnel_api_token: %v", err)
	}
	if tun := capabilityOf(cleared.Msg, dockwellv1.Capability_CAPABILITY_TUNNELS); tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS {
		t.Errorf("cleared second token should fall back to main token lacking tunnels: %v", tun)
	}

	// Passing both tunnel_api_token and clear_tunnel_api_token is refused.
	if _, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Name:                "cloudflare",
		TunnelApiToken:      tunnelToken,
		ClearTunnelApiToken: true,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("both tunnel_api_token and clear_tunnel_api_token: got %v, want InvalidArgument", err)
	}

	// Tunnels token is refused for non-Cloudflare providers.
	if _, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider:       "hetzner",
		ApiToken:       dnsToken,
		TunnelApiToken: tunnelToken,
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("hetzner with tunnel_api_token: got %v, want InvalidArgument", err)
	}

	// D1: A wrong/revoked second tunnel token fails verification as LACKS with
	// TunnelTokenVerified=false, never quietly passing as Unknown.
	wrongSecond, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider:       "cloudflare",
		ApiToken:       dnsToken,
		TunnelApiToken: "wrong-tunnel-token-0123456789abcdefg",
		Zones:          []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider with wrong tunnel token: %v", err)
	}
	if tun := capabilityOf(wrongSecond.Msg, dockwellv1.Capability_CAPABILITY_TUNNELS); tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS ||
		wrongSecond.Msg.GetTunnelTokenVerified() || !strings.Contains(tun.GetDetail(), "wrong or revoked") || wrongSecond.Msg.GetTunnels() != 0 {
		t.Errorf("wrong second tunnel token: %v, verified=%v, tunnels=%d", tun, wrongSecond.Msg.GetTunnelTokenVerified(), wrongSecond.Msg.GetTunnels())
	}

	// D1: A verified second tunnel token without Tunnel edit reports LACKS with
	// TunnelTokenVerified=true and a clear detail.
	const dnsOnlySecond = "cf-dns-only-second-0123456789abcdefg"
	cf.Tokens[dnsOnlySecond] = cftest.Token{Reads: []string{"example.com"}, Account: true, Rights: []string{"Zone Read", "DNS Write", "Account API Tokens Read"}}
	lacksSecond, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider:       "cloudflare",
		ApiToken:       dnsToken,
		TunnelApiToken: dnsOnlySecond,
		Zones:          []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider with DNS-only tunnel token: %v", err)
	}
	if tun := capabilityOf(lacksSecond.Msg, dockwellv1.Capability_CAPABILITY_TUNNELS); tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS ||
		!lacksSecond.Msg.GetTunnelTokenVerified() || !strings.Contains(tun.GetDetail(), "lacks Cloudflare Tunnel edit") {
		t.Errorf("DNS-only second tunnel token: %v, verified=%v", tun, lacksSecond.Msg.GetTunnelTokenVerified())
	}

	// D1 + D6 + D7: A verified user tunnel token lacking API Tokens Read reports
	// UNKNOWN with TunnelTokenVerified=true and the user tokens page as TunnelTokenUrl,
	// while the account main token keeps its account page as TokenUrl.
	const blindUserTunnel = "cf-blind-user-tunnel-0123456789abcdef"
	cf.Tokens[blindUserTunnel] = cftest.Token{Reads: []string{"example.com"}, Rights: []string{"Cloudflare Tunnel Write"}}
	blindSecond, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider:       "cloudflare",
		ApiToken:       dnsToken,
		TunnelApiToken: blindUserTunnel,
		Zones:          []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider with blind user tunnel token: %v", err)
	}
	if tun := capabilityOf(blindSecond.Msg, dockwellv1.Capability_CAPABILITY_TUNNELS); tun.GetState() != dockwellv1.CapabilityState_CAPABILITY_STATE_UNKNOWN ||
		!blindSecond.Msg.GetTunnelTokenVerified() ||
		blindSecond.Msg.GetTokenUrl() != "https://dash.cloudflare.com/"+cftest.Account+"/api-tokens" ||
		blindSecond.Msg.GetTunnelTokenUrl() != "https://dash.cloudflare.com/profile/api-tokens" {
		t.Errorf("blind user tunnel token: %v, verified=%v, tokenUrl=%q, tunnelTokenUrl=%q",
			tun, blindSecond.Msg.GetTunnelTokenVerified(), blindSecond.Msg.GetTokenUrl(), blindSecond.Msg.GetTunnelTokenUrl())
	}

	// D6 + D7: When only the second token can make credentials, MakesTokens and
	// TunnelTokenMakesTokens are true while MainTokenMakesTokens stays false.
	const makerTunnel = "cf-maker-tunnel-0123456789abcdefghijk"
	cf.Tokens[makerTunnel] = cftest.Token{Reads: []string{"example.com"}, Rights: []string{"Cloudflare Tunnel Write", "API Tokens Write"}}
	makerResp, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider:       "cloudflare",
		ApiToken:       dnsToken,
		TunnelApiToken: makerTunnel,
		Zones:          []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider with credential-making tunnel token: %v", err)
	}
	if !makerResp.Msg.GetMakesTokens() || makerResp.Msg.GetMainTokenMakesTokens() || !makerResp.Msg.GetTunnelTokenMakesTokens() {
		t.Errorf("maker flags: makes=%v main=%v tunnel=%v",
			makerResp.Msg.GetMakesTokens(), makerResp.Msg.GetMainTokenMakesTokens(), makerResp.Msg.GetTunnelTokenMakesTokens())
	}

	// D8: Checking a newly typed main token alongside a saved provider's tunnel
	// token records dns_provider.check_typed on Activity, not dns_provider.check.
	const newMainToken = "cf-new-main-token-0123456789abcdefgh"
	cf.Tokens[newMainToken] = cftest.Token{
		Reads: []string{"example.com"}, Writes: []string{"example.com"}, Account: true,
		Rights: []string{"Zone Read", "DNS Write", "Zone Settings Read", "Account API Tokens Read"},
	}
	beforeEvts, err := eventClient(b, b.origin).ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	countAction := func(evts []*dockwellv1.Event, action string) int {
		n := 0
		for _, e := range evts {
			if e.GetAction() == action {
				n++
			}
		}
		return n
	}
	checksBefore := countAction(beforeEvts.Msg.GetEvents(), "dns_provider.check")
	typedBefore := countAction(beforeEvts.Msg.GetEvents(), "dns_provider.check_typed")
	if _, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Name:     "cloudflare",
		ApiToken: newMainToken,
		Zones:    []string{"example.com"},
	})); err != nil {
		t.Fatalf("CheckDnsProvider with newly typed main token: %v", err)
	}
	afterEvts, err := eventClient(b, b.origin).ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := countAction(afterEvts.Msg.GetEvents(), "dns_provider.check"); got != checksBefore {
		t.Errorf("dns_provider.check count changed from %d to %d for a newly typed main token", checksBefore, got)
	}
	if got := countAction(afterEvts.Msg.GetEvents(), "dns_provider.check_typed"); got != typedBefore+1 {
		t.Errorf("dns_provider.check_typed count = %d, want %d", got, typedBefore+1)
	}
}
