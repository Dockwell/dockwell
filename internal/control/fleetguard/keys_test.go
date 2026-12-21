// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// changed sets fd of m to something other than it is: a scalar to another
// value, a message to set or unset, a list or a map to one more element.
func changed(m protoreflect.Message, fd protoreflect.FieldDescriptor) {
	scalar := func(fd protoreflect.FieldDescriptor, v protoreflect.Value) protoreflect.Value {
		switch fd.Kind() {
		case protoreflect.StringKind:
			return protoreflect.ValueOfString(v.String() + "x")
		case protoreflect.BoolKind:
			return protoreflect.ValueOfBool(!v.Bool())
		case protoreflect.EnumKind:
			return protoreflect.ValueOfEnum(v.Enum() + 1)
		case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
			return protoreflect.ValueOfInt32(int32(v.Int()) + 1)
		case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
			return protoreflect.ValueOfInt64(v.Int() + 1)
		case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
			return protoreflect.ValueOfUint32(uint32(v.Uint()) + 1)
		case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
			return protoreflect.ValueOfUint64(v.Uint() + 1)
		case protoreflect.FloatKind:
			return protoreflect.ValueOfFloat32(float32(v.Float()) + 1)
		case protoreflect.DoubleKind:
			return protoreflect.ValueOfFloat64(v.Float() + 1)
		case protoreflect.BytesKind:
			return protoreflect.ValueOfBytes(append(slices.Clone(v.Bytes()), 1))
		case protoreflect.MessageKind, protoreflect.GroupKind:
			// A message is changed by setting or clearing it, below.
		}
		return v
	}
	switch {
	case fd.IsList():
		l := m.Mutable(fd).List()
		e := l.NewElement()
		if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
			e = scalar(fd, e)
		}
		l.Append(e)
	case fd.IsMap():
		mp := m.Mutable(fd).Map()
		k := scalar(fd.MapKey(), fd.MapKey().Default()).MapKey()
		v := mp.NewValue()
		if fd.MapValue().Kind() != protoreflect.MessageKind {
			v = scalar(fd.MapValue(), v)
		}
		mp.Set(k, v)
	case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
		if m.Has(fd) {
			m.Clear(fd)
		} else {
			m.Set(fd, m.NewField(fd))
		}
	default:
		m.Set(fd, scalar(fd, m.Get(fd)))
	}
}

// The proof's keys are built from the after-state's own objects, so no field of
// what a change leaves serving can be missed (ADR 0147, round 2): taking web-2
// off app.example.com passes as it is, and with any one field of the route
// that's left changed, its own or how it's published, the proof refuses. A
// move's Start is the one exception, by name: it only adds a destination.
func TestEveryFieldOfTheAfterStateIsInTheKey(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.look(t)
	if got, err := s.commit(t, s.takeOff(t, "srv_2")); err != nil || got.Refused() {
		t.Fatalf("taking web-2 off as it is: %v %+v", err, got)
	}
	route := (&resourcev1.Route{}).ProtoReflect().Descriptor()
	publish := (&resourcev1.RoutePublish{}).ProtoReflect().Descriptor()
	type field struct {
		name string
		set  func(*resourcev1.Route)
	}
	var fields []field
	for i := range route.Fields().Len() {
		fd := route.Fields().Get(i)
		if fd.Name() == "domain" {
			// Another domain is another domain's change.
			continue
		}
		fields = append(fields, field{string(fd.Name()), func(r *resourcev1.Route) { changed(r.ProtoReflect(), fd) }})
	}
	for i := range publish.Fields().Len() {
		fd := publish.Fields().Get(i)
		if fd.Name() == "move" {
			continue
		}
		fields = append(fields, field{"publish." + string(fd.Name()), func(r *resourcev1.Route) { changed(r.Publish.ProtoReflect(), fd) }})
	}
	for _, f := range fields {
		t.Run(f.name, func(t *testing.T) {
			ed := s.takeOff(t, "srv_2")
			after := proto.CloneOf(ed.After.(*resourcev1.Route))
			f.set(after)
			if proto.Equal(after, ed.After) {
				t.Fatal("the field didn't change")
			}
			ed.After = after
			got, err := s.commit(t, ed)
			if err == nil && !got.Refused() {
				t.Errorf("%s changed, and the proof still held: %+v", f.name, got)
			}
		})
	}
}

// sharedZone is Cloudflare holding two domains in one zone, each its own record.
type sharedZone struct {
	*fakeDNS
	reads []string
}

func (f *sharedZone) Read(_ context.Context, _ DNSScope, name string) ([]LiveRecord, error) {
	f.reads = append(f.reads, name)
	return []LiveRecord{{ID: name, Type: "A", Content: "192.0.2.1", TTL: 60}}, nil
}

