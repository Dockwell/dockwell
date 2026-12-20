// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"math"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func (s *traceStand) ingress(t *testing.T, ctx context.Context) *dockwellv1.ListIngressResponse { //nolint:revive // a test helper
	t.Helper()
	s.advance(61 * 1e9)
	res, err := s.h.ListIngress(ctx, connect.NewRequest(&dockwellv1.ListIngressRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg
}

func ingressRow(res *dockwellv1.ListIngressResponse, id string) *dockwellv1.IngressServer {
	for _, r := range res.GetServers() {
		if r.GetServerId() == id {
			return r
		}
	}
	return nil
}

// otherFleet adds a fleet domain of the other project on web-1 and web-2.
func (s *traceStand) otherFleet() {
	s.apply(revision.Edit{
		Ref: resource.Ref{Kind: route.Kind, Scope: s.envB, Name: "r-other"}, Servers: []string{"srv_1", "srv_2"},
		Spec: &resourcev1.Route{Domain: "other.example.com", Service: "docs", Port: 80, Fleet: &resourcev1.RouteFleet{}},
	})
}

// A share is of connections over the caller's own fleet domains: each sample is
// counted once per ingress server and upstream address, so routes sharing an
// upstream count it once; and another project's traffic on the same servers
// moves nobody's share but its own developers' and an admin's (ADR 0144).
func TestListIngressSharesOnceOverTheCallersDomains(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.otherFleet()
		s.status["srv_1"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
				{Environment: s.envA, Name: "r-shop", Address: "172.18.0.5:80", FleetAddress: "10.210.0.1:80", Sampled: 30, Healthy: true},
				// The same upstream, under another route of the domain: counted once.
				{Environment: s.envA, Name: "r-members", Address: "172.18.0.5:80", FleetAddress: "10.210.0.1:80", Sampled: 30, Healthy: true},
				{Environment: s.envB, Name: "r-other", Address: "172.18.0.9:80", FleetAddress: "10.210.0.9:80", Sampled: 1000, Healthy: true},
			}}, nil
		}
		s.status["srv_2"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
				{Environment: s.envA, Name: "r-shop", FleetAddress: "10.210.0.2:80", Sampled: 10, Healthy: true},
			}}, nil
		}
		dev := s.ingress(t, s.as(store.RoleDeveloper, s.projA))
		if got := ingressRow(dev, "srv_1").GetShare(); math.Abs(got-0.75) > 1e-9 {
			t.Fatalf("web-1's share for a developer of the shop: %v, want 0.75", got)
		}
		for _, r := range dev.GetServers() {
			if slices.ContainsFunc(r.GetDomains(), func(d *dockwellv1.IngressDomain) bool { return d.GetDomain() == "other.example.com" }) {
				t.Fatalf("%s lists another project's domain to a developer of the shop", r.GetName())
			}
		}
		admin := s.ingress(t, s.admin())
		if got := ingressRow(admin, "srv_1").GetShare(); math.Abs(got-1030.0/1040.0) > 1e-9 {
			t.Fatalf("web-1's share for an admin: %v", got)
		}
	})
}

// Each state: Serving, Serving some, Not serving, Leaving and Unknown, which never
// counts as serving.
func TestListIngressSaysEachState(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		admin := s.admin()
		res := s.ingress(t, admin)
		if r := ingressRow(res, "srv_1"); r.GetState() != dockwellv1.IngressState_INGRESS_STATE_SERVING || r.GetServingCount() != 1 {
			t.Fatalf("web-1: %v", r)
		}
		if res.GetSummary().GetServing() != 2 || res.GetSummary().GetTotal() != 2 {
			t.Fatalf("summary %v", res.GetSummary())
		}
		// web-2 serves the shop and not the other project's domain.
		s.otherFleet()
		s.serving["srv_2"] = true
		s.h.Fleet.Serving = func(server, domain string) (bool, bool) {
			return server != "srv_2" || domain == "shop.example.com", true
		}
		if r := ingressRow(s.ingress(t, admin), "srv_2"); r.GetState() != dockwellv1.IngressState_INGRESS_STATE_SERVING_SOME || r.GetServingCount() != 1 || len(r.GetDomains()) != 2 {
			t.Fatalf("web-2 serving some: %v", r)
		}
		s.servers[1].Connection = dockwellv1.Connection_CONNECTION_UNREACHABLE
		if r := ingressRow(s.ingress(t, admin), "srv_2"); r.GetState() != dockwellv1.IngressState_INGRESS_STATE_NOT_SERVING || r.GetProblem() != dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OFFLINE {
			t.Fatalf("web-2 down: %v", r)
		}
		s.servers[1].Connection = dockwellv1.Connection_CONNECTION_CONNECTED
		s.status["srv_2"] = func(context.Context) (*agentv1.FleetStatusResult, error) { return nil, errors.New("agent away") }
		res = s.ingress(t, admin)
		if r := ingressRow(res, "srv_2"); r.GetState() != dockwellv1.IngressState_INGRESS_STATE_UNKNOWN || r.GetServingCount() != 0 {
			t.Fatalf("web-2 with no status: %v", r)
		}
		if res.GetSummary().GetServing() != 1 {
			t.Fatalf("an unknown server counted as serving: %v", res.GetSummary())
		}
		// web-3 leaves a domain whose records its owner keeps.
		s.apply(revision.Edit{
			Ref: resource.Ref{Kind: route.Kind, Scope: s.envA, Name: "r-own"}, Servers: []string{"srv_1", "srv_3"},
			Spec: &resourcev1.Route{Domain: "own.example.org", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{
				OwnerDns: true,
				Leaving:  []*resourcev1.RouteFleetLeaving{{ServerId: "srv_3", SinceUnix: s.now().Unix()}},
			}},
		})
		s.status["srv_3"] = s.status["srv_1"]
		if r := ingressRow(s.ingress(t, admin), "srv_3"); r.GetState() != dockwellv1.IngressState_INGRESS_STATE_LEAVING {
			t.Fatalf("web-3 leaving: %v", r)
		}
	})
}

