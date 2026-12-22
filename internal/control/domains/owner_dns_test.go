// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type answeringAgent struct{ anAgent }

func (answeringAgent) AnswersChallenges() bool { return true }

type answeringFleet struct{ disconnected atomic.Bool }

func (f *answeringFleet) Agent(id string) (resource.Agent, bool) {
	if id == "srv_on" && f.disconnected.Load() {
		return nil, false
	}
	return answeringAgent{}, true
}

// Review automatic changes with an existing ingress offline. Actual rollout
// still uses the ordinary reconnect rules and is tested with it back.
type reviewReturn struct {
	returnsEngine
	accepted bool
	notes    []revision.Note
}

func (r *reviewReturn) Propose(ctx context.Context, p revision.Proposal) (*revision.Plan, error) {
	r.notes = append(r.notes, p.Notes...)
	return r.returnsEngine.Propose(ctx, p)
}

func (r *reviewReturn) Apply(ctx context.Context, change string) error {
	r.accepted = true
	return r.Discard(ctx, change, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
}

// ApplyAutomatic reviews an automatic stop, which applies in one step, as Apply
// reviews a plan: accepted, and not applied.
func (r *reviewReturn) ApplyAutomatic(_ context.Context, p revision.Proposal) error {
	r.notes = append(r.notes, p.Notes...)
	r.accepted = true
	return nil
}

func TestOwnerDNSReturnAndPermissions(t *testing.T) {
	storetest.Each(t, testOwnerDNSLifecycle)
}

func testOwnerDNSLifecycle(t *testing.T, backend store.Backend) {
	const domain, a, b = "shop.example.com", "srv_on", "srv_back"
	now := time.Now()
	h := setupDomainOn(t, backend, domain, reports{})
	ctx := authapi.As(t.Context(), auth.Client{}, auth.Principal{User: store.User{ID: "usr_1", Email: "a@example.com"}})
	binding, err := h.findDomain(ctx, domain)
	if err != nil {
		t.Fatal(err)
	}
	caller := func(role, project string) context.Context {
		return place.WithCaller(ctx, place.Caller{Grants: []store.Grant{{ProjectID: project, Role: role}}})
	}
	viewer := caller(store.RoleViewer, binding.projectID)
	dev := caller(store.RoleDeveloper, binding.projectID)
	admin := caller(store.RoleAdmin, "")
	h.kinds = h.kinds.With(&host.Driver{})
	keeper := secretstest.Keeper(h.db, h.kinds)
	fleet := &answeringFleet{}
	eng := revision.New(h.db, h.kinds, fleet, keeper, h.logger)
	people, err := auth.New(auth.Config{DB: h.db, Key: secretstest.Key(), Logger: h.logger})
	if err != nil {
		t.Fatal(err)
	}
	h.Changes = changes.New(eng, people, h.db, h.logger)
	if err = h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.CreateServer(ctx, store.Server{ID: b, Name: "web-3", CreatedAt: now, CertSerial: "s2", CertNotAfter: now})
	}); err != nil {
		t.Fatal(err)
	}
	servers := []*v1.Server{
		{Id: a, Name: "web-1", Connection: v1.Connection_CONNECTION_CONNECTED, Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.1"}}},
		{Id: b, Name: "web-3", Connection: v1.Connection_CONNECTION_PENDING, Network: &v1.ServerNetwork{Ipv4: &v1.PublicAddress{Address: "192.0.2.3"}}},
	}
	list := func() []*v1.Server { return servers }
	assigned := map[string][]netip.Addr{a: {netip.MustParseAddr("192.0.2.1")}, b: {netip.MustParseAddr("192.0.2.3")}}
	rec := &fleetingress.Records{DB: h.db, Decoder: keeper, Now: func() time.Time { return now }, Addresses: func() map[string][]netip.Addr {
		return assigned
	}}
	seen := map[string]uint32{"192.0.2.1": 60}
	o := &fleetingress.OwnerDNS{Records: rec, Servers: list, KeysConfirmed: revision.KeysConfirmed, Read: func(context.Context, string) (map[string]uint32, bool) {
		return seen, true
	}}
	h.Fleet = &fleetingress.View{Servers: list, Owner: o, Records: rec, AnswersChallenges: func(string) bool { return true }}
	plan := func(c context.Context, send, stop string) (*revision.Plan, error) {
		resp, err := h.PlanFleetDomain(c, connect.NewRequest(&v1.PlanFleetDomainRequest{Domain: domain, Fleet: true, SendCertificate: send, StopLeaving: stop}))
		if err != nil {
			return nil, err
		}
		change, err := eng.Change(ctx, resp.Msg.Change.Id)
		if err != nil {
			return nil, err
		}
		return change.Plan, nil
	}
	if _, err = plan(viewer, "", ""); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("viewer conversion: %v", err)
	}
	servers[1].Connection = v1.Connection_CONNECTION_CONNECTED
	h.Fleet.AnswersChallenges = func(id string) bool { return id != b }
	older, err := plan(dev, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(older.Notes, func(n revision.Note) bool { return n.Message == "Update the agent on web-3, then plan this again" }) || len(older.KeyPairs()[b]) != 0 {
		t.Fatalf("old agent included or unnamed: %+v", older)
	}
	if err := eng.Discard(ctx, older.Change, revision.By{Actor: "usr_1"}); err != nil {
		t.Fatal(err)
	}
	servers[1].Connection = v1.Connection_CONNECTION_PENDING
	h.Fleet.AnswersChallenges = func(string) bool { return true }
	initial, err := plan(dev, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(initial.KeyPairs()[a], []string{certificate.FleetHolder(domain)}) {
		t.Fatalf("initial key: %v", initial.KeyPairs())
	}
	if err = eng.Apply(ctx, initial.Change); err != nil {
		t.Fatal(err)
	}
	if err = h.db.Update(ctx, func(tx *store.Tx) error { return revision.ConfirmKeys(ctx, tx, initial.KeyPairs()) }); err != nil {
		t.Fatal(err)
	}
	servers[1].Connection = v1.Connection_CONNECTION_CONNECTED
	ret := &Returns{DB: h.db, Decoder: keeper, Engine: eng, Logger: h.logger, Ready: func(string) bool { return true }, Answers: h.Fleet.AnswersChallenges, Owner: o, Mesh: func() map[string]bool { return map[string]bool{a: true, b: true} }}
	reviewOffline := func(waits bool) {
		t.Helper()
		fleet.disconnected.Store(true)
		review := &reviewReturn{returnsEngine: eng}
		ret.Engine = review
		if err := ret.Once(ctx); err != nil || !review.accepted {
			t.Fatalf("automatic plan with one disconnected ingress: %v", err)
		}
		// web-3 has no key yet: its note says it waits, and gives no record to set
		// (ADR 0145).
		if waits && !slices.ContainsFunc(review.notes, func(n revision.Note) bool {
			return n.Message == "web-3 is back, and waits for shop.example.com's certificate. Send it from Traffic path."
		}) || slices.ContainsFunc(review.notes, func(n revision.Note) bool { return strings.Contains(n.Message, "192.0.2.3") }) {
			t.Fatalf("a waiting return's notes: %v", review.notes)
		}
		ret.Engine = eng
		fleet.disconnected.Store(false)
	}
	reviewOffline(true)
	if err = ret.Once(ctx); err != nil {
		t.Fatal(err)
	}
	path := func() *v1.TrafficOwnerDns {
		t.Helper()
		res, err := h.GetTrafficPath(viewer, connect.NewRequest(&v1.GetTrafficPathRequest{Domain: domain, CheckOwnerDns: true}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.Path.OwnerDns
	}
	p := path()
	if len(p.GetServers()) != 2 || !p.Servers[1].WaitingForKey || len(p.Records) != 1 || p.Records[0].ServerId != a {
		t.Fatalf("unconfirmed return: %v", p)
	}
	for _, c := range []context.Context{viewer, dev, caller(store.RoleAdmin, binding.projectID)} {
		if _, err = plan(c, b, ""); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("send permission: %v", err)
		}
	}
	fleet.disconnected.Store(true)
	send, err := plan(admin, b, "")
	if err != nil {
		t.Fatal(err)
	}
	fleet.disconnected.Store(false)
	if len(send.Servers) != 1 || len(send.Servers[0].Steps) != 1 || !send.SendsKeys() || !slices.Equal(send.KeyPairs()[b], []string{certificate.FleetHolder(domain)}) {
		t.Fatalf("delivery plan: %+v", send)
	}
	if err = eng.CheckApply(dev, send.Change); err == nil {
		t.Fatal("developer can approve a key")
	}
	record, err := eng.Change(ctx, send.Change)
	if err != nil {
		t.Fatal(err)
	}
	if !send.HostAccess() {
		t.Fatal("key delivery was hidden from the review")
	}
	_, err = h.Changes.ApplyChange(admin, connect.NewRequest(&v1.ApplyChangeRequest{Id: send.Change, Fingerprint: record.Fingerprint}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("admin without a passkey: %v", err)
	}
	if err = eng.Apply(ctx, send.Change); err != nil {
		t.Fatal(err)
	}
	if !path().Servers[1].WaitingForKey {
		t.Fatal("engine application granted a key without admin confirmation")
	}
	if err = h.db.Update(ctx, func(tx *store.Tx) error { return revision.ConfirmKeys(ctx, tx, send.KeyPairs()) }); err != nil {
		t.Fatal(err)
	}
	if len(path().Records) != 2 {
		t.Fatal("approved server not offered")
	}
	eng.SetClock(func() time.Time { return now.Add(-time.Minute) })
	eng.SetOwnerDNSIngress(func(id string) (string, []string, bool) { return "web-3", []string{"192.0.2.3"}, true })
	by := revision.By{Actor: "usr_1"}
	fleet.disconnected.Store(true)
	offlineDrain, err := eng.Drain(ctx, []string{b}, "", by)
	if err != nil {
		t.Fatalf("offline drain: %v", err)
	}
	if err := eng.Discard(ctx, offlineDrain.Change, by); err != nil {
		t.Fatal(err)
	}
	fleet.disconnected.Store(false)
	drain, err := eng.Drain(ctx, []string{b}, "", by)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, drain.Change); err != nil {
		t.Fatal(err)
	}
	drained, err := h.findDomain(ctx, domain)
	if err != nil {
		t.Fatal(err)
	}
	if ls := drained.routes[0].spec.GetFleet().GetLeaving(); len(ls) != 1 || ls[0].GetSinceUnix() != now.Add(-time.Minute).Unix() {
		t.Fatalf("drain clock: %v", ls)
	}
	back, err := eng.Cordon(ctx, []string{b}, false, "", by)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, back.Change); err != nil {
		t.Fatal(err)
	}
	fleet.disconnected.Store(true)
	undo, err := eng.Undo(ctx, back.Change, by)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Discard(ctx, undo.Change, by); err != nil {
		t.Fatal(err)
	}
	fleet.disconnected.Store(false)
	if path().Servers[1].Leaving {
		t.Fatal("uncordon retained automatic stop")
	}
	eng.SetOwnerDNSIngress(func(id string) (string, []string, bool) { return id, nil, false })
	if _, err := eng.Drain(ctx, []string{b, a}, "", by); err == nil || !strings.Contains(err.Error(), "last ingress") {
		t.Fatalf("removing last ingress: %v", err)
	}
	binding, err = h.findDomain(ctx, domain)
	if err != nil {
		t.Fatal(err)
	}
	br := &binding.routes[0]
	dropped := proto.CloneOf(br.spec)
	ids, notes := ownerMembership(br, dropped, []string{a}, nil, servers, now, nil)
	if len(ids) != 1 || len(notes) != 1 || notes[0].Reason != "owner_dns_off_mesh" || len(dropped.Fleet.Leaving) != 0 {
		t.Fatalf("off mesh: %v %v", ids, notes)
	}
	ids, notes = ownerMembership(br, dropped, []string{a}, ret.Mesh(), servers, now, nil)
	if len(ids) != 2 || len(notes) != 1 || notes[0].Reason != "owner_dns_leaving" || len(dropped.Fleet.Leaving) != 1 {
		t.Fatalf("on mesh: %v %v", ids, notes)
	}
	edit := revision.Edit{Base: br.res.Revision, Ref: resource.Ref{Kind: "route", Scope: br.res.Scope, Name: br.res.Name}, Spec: dropped, Servers: ids}
	leave, err := eng.Propose(ctx, revision.Proposal{Actor: "usr_1", Summary: "Leave", Edits: []revision.Edit{edit}})
	if err != nil {
		t.Fatal(err)
	}
	if err = eng.Apply(ctx, leave.Change); err != nil {
		t.Fatal(err)
	}
	if _, err = plan(viewer, "", b); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("stop permission: %v", err)
	}
	fleet.disconnected.Store(true)
	stop, err := plan(dev, "", b)
	if err != nil {
		t.Fatal(err)
	}
	if stop.SendsKeys() || !slices.ContainsFunc(stop.Notes, func(n revision.Note) bool { return n.Reason == "owner_dns_stop" }) {
		t.Fatalf("stop plan: %+v", stop)
	}
	if err = eng.Discard(ctx, stop.Change, revision.By{Actor: "usr_1"}); err != nil {
		t.Fatal(err)
	}
	fleet.disconnected.Store(false)
	seen["192.0.2.3"] = 300
	now = now.Add(time.Minute)
	if path().Servers[1].StopsAt != nil {
		t.Fatal("planned to stop a published address")
	}
	servers[1].Connection = v1.Connection_CONNECTION_UNREACHABLE
	hold := func() {
		t.Helper()
		now = now.Add(time.Minute)
		if err := ret.Once(ctx); err != nil || len(path().Servers) != 2 {
			t.Fatalf("premature automatic stop: %v", err)
		}
	}
	delete(assigned, b)
	hold()
	assigned[b] = []netip.Addr{netip.MustParseAddr("2001:db8::3")}
	hold()
	delete(seen, "192.0.2.3")
	hold()
	now = now.Add(3 * time.Minute)
	hold() // Four minutes absent, with one minute left on the A record.
	now = now.Add(time.Minute)
	reviewOffline(false)
	servers[1].Connection = v1.Connection_CONNECTION_CONNECTED
	assigned[b] = []netip.Addr{netip.MustParseAddr("192.0.2.3")}
	if err = ret.Once(ctx); err != nil {
		t.Fatal(err)
	}
	if len(path().Servers) != 1 {
		t.Fatal("automatic departure did not apply")
	}

	// Stop managing a fleet name entirely. The next route walk must
	// forget both its old observations and the fact it once matched.
	one, err := h.PlanFleetDomain(dev, connect.NewRequest(&v1.PlanFleetDomainRequest{Domain: domain}))
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, one.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	if _, err := o.Problems(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		unused, err := tx.OwnerDNSReadings(ctx)
		if _, ok := unused[domain]; ok {
			t.Fatal("retained owner DNS after returning to a single server")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seen = nil
	newFleet, err := plan(dev, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Apply(ctx, newFleet.Change); err != nil {
		t.Fatal(err)
	}
	if p := path(); p.State != v1.OwnerDnsState_OWNER_DNS_STATE_NOT_YET_SEEN || len(p.Seen) != 0 {
		t.Fatalf("reused old sightings: %v", p)
	}
	if problems, err := o.Problems(ctx); err != nil || len(problems) != 0 {
		t.Fatalf("stale alert after re-entry: %v %v", problems, err)
	}
}