// Two fleet domains in one Cloudflare zone are each read for their own records,
// as a read is keyed by the hostname as well as the zone: removing the server
// they share proves both (the re-check's H1).
func TestTwoDomainsInOneZoneAreEachReadForTheirOwn(t *testing.T) {
	s := newStand(t, store.SQLite)
	dns := &sharedZone{fakeDNS: s.dns}
	s.guard.DNS = dns
	var snap snapshot
	scopes := map[string]scopeSet{}
	for _, n := range []string{"one.example.com", "two.example.com"} {
		r := s.route(t)
		r.Domain = n
		d := &domain{
			name: n, publishers: []string{"cf"},
			routes:         []*route{{id: n, before: r, after: r, name: "www", environment: "env_a", placed: []string{"srv_1", "srv_2"}, servers: []string{"srv_1"}}},
			replicasBefore: map[string][]string{n: {"srv_1"}}, replicasAfter: map[string][]string{n: {"srv_1"}},
			receipts: []store.CloudflareRecord{{ServerID: "srv_1", ID: n, Type: "A", Content: "192.0.2.1", TTL: 60, RouteID: n, Name: n, Provider: "cf", ProviderKind: "cloudflare", ZoneID: "zone-1", State: store.CloudflarePublished}},
		}
		snap.domains = append(snap.domains, d)
		scopes[n] = s.guard.scopesOf(t.Context(), d)
	}
	ev := s.guard.gather(t.Context(), snap, scopes)
	ev.addresses = s.records.Addresses()
	for _, d := range snap.domains {
		ev.looks = append(ev.looks, fleetingress.LookProof{Domain: d.name, Server: "srv_1", Family: 4, Paths: []string{""}, Address: ev.addresses["srv_1"][0], At: []time.Time{s.now.Add(-time.Second), s.now}})
	}
	if got := decide(snap, ev, s.now, nil); got.Refused() || len(dns.reads) != 2 {
		t.Errorf("reads %v, gaps %+v", dns.reads, got.Gaps)
	}
}

// A route whose port changes as a server comes off it is proven again: every
// status is of the port it dials now (the re-check's H2).
func TestAPortChangeIsProvenAgain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		ed := s.takeOff(t, "srv_2")
		ed.After.(*resourcev1.Route).Port = 9999
		got, err := s.commit(t, ed)
		if err != nil {
			t.Fatal(err)
		}
		if g := gapOf(got, 4); g == nil || g.Reason != "no_upstream" {
			t.Errorf("8080 proved 9999: %+v", got)
		}
	})
}

// An upstream dialled at another port than the route's proves nothing, even
// where the route keeps its port.
func TestAnUpstreamAtAnotherPortProvesNothing(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.look(t)
	for _, u := range s.statuses["srv_1"].Upstreams {
		u.Address = "10.0.0.1:9999"
	}
	got, err := s.commit(t, s.takeOff(t, "srv_2"))
	if err != nil {
		t.Fatal(err)
	}
	if g := gapOf(got, 4); g == nil || g.Reason != "no_upstream" {
		t.Errorf("an upstream at :9999 proved a route at :8080: %+v", got)
	}
}

// A leaving record is the same record whatever its TTL, and the TTL it has live
// is the one the verdict compares: raising it between plan and commit grows the
// outage (the re-check's M5).
func TestATTLRaisedBeforeCommitGrowsTheOutage(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.look(t)
	ed := s.takeOff(t, "srv_2")
	was, err := s.guard.Outage(t.Context(), []revision.FleetEdit{ed})
	if err != nil {
		t.Fatal(err)
	}
	s.dns.records[1].TTL = 3600
	got, err := s.commit(t, ed)
	if err != nil {
		t.Fatal(err)
	}
	if !got.GrewFrom(was) {
		t.Errorf("60 s raised to 3,600 s didn't grow the outage: was %+v, now %+v", was, got)
	}
}