// What a server needs is the first that applies, and only an action the caller may
// take: an install admin brings a server back, sends a certificate or turns on the
// private network; a developer is shown none of them (ADR 0144).
func TestListIngressOffersTheFirstNeedTheCallerMayAct(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		admin, dev := s.admin(), s.as(store.RoleDeveloper, s.projA)
		s.servers[1].Connection = dockwellv1.Connection_CONNECTION_UNREACHABLE
		s.status["srv_1"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{RemotesClosed: true, Upstreams: []*agentv1.FleetUpstreamStatus{{Environment: s.envA, Name: "r-shop", Healthy: true}}}, nil
		}
		res := s.ingress(t, admin)
		if n := ingressRow(res, "srv_2").GetNeed(); n.GetKind() != dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_BRING_BACK {
			t.Fatalf("web-2 down: %v", n)
		}
		if n := ingressRow(res, "srv_1").GetNeed(); n.GetKind() != dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_PRIVATE_NETWORK {
			t.Fatalf("web-1 can't reach other servers' replicas: %v", n)
		}
		for _, r := range s.ingress(t, dev).GetServers() {
			if r.GetNeed() != nil {
				t.Fatalf("a developer was offered %v on %s", r.GetNeed(), r.GetName())
			}
		}
		// A key of a domain whose records you keep waits: down still comes first.
		s.apply(revision.Edit{
			Ref: resource.Ref{Kind: route.Kind, Scope: s.envA, Name: "r-own"}, Servers: []string{"srv_1", "srv_2"},
			Spec: &resourcev1.Route{Domain: "own.example.org", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{OwnerDns: true}},
		})
		res = s.ingress(t, admin)
		if n := ingressRow(res, "srv_2").GetNeed(); n.GetKind() != dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_BRING_BACK {
			t.Fatalf("down first: %v", n)
		}
		if n := ingressRow(res, "srv_1").GetNeed(); n.GetKind() != dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_SEND_CERTIFICATE || n.GetDomain() != "own.example.org" {
			t.Fatalf("a waiting key before the private network: %v", n)
		}
	})
}

// A server's private address, and the agent's own words, reach an install admin
// alone (ADR 0144, slice 1's H1).
func TestListIngressShowsNoPrivateAddressToADeveloper(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.servers[0].Network.Ipv4 = &dockwellv1.PublicAddress{Address: "10.0.0.5"}
		s.servers[0].Ingress = &dockwellv1.IngressStatus{Problem: dockwellv1.IngressProblem_INGRESS_PROBLEM_SUBNET_TAKEN, Message: "the network orchard_default now has its subnet, 172.27.0.0/16"}
		dev := s.ingress(t, s.as(store.RoleDeveloper, s.projA))
		raw, err := protojson.Marshal(dev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "10.0.0.5") || strings.Contains(string(raw), "172.27") || strings.Contains(string(raw), "10.210.") {
			t.Fatalf("a developer's Ingress tab: %s", raw)
		}
		if r := ingressRow(dev, "srv_1"); r.GetIngressProblem() != dockwellv1.IngressProblem_INGRESS_PROBLEM_SUBNET_TAKEN {
			t.Fatalf("no code for the developer: %v", r)
		}
		admin := s.ingress(t, s.admin())
		if r := ingressRow(admin, "srv_1"); !slices.Contains(r.GetAddresses(), "10.0.0.5") || !strings.Contains(r.GetMessage(), "172.27") {
			t.Fatalf("the admin's row: %v", r)
		}
	})
}

