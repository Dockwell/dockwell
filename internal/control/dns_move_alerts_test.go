// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// moveRow is domain's move as the store keeps it.
func (ms *dnsMoveStand) moveRow(t *testing.T, domain string) store.DNSProviderMove {
	t.Helper()
	var row store.DNSProviderMove
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		var err error
		row, err = tx.DNSProviderMoveOf(t.Context(), domain)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return row
}

// evaluate checks domain's move now, as its watcher does.
func (ms *dnsMoveStand) evaluate(t *testing.T, domain string) store.DNSProviderMove {
	t.Helper()
	if _, err := ms.f.server.publisher.EvaluateMove(t.Context(), domain); err != nil {
		t.Fatal(err)
	}
	return ms.moveRow(t, domain)
}

// openAlerts are the stand's open alerts of condition, by the thing each is about.
func (ms *dnsMoveStand) openAlerts(t *testing.T, condition resourcev1.AlertRule_Condition) map[string]store.Alert {
	t.Helper()
	if err := ms.f.server.alerts.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	out := map[string]store.Alert{}
	if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
		open, err := tx.OpenAlerts(t.Context())
		for i := range open {
			if open[i].Condition == int32(condition) {
				out[open[i].Thing] = open[i]
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// probedThrough moves the clock on by d as a run of conclusive checks would,
// delegation and DS alike, without a probe for each 30 s of it.
func (ms *dnsMoveStand) probedThrough(t *testing.T, domain string, d time.Duration) {
	t.Helper()
	ms.advance(d)
	at := ms.curTime()
	if err := ms.f.store.Update(t.Context(), func(tx *store.Tx) error {
		row, err := tx.DNSProviderMoveOf(t.Context(), domain)
		if err != nil {
			return err
		}
		row.DelegationConfirmedAt, row.DelegationObservedAt, row.DSConfirmedAt, row.CheckedAt = &at, &at, &at, &at
		return tx.PutDNSProviderMove(t.Context(), row)
	}); err != nil {
		t.Fatal(err)
	}
}

// answersAt has each of nameservers answer authoritatively for domain with
// addresses.
func (ms *dnsMoveStand) answersAt(nameservers []string, domain string, addresses ...string) {
	for _, ns := range nameservers {
		ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: addresses})
	}
}

// ADR 0138, section 8: each check saves what a move waits on and since when, and
// the providers visitors may reach that don't answer for a serving server. The
// built-in rules open an alert a day into a wait and five minutes into a gap,
// with the words and the way to Traffic path, and close them as the move goes on.
func TestDNSMoveAlertsFollowTheMove(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		if err := ms.f.server.alerts.MakeDefaults(t.Context()); err != nil {
			t.Fatal(err)
		}
		const domain, name = "alert-move.example.com", "alert-move"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.establishMove(t, name, domain)
		started := ms.curTime()
		row := ms.evaluate(t, domain)
		if row.Phase != store.DNSMoveDualPublished || len(row.Gaps) != 0 || row.WaitingOn != publish.WaitingNameservers ||
			row.WaitingSince == nil || row.WaitingSince.After(started) {
			t.Fatalf("a move ready for its registrar = phase %s, waiting %q since %v, gaps %+v", row.Phase, row.WaitingOn, row.WaitingSince, row.Gaps)
		}
		waitingSince := *row.WaitingSince

		// One of Cloudflare's nameservers loses the second server's address while
		// visitors still go there.
		ms.del.SetAuthoritative("bob.ns.cloudflare.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{first}})
		ms.advance(time.Second)
		row = ms.evaluate(t, domain)
		want := store.DNSMoveGap{
			Side: store.DNSMoveSource, Provider: "cloudflare", Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS.String(),
			Nameserver: "bob.ns.cloudflare.com", RecordType: "A", Address: second, ServerID: ms.second, Full: false,
		}
		if !slices.Equal(row.Gaps, []store.DNSMoveGap{want}) || row.WaitingSince == nil || !row.WaitingSince.Equal(waitingSince) {
			t.Fatalf("a source nameserver that lacks an address = gaps %+v, waiting since %v", row.Gaps, row.WaitingSince)
		}
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if gaps := tp.Msg.GetPath().GetDnsMove().GetGaps(); len(gaps) != 1 || gaps[0].GetSide() != dockwellv1.TrafficDnsMoveGap_SIDE_SOURCE ||
			gaps[0].GetServerName() != "move-2" || gaps[0].GetProviderKind() != "cloudflare" || gaps[0].GetAddress() != second {
			t.Fatalf("Traffic path's gaps = %+v", gaps)
		}

		// A4: one nameserver of two lacking one server's address is a partial
		// gap: no critical, and a warning after thirty minutes, naming the server.
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL); len(got) != 0 {
			t.Fatalf("a gap opened an alert at once: %+v", got)
		}
		ms.probedThrough(t, domain, 5*time.Minute)
		ms.evaluate(t, domain)
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE); len(got) != 0 {
			t.Fatalf("a partial gap paged as a provider that stopped answering: %+v", got)
		}
		ms.probedThrough(t, domain, 30*time.Minute)
		ms.evaluate(t, domain)
		gapAlert, ok := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL)["dns-move-partial:"+domain+":source"]
		if !ok || gapAlert.Title != "Cloudflare doesn't answer for "+domain+" on move-2" || gapAlert.Path != "/domains?traffic="+domain ||
			gapAlert.ServerID != ms.second || !strings.Contains(gapAlert.Detail, "bob.ns.cloudflare.com lacks "+second) {
			t.Fatalf("the partial gap's alert = %+v (%v)", gapAlert, ok)
		}

		// A day of waiting on the registrar opens the stall alert, counted from
		// the first check that saw it.
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED); len(got) != 0 {
			t.Fatalf("a move stalled within minutes: %+v", got)
		}
		ms.probedThrough(t, domain, 24*time.Hour)
		if row = ms.evaluate(t, domain); row.WaitingOn != publish.WaitingNameservers || !row.WaitingSince.Equal(waitingSince) {
			t.Fatalf("a day on, the move waits on %q since %v: %+v", row.WaitingOn, row.WaitingSince, row)
		}
		stalled := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED)
		stall, ok := stalled["dns-move-stalled:"+domain+":nameservers"]
		if !ok || len(stalled) != 1 || stall.Title != domain+" waits for its nameservers to point at Hetzner" || stall.Path != "/domains?traffic="+domain {
			t.Fatalf("the stall's alert = %+v", stalled)
		}

		// A1: a check that can't tell, here the destination's API refusing its
		// token once, keeps the wait, its start and its open alert; the next
		// check that can tell goes on with it.
		ms.hz.RevokeToken(hetznerDNSToken)
		ms.probedThrough(t, domain, 35*time.Second)
		if row = ms.evaluate(t, domain); row.DetailCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE.String() ||
			row.WaitingOn != publish.WaitingNameservers || !row.WaitingSince.Equal(waitingSince) {
			t.Fatalf("a check that can't tell = %s, waiting %q since %v", row.DetailCode, row.WaitingOn, row.WaitingSince)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED); got[stall.Thing].ID != stall.ID {
			t.Fatalf("a check that can't tell closed the stall's alert: %+v", got)
		}
		ms.hz.GrantToken(hetznerDNSToken, hztest.Token{Write: true})
		ms.probedThrough(t, domain, 35*time.Second)
		if row = ms.evaluate(t, domain); row.WaitingOn != publish.WaitingNameservers || !row.WaitingSince.Equal(waitingSince) {
			t.Fatalf("after the check that couldn't tell = waiting %q since %v", row.WaitingOn, row.WaitingSince)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED); got[stall.Thing].ID != stall.ID {
			t.Fatalf("the stall's alert didn't hold: %+v", got)
		}

		// The registrar switches: the stall ends at once, and the gap holds while
		// old caches may still send visitors to Cloudflare.
		ms.delegateToHetzner(domain)
		ms.observeMove(t, domain, "destination")
		if row = ms.moveRow(t, domain); row.Phase != store.DNSMoveVerified || row.WaitingOn != "" || len(row.Gaps) != 1 {
			t.Fatalf("in the quiet period = phase %s, waiting %q, gaps %+v", row.Phase, row.WaitingOn, row.Gaps)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED); len(got) != 0 {
			t.Fatalf("the stall stayed open after the switch: %+v", got)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL); len(got) != 1 {
			t.Fatalf("the gap closed while visitors may still reach Cloudflare: %+v", got)
		}

		// Once the quiet period ends nobody asks Cloudflare: the gap goes, the
		// move waits on Finish, and the gap's alert closes after its rule's
		// thirty clear minutes.
		ms.probedThrough(t, domain, 2*time.Minute)
		if row = ms.evaluate(t, domain); len(row.Gaps) != 0 || row.WaitingOn != publish.WaitingFinish || !row.WaitingSince.Equal(ms.curTime()) {
			t.Fatalf("after the quiet period = gaps %+v, waiting %q since %v", row.Gaps, row.WaitingOn, row.WaitingSince)
		}
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL)
		ms.probedThrough(t, domain, 30*time.Minute)
		ms.evaluate(t, domain)
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL); len(got) != 0 {
			t.Fatalf("the gap's alert stayed open: %+v", got)
		}
	})
}

