// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	hetznerDNSToken = "hz-dns-token-s3cret-0123456789abcdefghij"
	hetznerROToken  = "hz-ro-token-s3cret-0123456789abcdefghijk"
)

type fakeCloudProvider struct {
	provision.Provider
	validToken string
}

func (f fakeCloudProvider) Check(_ context.Context) error { return nil }

// An admin connects Hetzner DNS with a standalone Read & Write token, sees a
// read-only token refused with its fix, and can also connect Hetzner DNS by
// reusing the connected Hetzner Cloud token (blocking Cloud disconnect while
// DNS depends on it).
func TestAnAdminConnectsHetznerDNSAndReusesCloudToken(t *testing.T) {
	t.Parallel()
	hz := hztest.New(hetznerDNSToken, "example.com", "example.org")
	hz.Tokens[hetznerROToken] = hztest.Token{Write: false}
	hzSrv := httptest.NewServer(hz)
	t.Cleanup(hzSrv.Close)

	f := startFreshFullConfig(t, store.SQLite, func(cfg *Config) {
		cfg.HetznerDNSAPI = func(token string) dnsproviders.API {
			return &dnsproviders.Hetzner{Token: token, Base: hzSrv.URL + "/v1", Client: hzSrv.Client(), PollInterval: time.Millisecond}
		}
		cfg.HetznerAPI = func(token string) provision.Provider {
			return fakeCloudProvider{validToken: token}
		}
	})
	b := signedIn(t, f)
	c := changeClient(b, b.origin)
	dc := dockwellv1connect.NewDomainServiceClient(b, b.origin, connect.WithProtoJSON())

	// Read-only Hetzner token is refused with a fix and CAPABILITY_DNS = LACKS.
	ro, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider: "hetzner", ApiToken: hetznerROToken, Zones: []string{"example.com"},
	}))
	if err != nil {
		t.Fatalf("CheckDnsProvider read-only: %v", err)
	}
	if ro.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_CANT_WRITE {
		t.Fatalf("read-only state = %v, want CANT_WRITE", ro.Msg.GetState())
	}
	if len(ro.Msg.GetZones()) != 1 || !strings.Contains(ro.Msg.GetZones()[0].GetDetail(), "Read & Write") {
		t.Fatalf("read-only zone detail = %+v", ro.Msg.GetZones())
	}
	hasLacksDNS := false
	for _, cap := range ro.Msg.GetCapabilities() {
		if cap.GetCapability() == dockwellv1.Capability_CAPABILITY_DNS &&
			cap.GetState() == dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS &&
			strings.Contains(cap.GetFixUrl(), "console.hetzner.cloud") {
			hasLacksDNS = true
		}
		if cap.GetCapability() == dockwellv1.Capability_CAPABILITY_TUNNELS ||
			cap.GetCapability() == dockwellv1.Capability_CAPABILITY_ZONE_SETTINGS {
			t.Fatalf("Hetzner reported Cloudflare-only capability: %+v", cap)
		}
	}
	if !hasLacksDNS {
		t.Fatalf("expected CAPABILITY_DNS LACKS with Hetzner Console fix URL, got %+v", ro.Msg.GetCapabilities())
	}

	// Connect Hetzner Cloud project first, then check & save Hetzner DNS reusing its token.
	applyReviewed := func(ch *dockwellv1.Change) {
		t.Helper()
		fp := ch.GetPlan().GetFingerprint()
		req := &dockwellv1.ApplyChangeRequest{
			Id: ch.GetId(), Fingerprint: fp,
			Proof: stepUpFor(t, b, dockwellv1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, ch.GetId()+":"+fp),
		}
		if _, err := c.ApplyChange(t.Context(), connect.NewRequest(req)); err != nil {
			t.Fatalf("ApplyChange %s: %v", ch.GetSummary(), err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			got, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: ch.GetId()}))
			if err != nil {
				t.Fatalf("GetChange %s: %v", ch.GetSummary(), err)
			}
			switch got.Msg.GetChange().GetState() {
			case dockwellv1.ChangeState_CHANGE_STATE_APPLIED:
				return
			case dockwellv1.ChangeState_CHANGE_STATE_APPLYING:
				if time.Now().After(deadline) {
					t.Fatalf("ApplyChange %s still applying", ch.GetSummary())
				}
				time.Sleep(10 * time.Millisecond)
			default:
				t.Fatalf("ApplyChange %s state = %v (%s)", ch.GetSummary(), got.Msg.GetChange().GetState(), got.Msg.GetChange().GetError())
			}
		}
	}
	cloudPlan, err := c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{ApiToken: hetznerDNSToken}))
	if err != nil {
		t.Fatalf("PlanHetznerProject connect: %v", err)
	}
	applyReviewed(cloudPlan.Msg.GetChange())

	reusedCheck, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Provider: "hetzner", UseCloudProject: true, Zones: []string{"example.com"},
	}))
	if err != nil || reusedCheck.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_WRITES {
		t.Fatalf("CheckDnsProvider(use_cloud_project) = %+v, %v", reusedCheck, err)
	}
	if left := hz.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("probe left records behind: %+v", left)
	}

	planned := propose(t, c, "Use Hetzner DNS", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, UseCloudProject: true, EveryProject: true,
	}))
	done := apply(t, c, planned)
	for _, text := range []string{protojson.Format(planned), protojson.Format(done)} {
		if strings.Contains(text, hetznerDNSToken) {
			t.Errorf("change leaked Hetzner token: %s", text)
		}
	}

	// ListDnsProviders reports provider="hetzner" and use_cloud_project=true without leaking the token.
	list, err := dc.ListDnsProviders(t.Context(), connect.NewRequest(&dockwellv1.ListDnsProvidersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if ps := list.Msg.GetProviders(); len(ps) != 1 || ps[0].GetProvider() != "hetzner" || !ps[0].GetUseCloudProject() || !slices.Equal(ps[0].GetZones(), []string{"example.com"}) {
		t.Fatalf("ListDnsProviders = %+v", ps)
	}

	// Disconnecting Hetzner Cloud while Hetzner DNS uses its token is refused with a clear fix.
	_, err = c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{Disconnect: true}))
	if err == nil || !strings.Contains(err.Error(), "Hetzner DNS") {
		t.Fatalf("expected Hetzner Cloud disconnect to be refused while DNS uses its token, got %v", err)
	}

	// Switch Hetzner DNS to its own standalone token, then disconnecting Hetzner Cloud succeeds.
	apply(t, c, propose(t, c, "Give Hetzner DNS its own token", dnsEdit("hetzner", &resourcev1.DnsProvider{
		Provider: "hetzner", Zones: []string{"example.com"}, ApiToken: hetznerDNSToken, EveryProject: true,
	})))
	discPlan, err := c.PlanHetznerProject(t.Context(), connect.NewRequest(&dockwellv1.PlanHetznerProjectRequest{Disconnect: true}))
	if err != nil {
		t.Fatalf("PlanHetznerProject disconnect after switching DNS token: %v", err)
	}
	applyReviewed(discPlan.Msg.GetChange())

	// Saved Hetzner DNS provider still checks cleanly with its own token.
	after, err := dc.CheckDnsProvider(t.Context(), connect.NewRequest(&dockwellv1.CheckDnsProviderRequest{
		Name: "hetzner", Zones: []string{"example.com"},
	}))
	if err != nil || after.Msg.GetState() != dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_WRITES {
		t.Fatalf("saved Hetzner DNS check after Cloud disconnect = %+v, %v", after, err)
	}
}