// Local replicas are sampled by their own addresses though they share a fleet
// address: in a handoff, two of them and a drained one each count, once per
// address, however many routes list them (review M4).
func TestListIngressCountsEachLocalReplica(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.status["srv_1"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
				// A handoff: the old and new local replica share the fleet address.
				{Environment: s.envA, Name: "r-shop", Address: "172.18.0.5:80", FleetAddress: "10.210.0.1:80", Sampled: 10, Healthy: true},
				{Environment: s.envA, Name: "r-shop", Address: "172.18.0.6:80", FleetAddress: "10.210.0.1:80", Sampled: 20, Healthy: true},
				// The new one, under another route of the domain, and a drained one.
				{Environment: s.envA, Name: "r-members", Address: "172.18.0.6:80", FleetAddress: "10.210.0.1:80", Sampled: 20, Healthy: true},
				{Environment: s.envA, Name: "r-office", Address: "172.18.0.4:80", FleetAddress: "10.210.0.1:80", Sampled: 30, Draining: true},
			}}, nil
		}
		s.status["srv_2"] = func(context.Context) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{Upstreams: []*agentv1.FleetUpstreamStatus{
				{Environment: s.envA, Name: "r-shop", Address: "172.18.0.7:80", FleetAddress: "10.210.0.2:80", Sampled: 20, Healthy: true},
			}}, nil
		}
		res := s.ingress(t, s.admin())
		if got := ingressRow(res, "srv_1").GetShare(); math.Abs(got-0.75) > 1e-9 {
			t.Fatalf("web-1's share: %v, want 0.75 (10 + 20 + 30 of 80)", got)
		}
	})
}

// A domain not looked at yet is unchecked: never serving, and a server with nothing
// else to go by can't be told (review M3).
func TestListIngressNeverCountsAnUncheckedDomain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.h.Fleet.Serving = func(string, string) (bool, bool) { return false, false }
		res := s.ingress(t, s.admin())
		r := ingressRow(res, "srv_1")
		if r.GetServingCount() != 0 || r.GetState() != dockwellv1.IngressState_INGRESS_STATE_UNKNOWN || !r.GetDomains()[0].GetUnchecked() || r.GetDomains()[0].GetServing() {
			t.Fatalf("an unchecked domain: %v", r)
		}
		if res.GetSummary().GetServing() != 0 {
			t.Fatalf("unchecked servers counted as serving: %v", res.GetSummary())
		}
	})
}

// Copy records for a leaving server: offered while DNS still sends visitors to an
// address owner DNS last knew as its, even after its address changed; and its
// records carry a private address to an install admin alone (review M1, low).
func TestListIngressCopyRecordsGuardsAddresses(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newTraceStand(t, b)
		s.servers[0].Network.Ipv4 = &dockwellv1.PublicAddress{Address: "10.0.0.5"}
		s.apply(revision.Edit{
			Ref: resource.Ref{Kind: route.Kind, Scope: s.envA, Name: "r-own"}, Servers: []string{"srv_1", "srv_3"},
			Spec: &resourcev1.Route{Domain: "own.example.org", Service: "web", Port: 80, Fleet: &resourcev1.RouteFleet{
				OwnerDns: true,
				Leaving:  []*resourcev1.RouteFleetLeaving{{ServerId: "srv_3", SinceUnix: s.now().Unix()}},
			}},
		})
		if err := s.db.Update(t.Context(), func(tx *store.Tx) error {
			return revision.ConfirmKeys(t.Context(), tx, map[string][]string{"srv_1": {"fleet.own.example.org"}, "srv_3": {"fleet.own.example.org"}})
		}); err != nil {
			t.Fatal(err)
		}
		s.status["srv_3"] = s.status["srv_1"]
		seen := map[string]uint32{"192.0.2.3": 60, "10.0.0.5": 60}
		s.h.Fleet.Owner = &fleetingress.OwnerDNS{
			Records: &fleetingress.Records{DB: s.db, Now: s.now, Addresses: func() map[string][]netip.Addr {
				out := map[string][]netip.Addr{}
				for _, srv := range s.servers {
					if a, err := netip.ParseAddr(srv.GetNetwork().GetIpv4().GetAddress()); err == nil {
						out[srv.GetId()] = []netip.Addr{a}
					}
				}
				return out
			}},
			Servers:       func() []*dockwellv1.Server { return s.servers },
			Read:          func(context.Context, string) (map[string]uint32, bool) { return seen, true },
			KeysConfirmed: revision.KeysConfirmed,
		}
		copyOf := func(ctx context.Context) *dockwellv1.IngressNeed {
			t.Helper()
			n := ingressRow(s.ingress(t, ctx), "srv_3").GetNeed()
			if n.GetKind() != dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_COPY_RECORDS {
				t.Fatalf("web-3 leaving, still in DNS: %v", n)
			}
			return n
		}
		if n := copyOf(s.as(store.RoleDeveloper, s.projA)); slices.ContainsFunc(n.GetRecords(), func(l string) bool { return strings.Contains(l, "10.0.0.5") }) {
			t.Fatalf("a developer copies a private address: %v", n.GetRecords())
		}
		if n := copyOf(s.admin()); !slices.Equal(n.GetRecords(), []string{"own.example.org. 60 IN A 10.0.0.5"}) {
			t.Fatalf("the admin's records: %v", n.GetRecords())
		}
		// web-3's address changes while DNS still answers its old one.
		s.servers[2].Network.Ipv4 = &dockwellv1.PublicAddress{Address: "192.0.2.30"}
		copyOf(s.admin())
	})
}