// ADR 0138, section 8: once delegation reached the destination, its nameservers
// are asked too, and the phase check's own lookup gives its gap.
func TestDNSMoveGapAtTheDestination(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		const domain, name = "dest-gap.example.com", "dest-gap"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.establishMove(t, name, domain)
		ms.delegateToHetzner(domain)
		ms.del.SetAuthoritative("oxygen.ns.hetzner.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{second}})
		ms.observeMove(t, domain, "destination")
		row := ms.moveRow(t, domain)
		want := store.DNSMoveGap{
			Side: store.DNSMoveDestination, Provider: "hetzner", Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS.String(),
			Nameserver: "oxygen.ns.hetzner.com", RecordType: "A", Address: first, ServerID: ms.server,
		}
		if row.Phase != store.DNSMoveDelegated || !slices.Equal(row.Gaps, []store.DNSMoveGap{want}) || row.WaitingOn != "" {
			t.Fatalf("a destination nameserver that lacks an address = phase %s, waiting %q, gaps %+v", row.Phase, row.WaitingOn, row.Gaps)
		}
		// The answer comes back: the destination verifies, with no gap.
		ms.answersAt([]string{"oxygen.ns.hetzner.com"}, domain, first, second)
		if row = ms.observeMove(t, domain, "destination"); row.Phase != store.DNSMoveVerified || len(row.Gaps) != 0 {
			t.Fatalf("once it answers = phase %s, gaps %+v", row.Phase, row.Gaps)
		}
		// Past the quiet period it waits on Finish alone.
		ms.probedThrough(t, domain, 2*time.Minute)
		if row = ms.evaluate(t, domain); row.WaitingOn != publish.WaitingFinish || len(row.Gaps) != 0 {
			t.Fatalf("past the quiet period = waiting %q, gaps %+v", row.WaitingOn, row.Gaps)
		}
	})
}