// An entry's family is proven only where what DNS holds is known: a publisher
// whose zone can't be found refuses before the entry's own proof (the
// re-check's M6).
func TestAnEntrysFamilyNeedsItsScopesFound(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.records.Addresses()["srv_1"] = append(s.records.Addresses()["srv_1"], netip.MustParseAddr("2001:db8::1"))
	s.guard.Entry = func(context.Context, string) (Entry, bool, error) {
		return Entry{IPv4: true, IPv6: true, Eligible: []string{"srv_1"}, Known: true}, true, nil
	}
	s.guard.DNS = noZone{s.dns}
	s.look(t)
	got, err := s.commit(t, s.takeOff(t, "srv_2"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Refused() {
		t.Errorf("a zone that can't be found proved the entry's families: %+v", got)
	}
}

// Taking web-1 out of the entry's pool, as web-2 comes off the domain, leaves
// the entry no eligible target after the change: eligibility is judged on the
// labels the change leaves (the re-check's M6).
func TestRelabelingAPoolIsGuarded(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.guard.Entry = func(context.Context, string) (Entry, bool, error) {
		return Entry{IPv4: true, Eligible: []string{"srv_1", "srv_2"}, Pool: "web", Known: true}, true, nil
	}
	s.look(t)
	relabel := revision.FleetEdit{
		Ref:    resource.Ref{Kind: "server.host", Scope: "srv_1", Name: "host"},
		Before: &resourcev1.ServerHost{Labels: map[string]string{"pool": "web"}},
		After:  &resourcev1.ServerHost{Labels: map[string]string{"pool": "other"}},
	}
	got, err := s.commit(t, s.takeOff(t, "srv_2"), relabel)
	if err != nil {
		t.Fatal(err)
	}
	if g := gapOf(got, 4); g == nil || g.Reason != "no_target" {
		t.Errorf("web-1 out of the pool still proved the entry: %+v", got)
	}
	// Relabels alone touch the domain through its entry: taking both servers out
	// of the pool leaves it no target.
	other := relabel
	other.Ref.Scope = "srv_2"
	if got, err = s.commit(t, relabel, other); err != nil || gapOf(got, 4) == nil {
		t.Errorf("relabels that empty the entry's pool passed: %v %+v", err, got)
	}
}

// The commit's fence reads what the change touches again even where planning
// found nothing: a route that sends to the service by the time it commits is a
// domain it touches, unheld, so nothing changes (the re-check's M4).
func TestTheFenceAlwaysReadsAgain(t *testing.T) {
	s := newStand(t, store.SQLite)
	ctx := t.Context()
	revise := func(n int, svc string) {
		r := s.route(t)
		r.Service = svc
		b, err := proto.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.db.Revise(ctx, func(tx *store.RevisionTx) error {
			rev, err := tx.AddRevision(ctx, store.NewRevision{Kind: "route", Scope: "env_a", Name: "www", ID: "route_1", Number: n, Spec: b, Change: "chg_1", At: s.now})
			if err != nil {
				return err
			}
			return tx.PlaceRevision(ctx, rev.ID, rev.Revision, []string{"srv_1", "srv_2"}, s.now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	revise(2, "other")
	ed := s.moveService("srv_2")
	ed.Servers, ed.After = nil, nil
	err := s.guard.Hold(ctx, []revision.FleetEdit{ed}, func(ctx context.Context, judge func(context.Context, *store.Tx) (*revision.FleetOutage, error)) error {
		revise(3, "shop")
		return s.db.Update(ctx, func(tx *store.Tx) error {
			_, err := judge(ctx, tx)
			return err
		})
	})
	if !errors.Is(err, revision.ErrStale) {
		t.Errorf("a domain touched only by commit time was judged unheld: %v", err)
	}
}

// laterScope can't find the zone a domain moves to as the leases are taken, and
// finds it once they're held; it says whether a read came at a scope not held.
type laterScope struct {
	*fakeDNS
	found      int
	held       map[string]bool
	readUnheld bool
}

func (m *laterScope) ScopeOf(context.Context, string, string) (DNSScope, error) {
	m.found++
	if m.found == 1 {
		return DNSScope{}, context.DeadlineExceeded
	}
	return DNSScope{Provider: "cf2", Kind: "cloudflare", ZoneID: "zone-2"}, nil
}

func (m *laterScope) Hold(ctx context.Context, name string, scopes []DNSScope, fn func(context.Context, func(context.Context, *store.Tx) error) error) error {
	for _, sc := range scopes {
		m.held[sc.key()] = true
	}
	return m.fakeDNS.Hold(ctx, name, scopes, fn)
}

func (m *laterScope) Read(ctx context.Context, sc DNSScope, name string) ([]LiveRecord, error) {
	if !m.held[sc.key()] {
		m.readUnheld = true
	}
	return m.fakeDNS.Read(ctx, sc, name)
}

// A publisher's zone found only once the leases are held isn't read: where it's
// published isn't where it was held, so nothing changes (the re-check's M4).
func TestAScopeFoundUnderTheLeaseMustBeHeld(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.look(t)
	dns := &laterScope{fakeDNS: s.dns, held: map[string]bool{}}
	s.guard.DNS = dns
	ed := s.takeOff(t, "srv_2")
	ed.After.(*resourcev1.Route).Publish.Provider = "cf2"
	_, err := s.commit(t, ed)
	if dns.readUnheld || !errors.Is(err, revision.ErrStale) {
		t.Errorf("read unheld %v, err %v", dns.readUnheld, err)
	}
}
