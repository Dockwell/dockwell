// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/control/dnswork"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/rfc2136test"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// gate stops a writer after the intent commits and before the request lands.
type gate struct {
	dnsproviders.Guarded
	entered, release chan struct{}
	once             sync.Once
}

func (g *gate) Apply(ctx context.Context, z dnsproviders.Zone, changes []dnsproviders.Change) error {
	g.once.Do(func() { close(g.entered) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.release:
	}
	return g.Guarded.Apply(ctx, z, changes)
}

func newGuardedStand(t *testing.T) (*testStand, *rfc2136test.Server, dnsproviders.Saved, revision.PublishRoute) {
	t.Helper()
	ctx := t.Context()
	s := newHetznerStand(t, map[string]publish.Facts{"srv_1": {Name: "first", Public: []netip.Addr{netip.MustParseAddr("203.0.113.10")}}, "srv_2": {Name: "second", Public: []netip.Addr{netip.MustParseAddr("203.0.113.11")}}})
	primary, err := rfc2136test.Start("127.0.0.1:0", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(primary.Close)
	var orgID string
	if err := s.db.View(ctx, func(tx *store.Tx) error { org, e := tx.Organization(ctx); orgID = org.ID; return e }); err != nil {
		t.Fatal(err)
	}
	spec := &resourcev1.DnsProvider{Provider: "rfc2136", Zones: []string{"example.com"}, EveryProject: true, Rfc2136: &resourcev1.DnsProviderRfc2136{KeyName: "dockwell", Server: primary.Addr, Secret: rfc2136test.Secret}}
	if err := (dnsprovider.Type{}).Validate(spec); err != nil {
		t.Fatal(err)
	}
	if _, result := s.provs.CheckGuarded(ctx, dnsproviders.Saved{Spec: spec}); result.Err != nil {
		t.Fatal(result.Err)
	}
	proposed, err := s.eng.Propose(ctx, revision.Proposal{Actor: "usr_test", Summary: "Connect primary", Edits: []revision.Edit{{Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "primary"}, Spec: spec}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eng.Apply(ctx, proposed.Change); err != nil {
		t.Fatal(err)
	}
	saved, err := s.provs.Named(ctx, "primary")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.View(ctx, func(tx *store.Tx) error {
		scope := store.DNSScope{Connection: saved.ID, Fingerprint: dnsprovider.CredentialFingerprint(saved.Spec), Zone: "example.com", Type: "A", Operation: "delete", NameScope: "random"}
		state, e := tx.DNSScope(ctx, scope)
		if e != nil || dnsproviders.Have(state) != dnsproviders.Has {
			t.Fatalf("saved check %d %v", state, e)
		}
		scope.Fingerprint = "rotated"
		state, e = tx.DNSScope(ctx, scope)
		if e != nil || dnsproviders.Have(state) != dnsproviders.Unknown {
			t.Fatalf("rotated key reused check: %d %v", state, e)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.provs.Factories = map[string]func(string) dnsproviders.API{"rfc2136": func(string) dnsproviders.API { panic("legacy factory reached") }}
	route := revision.PublishRoute{ID: "rte_fleet", Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "fleet"}, Environment: "env_1", Project: "prj_1", Servers: []string{"srv_1", "srv_2"}, After: &resourcev1.Route{Domain: "owner.example.com", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{Provider: "primary", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}}}
	return s, primary, saved, route
}

func TestGuardedPublishersShareLeasesAndNeverAdopt(t *testing.T) {
	ctx := t.Context()
	s, primary, saved, route := newGuardedStand(t)
	api, err := s.provs.OpenGuarded(ctx, saved)
	if err != nil {
		t.Fatal(err)
	}
	zs, err := api.Zones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	g := &gate{Guarded: api, entered: make(chan struct{}), release: make(chan struct{})}
	s.provs.GuardedFactories = map[string]func(dnsproviders.Credentials) (dnsproviders.Guarded, error){"rfc2136": func(dnsproviders.Credentials) (dnsproviders.Guarded, error) { return g, nil }}
	if err := primary.Seed("owner.example.com. 60 IN A 203.0.113.10"); err != nil {
		t.Fatal(err)
	}
	plan := func() (map[resource.Ref][]resource.Step, error) {
		return s.pub.Plan(ctx, "chg_1", []revision.PublishRoute{route}, nil)
	}
	if _, err := plan(); err == nil || !strings.Contains(err.Error(), "didn't make") {
		t.Fatalf("owner record: %v", err)
	}
	if err := primary.Seed("*.wild.example.com. 60 IN A 192.0.2.99"); err != nil {
		t.Fatal(err)
	}
	route.After.Domain = "fleet.wild.example.com"
	steps, err := plan()
	if err != nil || len(steps[route.Ref]) != 2 {
		t.Fatalf("plan: %v %v", steps, err)
	}
	for _, step := range steps[route.Ref] {
		if !strings.Contains(step.Provider.Routing, "hasn't confirmed") {
			t.Fatal("missing scope warning")
		}
		if err := dnsproviders.WithLeases(ctx, s.db, saved.Name, zs[0].ID, []dnsproviders.RRSet{{Name: "other.example.com", Type: "A"}}, func(ctx context.Context, _ *dnsproviders.Leases) error {
			short, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, err := s.pub.Apply(short, "chg_1", route, *step.Provider)
			return err
		}); err != nil {
			t.Fatalf("unrelated lease stopped apply: %v", err)
		}
	}
	var rows []store.CloudflareRecord
	read := func() {
		t.Helper()
		if err := s.db.View(ctx, func(tx *store.Tx) error { var e error; rows, e = tx.CloudflareRecordsOf(ctx, route.ID); return e }); err != nil || len(rows) != 2 {
			t.Fatalf("rows: %+v %v", rows, err)
		}
		slices.SortFunc(rows, func(a, b store.CloudflareRecord) int { return strings.Compare(a.Content, b.Content) })
	}
	read()
	other := &publish.Publisher{Providers: s.provs, DB: s.db}
	done := make(chan error, 1)
	first, second := rows[0].ID, rows[1].ID
	go func() { done <- s.pub.PutBack(ctx, first) }()
	select {
	case <-g.entered:
	case err := <-done:
		t.Fatalf("writer stopped early: %v", err)
	}
	start := time.Now()
	err = other.PutBack(ctx, second)
	close(g.release)
	if elapsed := time.Since(start); elapsed < 9*time.Second || elapsed > 13*time.Second {
		t.Fatalf("lease wait %v", elapsed)
	}
	if !errors.Is(err, store.ErrDNSLease) {
		t.Fatalf("two holders: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{})
	go func() {
		done <- dnsproviders.WithLeases(ctx, s.db, saved.Name, zs[0].ID, []dnsproviders.RRSet{{Name: route.After.Domain, Type: "A"}}, func(context.Context, *dnsproviders.Leases) error {
			close(held)
			time.Sleep(300 * time.Millisecond)
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatal(err)
	}
	if err := other.PutBack(ctx, second); err != nil {
		t.Fatalf("did not wait for release: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := s.pub.Apply(ctx, "release", route, resource.ProviderStep{ProviderKind: "rfc2136", Provider: saved.Name, Name: route.After.Domain, Action: resource.ProviderReleaseDNS}); err == nil || !strings.Contains(err.Error(), "handed over") {
		t.Fatalf("release: %v", err)
	}
	if err := s.pub.EntryDNS(ctx, store.CloudAsset{Name: route.After.Domain, IPv4: "192.0.2.43"}, true, nil); err == nil || !strings.Contains(err.Error(), "cloud entry") {
		t.Fatalf("cloud: %v", err)
	}
	// Address changes are an inseparable pair even if the provider refuses.
	if err := s.pub.Readdress(ctx, first, "203.0.113.13"); err != nil {
		t.Fatal(err)
	}
	changed := rows[0]
	changed.Content = "203.0.113.13"
	if err := s.pub.Readdress(ctx, dnsproviders.Receipt(changed).Key(), rows[0].Content); err != nil {
		t.Fatal(err)
	}
	if err := s.pub.Withdraw(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := other.Withdraw(ctx, second); !errors.Is(err, dnsproviders.ErrLastLiveRecord) {
		t.Fatal(err)
	}
	if err := primary.Seed(rows[0].Name + ". 60 IN A " + rows[0].Content); err != nil {
		t.Fatal(err)
	}
	if err := s.pub.PutBack(ctx, first); !errors.Is(err, dnsproviders.ErrNotOurs) || !strings.Contains(err.Error(), route.After.Domain) {
		t.Fatal(err)
	}
	read()
	if !rows[0].ForeignValue || rows[0].State != store.CloudflareWithdrawn {
		t.Fatalf("adopted owner's record: %+v", rows[0])
	}
	id := dnsproviders.Receipt(rows[1])
	// The owner changes the set's TTL at the server. Dockwell itself refuses
	// to change a TTL its value shares with another.
	primary.SetTTL(id.Name, dns.TypeA, 300)
	if err := s.pub.Sync(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	read()
	if rows[1].State != store.CloudflareChanged {
		t.Fatal("drift missed TTL edit")
	}
	if err := s.provs.VerifyReceipts(ctx, saved, rows, true); err == nil {
		t.Fatal("rotation ignored changed receipts")
	}
	route.Before, route.After = route.After, nil
	cleanup, err := plan()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range cleanup[route.Ref] {
		if _, err := s.pub.Apply(ctx, "chg_remove", route, *step.Provider); err != nil {
			t.Fatal(err)
		}
	}
	after, err := api.Read(ctx, zs[0], id.Name, id.Type)
	if err != nil || len(after.Values) != 2 || after.TTL != 300 {
		t.Fatalf("removed owner values: %+v %v", after, err)
	}
	if err := s.db.View(ctx, func(tx *store.Tx) error {
		left, e := tx.CloudflareRecordsOf(ctx, route.ID)
		if len(left) != 0 {
			t.Errorf("left receipts: %+v", left)
		}
		return e
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGuardedSplitCommitsOnlySuccessfulIntents(t *testing.T) {
	ctx := t.Context()
	s, primary, saved, _ := newGuardedStand(t)
	var calls []string
	var intents []dnswork.Intent
	for _, name := range []string{"ok.example.com", "denied.example.com"} {
		row := store.CloudflareRecord{Provider: saved.Name, ProviderKind: "rfc2136", ZoneID: "rfc2136:" + saved.ID + ":example.com", Zone: "example.com", Name: name, Type: "A", Content: "192.0.2.2", TTL: 60, Fleet: true, ServerID: "srv_1", RouteID: name, CreatedAt: time.Now()}
		row.ID = dnsproviders.Receipt(row).Key()
		intents = append(intents, dnswork.Intent{Row: row, Goal: dnswork.Publish, Committed: func() { calls = append(calls, name) }})
	}
	primary.Deny("denied.example.com", "A")
	if err := s.pub.GuardedBatch(ctx, intents); !errors.Is(err, dnsproviders.ErrRefused) {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"ok.example.com"}) {
		t.Fatal(calls)
	}
}

func TestGuardedHeldSetAllowsPortChange(t *testing.T) {
	ctx := t.Context()
	s, _, _, route := newGuardedStand(t)
	plan := func() ([]resource.Step, error) {
		m, err := s.pub.Plan(ctx, "plan", []revision.PublishRoute{route}, nil)
		return m[route.Ref], err
	}
	steps, err := plan()
	if err != nil || len(steps) != 2 {
		t.Fatal(steps, err)
	}
	for _, step := range steps {
		if _, err := s.pub.Apply(ctx, "plan", route, *step.Provider); err != nil {
			t.Fatal(err)
		}
	}
	invalid := *steps[0].Provider
	invalid.Record = nil
	if _, err := s.pub.Apply(ctx, "bad", route, invalid); err == nil || errors.Is(err, dnsproviders.ErrNotOurs) || !strings.Contains(err.Error(), route.After.Domain) {
		t.Fatalf("invalid step: %v", err)
	}
	route.Before = proto.CloneOf(route.After)
	route.After.Port = 8081
	for _, state := range []string{store.DNSUnsure, store.DNSWriting} {
		if err := s.db.Update(ctx, func(tx *store.Tx) error {
			rows, err := tx.CloudflareRecordsOf(ctx, route.ID)
			if err != nil {
				return err
			}
			rows[0].State = state
			return tx.PutCloudflareRecord(ctx, rows[0])
		}); err != nil {
			t.Fatal(err)
		}
		if steps, err := plan(); err != nil || len(steps) != 0 {
			t.Fatalf("port edit: %v %v", steps, err)
		}
		server := s.pub.Server
		s.pub.Server = func(ctx context.Context, id string) (publish.Facts, error) {
			f, err := server(ctx, id)
			if id == "srv_1" {
				f.Public = append(f.Public, netip.MustParseAddr("2001:db8::1"))
			}
			return f, err
		}
		if steps, err := plan(); err != nil || len(steps) != 1 || steps[0].Provider.Record.Type != "AAAA" {
			t.Fatalf("unrelated AAAA edit: %v %v", steps, err)
		}
		s.pub.Server = server
		route.Servers = []string{"srv_1"}
		if _, err := plan(); !errors.Is(err, dnsproviders.ErrUnsure) {
			t.Fatalf("changed held set: %v", err)
		}
		route.Servers = []string{"srv_1", "srv_2"}
	}
}

func TestGuardedScopeFollowsSavedCredential(t *testing.T) {
	ctx := t.Context()
	s, _, saved, route := newGuardedStand(t)
	scope := store.DNSScope{Connection: saved.ID, Fingerprint: dnsprovider.CredentialFingerprint(saved.Spec), Zone: "example.com", Type: "A", Operation: "add", NameScope: "host", State: int(dnsproviders.Has)}
	draft := scope
	draft.Connection = ""
	draft.Fingerprint = "abandoned"
	if err := s.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.PutDNSScope(ctx, draft); err != nil {
			return err
		}
		return tx.PutDNSScope(ctx, scope)
	}); err != nil {
		t.Fatal(err)
	}
	steps, err := s.pub.Plan(ctx, "plan", []revision.PublishRoute{route}, nil)
	if err != nil || len(steps[route.Ref]) == 0 {
		t.Fatal(steps, err)
	}
	for _, step := range steps[route.Ref] {
		if step.Provider.Routing != "" {
			t.Fatal(step.Provider.Routing)
		}
	}
	next := proto.CloneOf(saved.Spec)
	next.Rfc2136.AllowPrivate = true
	newScope := scope
	newScope.Fingerprint = dnsprovider.CredentialFingerprint(next)
	var orgID string
	if err := s.db.Update(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		orgID = org.ID
		return tx.PutDNSScope(ctx, newScope)
	}); err != nil {
		t.Fatal(err)
	}
	change, err := s.eng.Propose(ctx, revision.Proposal{Actor: "usr_test", Summary: "Rotate", Edits: []revision.Edit{{Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: saved.Name}, Spec: next}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.eng.Apply(ctx, change.Change); err != nil {
		t.Fatal(err)
	}
	check := func(key store.DNSScope, want dnsproviders.Have) {
		t.Helper()
		if err := s.db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.DNSScope(ctx, key)
			if dnsproviders.Have(got) != want {
				t.Errorf("scope %q %q state %d, want %d", key.Connection, key.Fingerprint, got, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(scope, dnsproviders.Unknown)
	check(draft, dnsproviders.Unknown)
	check(newScope, dnsproviders.Has)
	s.deleteProvider(t, saved.Name)
	check(newScope, dnsproviders.Unknown)
}

func TestRoute53MoveAndReleaseRefusals(t *testing.T) {
	for _, side := range []struct {
		from, to string
		release  bool
	}{
		{dnsprovider.Route53, dnsprovider.Hetzner, false},
		{dnsprovider.Cloudflare, dnsprovider.Route53, false},
		{dnsprovider.Route53, "", true},
	} {
		err := publish.GuardedMoveRefusal("www.example.org", side.from, side.to, side.release)
		if err == nil || !strings.Contains(err.Error(), "Route 53") {
			t.Fatal(side, err)
		}
	}
}