// addServerAt joins one more server to the stand's fleet, at addr, serving
// nothing yet.
func (ms *dnsMoveStand) addServerAt(t *testing.T, name, addr string) string {
	t.Helper()
	ing := &routesInMemory{routes: map[resource.Ref]*resourcev1.Route{}}
	ms.f.addServerNamed(t, name, func() []resource.Type { return []resource.Type{&route.Driver{Ingress: ing}} }, nil)
	var id string
	for deadline := time.Now().Add(10 * time.Second); id == "" && time.Now().Before(deadline); {
		_ = ms.f.store.View(t.Context(), func(tx *store.Tx) error {
			servers, err := tx.ListServers(t.Context())
			for i := range servers {
				if servers[i].Name == name {
					id = servers[i].ID
				}
			}
			return err
		})
	}
	if id == "" {
		t.Fatalf("%s never joined", name)
	}
	ms.setupMu.Lock()
	ms.addrs[id] = netip.MustParseAddr(addr)
	ms.setupMu.Unlock()
	if _, err := ms.f.config.Fleet.SetPublicAddress(t.Context(), id, addr, false, fleet.Setting{}); err != nil {
		t.Fatal(err)
	}
	return id
}

// Slice 1's review: a fleet route going from two servers to one mid-move places
// its provider steps on the plans of the server it leaves and the one it keeps,
// never on a third server in the fleet; one passkey approves them, the first
// delete at each provider takes the record, and the second does nothing.
func TestTwoServersToOneWithAThirdInTheFleet(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, keepFirst := range []bool{true, false} {
			t.Run(map[bool]string{true: "drop the second", false: "drop the first"}[keepFirst], func(t *testing.T) {
				t.Parallel()
				ms := newDNSMoveStandOn(t, backend)
				third := ms.addServerAt(t, "move-3", "203.0.113.30")
				const domain, name = "two-to-one.example.com", "two-to-one"
				ms.establishMove(t, name, domain)
				keep, drop := ms.server, ms.second
				if !keepFirst {
					keep, drop = drop, keep
				}
				kept, dropped := ms.addrs[keep].String(), ms.addrs[drop].String()
				for _, provider := range []string{"cloudflare", "hetzner"} {
					if got := ms.receiptsAt(t, domain, provider); !slices.Equal(got, sortedOf(kept, dropped)) {
						t.Fatalf("before the drop, %s holds %v", provider, got)
					}
				}
				var spec *resourcev1.Route
				if err := ms.f.store.View(t.Context(), func(tx *store.Tx) error {
					r, err := tx.GetResource(t.Context(), string(route.Kind), ms.env, name)
					if err != nil {
						return err
					}
					routes, err := ms.f.server.publisher.Routes(t.Context(), tx)
					spec = routes[r.ID]
					return err
				}); err != nil {
					t.Fatal(err)
				}
				cfBefore, hzBefore := len(ms.cf.Calls()), len(ms.hz.Calls())
				ch := propose(t, ms.person, "Serve "+domain+" from one server", &dockwellv1.Edit{
					Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: ms.env, Name: name},
					Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: spec}},
					Servers:  []string{keep},
				})
				on := map[string]int{}
				for _, sp := range ch.GetPlan().GetServers() {
					for _, st := range sp.GetSteps() {
						if st.GetProvider() != nil {
							on[sp.GetServerId()]++
						}
					}
				}
				if on[third] != 0 || on[drop] == 0 || on[keep] == 0 || len(on) > 2 {
					t.Fatalf("provider steps by server = %v (keep %s, drop %s, third %s)", on, keep, drop, third)
				}
				if kinds := accessKinds(ch); !slices.Contains(kinds, dockwellv1.HostAccessKind_HOST_ACCESS_KIND_DNS_DROP_DELETE) || !ch.GetPlan().GetHostAccess() {
					t.Fatalf("the drop asks for %v", kinds)
				}
				if done := ms.applyChange(t, ch); done.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
					t.Fatalf("drop: %s (%s)", done.GetState(), done.GetError())
				}
				for _, provider := range []string{"cloudflare", "hetzner"} {
					if got := ms.receiptsAt(t, domain, provider); !slices.Equal(got, []string{kept}) {
						t.Fatalf("after the drop, %s holds %v", provider, got)
					}
				}
				if recs := ms.cf.Records("example.com"); slices.ContainsFunc(recs, func(r cftest.Record) bool { return r.Name == domain && r.Content == dropped }) {
					t.Fatalf("Cloudflare still has %s: %+v", dropped, recs)
				}
				if slices.ContainsFunc(ms.hzARecords(domain), func(r hztest.Record) bool { return r.Value == dropped }) {
					t.Fatalf("Hetzner still has %s: %+v", dropped, ms.hzARecords(domain))
				}
				if n := callsAfter(ms.cf.Calls(), cfBefore, "DELETE ", "/dns_records/"); n != 1 {
					t.Fatalf("Cloudflare was asked %d deletes, want 1: %v", n, ms.cf.Calls()[cfBefore:])
				}
				if n := callsAfter(ms.hz.Calls(), hzBefore, "POST ", "/actions/remove_records"); n != 1 {
					t.Fatalf("Hetzner was asked %d removals, want 1: %v", n, ms.hz.Calls()[hzBefore:])
				}
			})
		}
	})
}

func sortedOf(values ...string) []string {
	slices.Sort(values)
	return values
}

// callsAfter counts the requests after the first `from` calls that are method
// requests whose path holds within.
func callsAfter(calls []string, from int, method, within string) int {
	n := 0
	for _, c := range calls[from:] {
		if strings.HasPrefix(c, method) && strings.Contains(c, within) {
			n++
		}
	}
	return n
}

// A4, A5: no nameserver of a provider answering for the domain is a critical
// gap; public DNS naming neither provider's nameservers, which hold nothing,
// is one too, and Traffic path offers the new provider's nameservers to set.
func TestDNSMoveFullGapsAndNeitherProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		if err := ms.f.server.alerts.MakeDefaults(t.Context()); err != nil {
			t.Fatal(err)
		}
		const domain, name = "full-gap.example.com", "full-gap"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.establishMove(t, name, domain)
		ms.evaluate(t, domain)
		for _, ns := range cftest.DefaultNameservers {
			ms.del.SetAuthoritative(ns, domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, RCode: 3})
		}
		ms.advance(time.Second)
		if row := ms.evaluate(t, domain); len(row.Gaps) != 1 || !row.Gaps[0].Full || row.Gaps[0].Side != store.DNSMoveSource {
			t.Fatalf("no Cloudflare nameserver answering = gaps %+v", row.Gaps)
		}
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		ms.probedThrough(t, domain, 5*time.Minute)
		ms.evaluate(t, domain)
		full, ok := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)["dns-move-gap:"+domain+":source"]
		if !ok || full.Title != "Cloudflare doesn't answer for "+domain {
			t.Fatalf("the full gap's alert = %+v (%v)", full, ok)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL); len(got) != 0 {
			t.Fatalf("a full gap also opened a partial one: %+v", got)
		}

		// The registrar names nameservers of neither provider, which hold nothing.
		elsewhere := []string{"ns1.elsewhere.example.net", "ns2.elsewhere.example.net"}
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{State: dnsproviders.DelegationAgreed, Nameservers: elsewhere, ParentTTL: 60})
		ms.advance(time.Second)
		row := ms.evaluate(t, domain)
		if len(row.Gaps) != 1 || row.Gaps[0].Side != store.DNSMoveOther || !row.Gaps[0].Full {
			t.Fatalf("delegation to neither provider = gaps %+v", row.Gaps)
		}
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if mv := tp.Msg.GetPath().GetDnsMove(); len(mv.GetExpectedNameservers()) == 0 || len(mv.GetGaps()) != 1 ||
			mv.GetGaps()[0].GetSide() != dockwellv1.TrafficDnsMoveGap_SIDE_OTHER {
			t.Fatalf("Traffic path's move = %+v", mv)
		}
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
		ms.probedThrough(t, domain, 5*time.Minute)
		ms.evaluate(t, domain)
		other, ok := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)["dns-move-gap:"+domain+":other"]
		if !ok || other.Title != "Public DNS sends "+domain+"'s visitors to nameservers that don't answer for it" ||
			!strings.Contains(other.Detail, "Copy nameservers") {
			t.Fatalf("the neither-provider gap's alert = %+v (%v)", other, ok)
		}
	})
}

// A11: a stretch without readings doesn't send visitors to the destination,
// so its nameservers are asked only once public DNS named it.
func TestABlindStretchDoesntAskTheDestination(t *testing.T) {
	ms := newDNSMoveStand(t)
	const domain, name = "blind-dest.example.com", "blind-dest"
	first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
	ms.answersAt(cftest.DefaultNameservers, domain, first, second)
	ms.establishMove(t, name, domain)
	ms.evaluate(t, domain)
	ms.advance(3 * time.Minute)
	row := ms.evaluate(t, domain)
	if !row.EverDelegated || row.DestinationSeen || len(row.Gaps) != 0 {
		t.Fatalf("after a blind stretch = ever delegated %v, destination seen %v, gaps %+v", row.EverDelegated, row.DestinationSeen, row.Gaps)
	}
}

// N1, N8: a sustained can't-tell stretch takes over after ten minutes timed
// from cant_tell_since, whatever the earlier wait was: DS unchecked from the
// first check still stalls (with cant_read words that never name Copy
// nameservers), a permanently revoked destination token turns into destination,
// and a first NO_REPLY after a 30 h control-server stop opens nothing.
func TestDNSMoveCantTellStretchAndCopyNameservers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		if err := ms.f.server.alerts.MakeDefaults(t.Context()); err != nil {
			t.Fatal(err)
		}
		const domain, name = "n1-cant-tell.example.com", "n1-cant-tell"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
		// N1 (a): DS recursive check fails from the very first check after Start.
		ms.del.SetZoneTTL("example.com", 60)
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:                dnsproviders.DelegationAgreed,
			Nameservers:          cftest.DefaultNameservers,
			ParentState:          dnsproviders.DelegationAgreed,
			ParentNameservers:    cftest.DefaultNameservers,
			ParentTTL:            60,
			DSRecursiveUnchecked: true,
		})
		start, err := ms.dom.PlanDnsProviderMove(ms.admin, connect.NewRequest(&dockwellv1.PlanDnsProviderMoveRequest{
			Domain: domain, Action: dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START, DnsProvider: "hetzner",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if got := ms.applyChange(t, start.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatal(got.GetError())
		}
		row := ms.evaluate(t, domain)
		if row.DetailCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED.String() ||
			row.WaitingOn != "" || row.CantTellSince == nil {
			t.Fatalf("first DS unchecked = code %s, waiting %q, cantTell %v", row.DetailCode, row.WaitingOn, row.CantTellSince)
		}
		cantTellStart := *row.CantTellSince
		// N8: DNSSEC_UNCHECKED must not offer ExpectedNameservers.
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if got := tp.Msg.GetPath().GetDnsMove().GetExpectedNameservers(); len(got) != 0 {
			t.Fatalf("DNSSEC_UNCHECKED offered nameservers %v", got)
		}

		ms.advance(11 * time.Minute)
		row = ms.evaluate(t, domain)
		if row.WaitingOn != publish.WaitingCantRead || row.WaitingSince == nil || !row.WaitingSince.Equal(cantTellStart) {
			t.Fatalf("after 11 m DS unchecked = waiting %q since %v, want %q since %v", row.WaitingOn, row.WaitingSince, publish.WaitingCantRead, cantTellStart)
		}
		ms.advance(25 * time.Hour)
		ms.evaluate(t, domain)
		stalled := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED)
		cantRead, ok := stalled["dns-move-stalled:"+domain+":cant_read"]
		if !ok || strings.Contains(cantRead.Detail, "Copy nameservers") {
			t.Fatalf("sustained DS unchecked stall alert = %+v (ok=%v)", stalled, ok)
		}

		// Clear DS unchecked: because DS was unreadable, Q2 keeps a DS switch wait
		// (WaitingOn == ""), CantTellSince clears, and cant_read resolves at once.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationAgreed,
			Nameservers:       cftest.DefaultNameservers,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: cftest.DefaultNameservers,
			ParentTTL:         60,
		})
		ms.advance(time.Minute)
		row = ms.evaluate(t, domain)
		if row.WaitingOn != "" || row.CantTellSince != nil {
			t.Fatalf("after DS recovers into DS switch wait = waiting %q, cantTell %v", row.WaitingOn, row.CantTellSince)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED); len(got) != 0 {
			t.Fatalf("cant_read alert stayed open after recovery: %+v", got)
		}
		// Once the DS switch wait passes, the move waits on nameservers.
		ms.probedThrough(t, domain, 49*time.Hour)
		if row = ms.evaluate(t, domain); row.WaitingOn != publish.WaitingNameservers || row.CantTellSince != nil {
			t.Fatalf("after DS switch wait = waiting %q, cantTell %v", row.WaitingOn, row.CantTellSince)
		}

		// N1 (b): revoking the destination token for 11 m after a nameservers wait
		// switches the wait to destination counted from when the revocation began.
		ms.hz.RevokeToken(hetznerDNSToken)
		ms.advance(time.Minute)
		row = ms.evaluate(t, domain)
		if row.WaitingOn != publish.WaitingNameservers || row.CantTellSince == nil {
			t.Fatalf("first revoked check = waiting %q, cantTell %v", row.WaitingOn, row.CantTellSince)
		}
		revokedAt := *row.CantTellSince
		ms.advance(11 * time.Minute)
		row = ms.evaluate(t, domain)
		if row.WaitingOn != publish.WaitingDestination || row.WaitingSince == nil || !row.WaitingSince.Equal(revokedAt) {
			t.Fatalf("11 m revoked token = waiting %q since %v, want %q since %v", row.WaitingOn, row.WaitingSince, publish.WaitingDestination, revokedAt)
		}
		ms.hz.GrantToken(hetznerDNSToken, hztest.Token{Write: true})

		// N8: delegation codes whose fix is setting the registrar's nameservers
		// offer ExpectedNameservers; NO_REPLY does not.
		for _, tc := range []struct {
			name   string
			res    dnsproviders.DelegationResult
			wantNS bool
		}{
			{
				name: "mixed",
				res: dnsproviders.DelegationResult{
					State:             dnsproviders.DelegationAgreed,
					Nameservers:       []string{cftest.DefaultNameservers[0], dnsproviders.HetznerDefaultNameservers[0]},
					ParentState:       dnsproviders.DelegationAgreed,
					ParentNameservers: []string{cftest.DefaultNameservers[0], dnsproviders.HetznerDefaultNameservers[0]},
					ParentTTL:         60,
				},
				wantNS: true,
			},
			{
				name: "parent_mismatch",
				res: dnsproviders.DelegationResult{
					State:             dnsproviders.DelegationAgreed,
					Nameservers:       dnsproviders.HetznerDefaultNameservers,
					ParentState:       dnsproviders.DelegationAgreed,
					ParentNameservers: []string{"ns1.elsewhere.example.net"},
					ParentTTL:         60,
				},
				wantNS: true,
			},
			{
				name:   "no_ns",
				res:    dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNoNS},
				wantNS: true,
			},
			{
				name:   "nxdomain",
				res:    dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNXDomain},
				wantNS: true,
			},
			{
				name:   "no_reply",
				res:    dnsproviders.DelegationResult{State: dnsproviders.DelegationUnavailable, Reason: dnsproviders.DelegationReasonNoReply},
				wantNS: false,
			},
		} {
			ms.del.SetDelegation("example.com", tc.res)
			ms.advance(time.Minute)
			ms.evaluate(t, domain)
			gotTP, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
			if err != nil {
				t.Fatalf("%s GetTrafficPath: %v", tc.name, err)
			}
			hasNS := len(gotTP.Msg.GetPath().GetDnsMove().GetExpectedNameservers()) > 0
			if hasNS != tc.wantNS {
				t.Fatalf("%s: ExpectedNameservers present=%v, want %v (code=%v)", tc.name, hasNS, tc.wantNS, gotTP.Msg.GetPath().GetDnsMove().GetDetailCode())
			}
		}

		// N1 (c): recover into the quiet period (WaitingOn == ""), stop the control
		// server for 30 h, and let the first check after boot read NO_REPLY: no
		// stall alert may open.
		ms.delegateToHetzner(domain)
		ms.answersAt(dnsproviders.HetznerDefaultNameservers, domain, first, second)
		ms.advance(time.Minute)
		if row = ms.evaluate(t, domain); row.Phase != store.DNSMoveVerified || row.WaitingOn != "" || row.CantTellSince != nil {
			t.Fatalf("in quiet period = phase %s, waiting %q, cantTell %v", row.Phase, row.WaitingOn, row.CantTellSince)
		}
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:  dnsproviders.DelegationUnavailable,
			Reason: dnsproviders.DelegationReasonNoReply,
		})
		ms.advance(30 * time.Hour)
		if row = ms.evaluate(t, domain); row.WaitingOn != "" || row.WaitingSince != nil {
			t.Fatalf("first NO_REPLY after 30 h stop = waiting %q since %v", row.WaitingOn, row.WaitingSince)
		}
		if got := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED); len(got) != 0 {
			t.Fatalf("first NO_REPLY after 30 h stop opened a stall alert: %+v", got)
		}
	})
}

// N2: when one nameserver stays down and the other flaps every minute, the move
// alternates between partial and full gaps; a full gap reads unknown for the
// partial rule so the warning opens on the 30-minute schedule.
func TestDNSMoveAlternatingFullAndPartialGapsAlert(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		if err := ms.f.server.alerts.MakeDefaults(t.Context()); err != nil {
			t.Fatal(err)
		}
		const domain, name = "n2-flap.example.com", "n2-flap"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.establishMove(t, name, domain)
		ms.evaluate(t, domain)

		// ada stays down for good; bob alternates up and down every minute.
		ms.del.SetAuthoritative("ada.ns.cloudflare.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, RCode: 3})
		for m := range 35 {
			if m%2 == 0 {
				ms.del.SetAuthoritative("bob.ns.cloudflare.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, Addresses: []string{first, second}})
			} else {
				ms.del.SetAuthoritative("bob.ns.cloudflare.com", domain, "A", dnsproviders.AuthoritativeAnswer{Authoritative: true, RCode: 3})
			}
			ms.probedThrough(t, domain, time.Minute)
			ms.evaluate(t, domain)
			ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)
			ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL)
		}
		partial := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_PARTIAL)
		if _, ok := partial["dns-move-partial:"+domain+":source"]; !ok {
			t.Fatalf("alternating full and partial gaps opened no partial warning after 35 m: %+v", partial)
		}
		if crit := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE); len(crit) != 0 {
			t.Fatalf("alternating 1 m full gaps unexpectedly opened critical: %+v", crit)
		}
	})
}

// N3, N4: when the registrar names nameservers that don't host the zone,
// recursive resolvers answer SERVFAIL (or NXDOMAIN) while the parent referral
// agrees on those nameservers; Dockwell classifies that as other, asks them,
// offers Copy nameservers, and keeps the other gap across flaky parent reads
// so the critical alert still opens after 5 minutes.
func TestDNSMoveServFailParentReferralOtherAndBlips(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Parallel()
		ms := newDNSMoveStandOn(t, backend)
		if err := ms.f.server.alerts.MakeDefaults(t.Context()); err != nil {
			t.Fatal(err)
		}
		const domain, name = "n3-servfail-other.example.com", "n3-servfail-other"
		first, second := ms.addrs[ms.server].String(), ms.addrs[ms.second].String()
		ms.answersAt(cftest.DefaultNameservers, domain, first, second)
		ms.establishMove(t, name, domain)
		ms.evaluate(t, domain)

		elsewhere := []string{"ns1.elsewhere.example.net", "ns2.elsewhere.example.net"}
		servfailOther := dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationUnavailable,
			Reason:            dnsproviders.DelegationReasonServFail,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: elsewhere,
			ParentTTL:         60,
		}
		ms.del.SetDelegation("example.com", servfailOther)
		ms.advance(time.Second)
		row := ms.evaluate(t, domain)
		if row.DelegationState != "other" || !slices.Equal(row.ObservedNameservers, elsewhere) ||
			len(row.Gaps) != 1 || row.Gaps[0].Side != store.DNSMoveOther || !row.Gaps[0].Full {
			t.Fatalf("SERVFAIL with parent elsewhere = state %q observed %v gaps %+v", row.DelegationState, row.ObservedNameservers, row.Gaps)
		}
		tp, err := ms.dom.GetTrafficPath(ms.admin, connect.NewRequest(&dockwellv1.GetTrafficPathRequest{Domain: domain}))
		if err != nil {
			t.Fatal(err)
		}
		if mv := tp.Msg.GetPath().GetDnsMove(); len(mv.GetExpectedNameservers()) == 0 ||
			len(mv.GetGaps()) != 1 || mv.GetGaps()[0].GetSide() != dockwellv1.TrafficDnsMoveGap_SIDE_OTHER {
			t.Fatalf("Traffic path for SERVFAIL+parent other = %+v", mv)
		}
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)

		// N4: intermittent PARENT_DELEGATION_UNAVAILABLE blips during the 5 m wait
		// keep the saved other gap and do not reset the critical alert's clock.
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:       dnsproviders.DelegationAgreed,
			Nameservers: elsewhere,
			ParentState: dnsproviders.DelegationUnavailable,
		})
		ms.advance(2 * time.Minute)
		row = ms.evaluate(t, domain)
		if len(row.Gaps) != 1 || row.Gaps[0].Side != store.DNSMoveOther {
			t.Fatalf("flaky parent read dropped the other gap: %+v", row.Gaps)
		}
		ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)

		// NXDOMAIN with parent elsewhere also classifies as other (N3).
		ms.del.SetDelegation("example.com", dnsproviders.DelegationResult{
			State:             dnsproviders.DelegationUnavailable,
			Reason:            dnsproviders.DelegationReasonNXDomain,
			ParentState:       dnsproviders.DelegationAgreed,
			ParentNameservers: elsewhere,
			ParentTTL:         60,
		})
		ms.advance(4 * time.Minute)
		ms.evaluate(t, domain)
		other, ok := ms.openAlerts(t, resourcev1.AlertRule_CONDITION_DNS_MOVE_COVERAGE)["dns-move-gap:"+domain+":other"]
		if !ok || other.Title != "Public DNS sends "+domain+"'s visitors to nameservers that don't answer for it" ||
			!strings.Contains(other.Detail, "Copy nameservers") {
			t.Fatalf("SERVFAIL/NXDOMAIN parent-other critical alert = %+v (ok=%v)", other, ok)
		}
	})
}
