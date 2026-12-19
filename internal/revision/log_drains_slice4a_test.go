// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// ADR 0141 slice 4a: a server's own sources, in the plan.

func serverIDs(d *r.DrainSpec) []string {
	var out []string
	for _, s := range d.GetServers() {
		out = append(out, s.GetServer())
	}
	return out
}

func TestDrainServerSelectorResolvesToIDs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.5, "srv_B": 0.5, "srv_C": 0.5})
		apply(t, e, propose(t, e, "Label web", labelled("srv_A", map[string]string{"pool": "web"}), labelled("srv_B", map[string]string{"pool": "web"})))
		resolve := func(d *r.DrainSpec) error {
			return db.View(t.Context(), func(tx *store.Tx) error { return e.resolveDrainServers(t.Context(), tx, d) })
		}
		web := &r.DrainSpec{Sources: []string{drain.SourceSystemLog}, ServerSelector: "pool:web"}
		if err := resolve(web); err != nil || !slices.Equal(serverIDs(web), []string{"srv_A", "srv_B"}) {
			t.Fatalf("pool:web resolved to %v, %v", serverIDs(web), err)
		}
		every := &r.DrainSpec{Sources: []string{drain.SourceAccessLogs}}
		if err := resolve(every); err != nil || !slices.Equal(serverIDs(every), []string{"srv_A", "srv_B", "srv_C"}) {
			t.Fatalf("every server resolved to %v, %v", serverIDs(every), err)
		}
		// Resolved again, as a plan's apply checks it, it's the same: every
		// server once resolved is the servers named.
		again := proto.CloneOf(every)
		if err := resolve(again); err != nil || !proto.Equal(again, every) {
			t.Fatalf("every server resolved again to %v, %v", again, err)
		}
		selected := proto.CloneOf(web)
		if err := resolve(selected); err != nil || !proto.Equal(selected, web) {
			t.Fatalf("a selector resolved again to %v, %v", selected, err)
		}
		named := &r.DrainSpec{Sources: []string{drain.SourceAccessLogs}, Servers: []*r.DrainServer{{Server: "srv_C"}}}
		if err := resolve(named); err != nil || !slices.Equal(serverIDs(named), []string{"srv_C"}) || named.GetServers()[0].GetName() == "" {
			t.Fatalf("a named server resolved to %v, %v", named.GetServers(), err)
		}
		gone := &r.DrainSpec{Sources: []string{drain.SourceAccessLogs}, Servers: []*r.DrainServer{{Server: "srv_gone"}}}
		if err := resolve(gone); err == nil {
			t.Fatal("a server not in the fleet resolved")
		}
		if err := resolve(&r.DrainSpec{Sources: []string{drain.SourceSystemLog}, ServerSelector: "pool:db"}); err == nil || !strings.Contains(err.Error(), "no server matches") {
			t.Fatalf("a selector that matches nothing: %v", err)
		}
		logsOnly := &r.DrainSpec{Sources: []string{drain.SourceLogs}, ServerSelector: "pool:web", Servers: []*r.DrainServer{{Server: "srv_A"}}}
		if err := resolve(logsOnly); err != nil || logsOnly.Servers != nil || logsOnly.ServerSelector != "" {
			t.Fatal("a drain of no server source kept servers")
		}

		// A server that leaves the selector holds the drain; one that comes to
		// match it waits for a plan, and holds nothing.
		web.Connection = "logs"
		stamp := func(d *r.DrainSpec) { stampDrainApprovals(nil, d, 1) }
		stamp(web)
		allowed := func() bool {
			var ok bool
			_ = db.View(t.Context(), func(tx *store.Tx) error {
				org, err := tx.Organization(t.Context())
				if err != nil {
					return err
				}
				ok = e.stillAllowed(t.Context(), tx, org.ID, web)
				return nil
			})
			return ok
		}
		if !allowed() {
			t.Fatal("an unchanged selector holds the drain")
		}
		apply(t, e, propose(t, e, "Label C", labelled("srv_C", map[string]string{"pool": "web"})))
		if !allowed() || len(web.GetServers()) != 2 {
			t.Fatal("a server that came to match held the drain, or joined it")
		}
		refreshed := 0
		e.OnLogDrains(func(context.Context) { refreshed++ })
		apply(t, e, propose(t, e, "Unlabel B", labelled("srv_B", map[string]string{})))
		if allowed() {
			t.Fatal("a server that left the selector didn't hold the drain")
		}
		// H3: a label edit refreshes the grants at once, and a server back in
		// the selector needs a new plan.
		if refreshed == 0 {
			t.Fatal("a label edit didn't refresh the drains' grants")
		}
		apply(t, e, propose(t, e, "Label B again", labelled("srv_B", map[string]string{"pool": "web"})))
		if allowed() {
			t.Fatal("a server back in the selector revived the drain without a plan")
		}
	})
}

// H4: each source on each server has a run of its own. One turned off and on
// again starts afresh, while another that stayed on keeps its run; a server
// added, or back after leaving, starts afresh.
func TestDrainServerApprovals(t *testing.T) {
	propose := func(previous *r.DrainSpec, revision int64, sources []string, servers ...string) *r.DrainSpec {
		d := &r.DrainSpec{Sources: sources}
		for _, s := range servers {
			d.Servers = append(d.Servers, &r.DrainServer{Server: s, SourceApprovals: map[string]int64{drain.SourceSystemLog: 99}})
		}
		stampDrainApprovals(previous, d, revision)
		return d
	}
	both := []string{drain.SourceSystemLog, drain.SourceAccessLogs}
	access := []string{drain.SourceAccessLogs}
	at := func(d *r.DrainSpec, server int, src string) int64 {
		return d.GetServers()[server].GetSourceApprovals()[src]
	}
	first := propose(nil, 1, both, "srv_a")
	off := propose(first, 2, access, "srv_a")
	on := propose(off, 3, both, "srv_a")
	if at(first, 0, drain.SourceSystemLog) != 1 || at(off, 0, drain.SourceAccessLogs) != 1 || at(on, 0, drain.SourceAccessLogs) != 1 {
		t.Fatal("a source that stayed on lost its run", first, off, on)
	}
	if _, kept := off.GetServers()[0].GetSourceApprovals()[drain.SourceSystemLog]; kept || at(on, 0, drain.SourceSystemLog) != 3 {
		t.Fatal("a source turned off and on again kept its old run", off, on)
	}
	added := propose(on, 4, both, "srv_a", "srv_b")
	if at(added, 0, drain.SourceSystemLog) != 3 || at(added, 1, drain.SourceSystemLog) != 4 || at(added, 1, drain.SourceAccessLogs) != 4 {
		t.Fatal("a server added borrowed a run", added)
	}
	gone := propose(added, 5, both, "srv_b")
	back := propose(gone, 6, both, "srv_a", "srv_b")
	if at(back, 0, drain.SourceSystemLog) != 6 || at(back, 1, drain.SourceSystemLog) != 4 {
		t.Fatal("a server back after leaving kept its old run", back)
	}
	back.Paused = true
	if at(propose(back, 7, both, "srv_b"), 0, drain.SourceAccessLogs) != 7 {
		t.Fatal("a pause didn't end the run")
	}
}

func TestDrainServerSourcesNeedInstallAuthority(t *testing.T) {
	loki := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://logs.example/loki/api/v1/push"}}
	for _, src := range drain.ServerSourceList {
		d := &r.DrainSpec{Sources: []string{src}}
		if err := drainSends(d, loki, false); err == nil || !strings.Contains(err.Error(), "install authority") {
			t.Errorf("%s in a project: %v", src, err)
		}
		if err := drainSends(d, loki, true); err != nil {
			t.Errorf("%s for every project: %v", src, err)
		}
	}
}

// The system log and Dockwell's own logs are a session's alone, applied with a
// passkey; containers Dockwell didn't make and access logs take a token with
// the logs grant, as other exports do.
func TestDrainSessionOnlySources(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A")
		e.RequireRoles()
		var org string
		if err := db.View(t.Context(), func(tx *store.Tx) error {
			o, err := tx.Organization(t.Context())
			org = o.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name   string
			source string
			token  bool
			action act
			ok     bool
		}{
			{"admin plans the system log", drain.SourceSystemLog, false, planning, true},
			{"token plans the system log", drain.SourceSystemLog, true, planning, false},
			{"token plans Dockwell's own logs", drain.SourceDockwellLogs, true, planning, false},
			{"token applies the system log", drain.SourceSystemLog, true, applying, false},
			{"token plans access logs", drain.SourceAccessLogs, true, planning, true},
			{"token plans unmanaged logs", drain.SourceUnmanagedLogs, true, planning, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caller := place.Caller{UserID: "usr_ada", Grants: []store.Grant{{UserID: "usr_ada", Role: store.RoleAdmin}}}
				if tc.token {
					caller.TokenID, caller.TokenExports = "tok_test", true
				}
				ctx := place.WithCaller(t.Context(), caller)
				spec := &r.DrainSpec{Sources: []string{tc.source}, Servers: []*r.DrainServer{{Server: "srv_A"}}}
				it := item{ref: resource.Ref{Kind: "drain", Scope: org, Name: "server-logs"}, level: resource.LevelOrganization, spec: spec}
				err := db.View(ctx, func(tx *store.Tx) error {
					return e.checkRolesOf(ctx, tx, "user:usr_ada", nil, nil, []item{it}, tc.action)
				})
				if (err == nil) != tc.ok || err != nil && !errors.Is(err, ErrNeedsRole) {
					t.Fatalf("allowed=%t, got %v", tc.ok, err)
				}
				// A session's apply asks a passkey, even of its own change.
				if !tc.token {
					var protected bool
					_ = db.View(ctx, func(tx *store.Tx) error {
						protected, _, err = e.exportProtection(ctx, tx, &it)
						return err
					})
					if protected != drain.SessionOnly(spec.GetSources()) {
						t.Fatalf("protected %t", protected)
					}
				}
			})
		}
	})
}

func TestDrainServerNotes(t *testing.T) {
	name := func(id string) string { return map[string]string{"srv_a": "web-1", "srv_b": "web-2"}[id] }
	ref := resource.Ref{Kind: "drain", Name: "server-logs"}
	before := &r.DrainSpec{Sources: []string{drain.SourceSystemLog, drain.SourceAccessLogs}, Servers: []*r.DrainServer{{Server: "srv_a"}, {Server: "srv_b"}}}
	after := &r.DrainSpec{Sources: []string{drain.SourceSystemLog}, Servers: []*r.DrainServer{{Server: "srv_a"}}, ClientAddresses: drain.AddressesMasked}
	got := map[string][]string{}
	for _, n := range serverNotes(ref, before, after, name) {
		got[n.Reason] = append(got[n.Reason], n.Message)
	}
	want := map[string][]string{
		"drain_server_stop": {"Stops sending the system log from web-2", "Stops sending access logs from web-1, web-2"},
		"drain_server":      {"Sends the system log from web-1"},
	}
	for reason, messages := range want {
		if !slices.Equal(got[reason], messages) {
			t.Errorf("%s: %q, want %q", reason, got[reason], messages)
		}
	}
	access := &r.DrainSpec{Sources: []string{drain.SourceAccessLogs}, Servers: []*r.DrainServer{{Server: "srv_a"}}, ClientAddresses: drain.AddressesFull, QueryStrings: true}
	for _, n := range serverNotes(ref, nil, access, name) {
		if n.Reason == "drain_access" && (n.Message != "Client addresses are sent whole, with query strings." || !slices.Equal(n.Names, []string{"full", "on"})) {
			t.Fatal(n)
		}
	}
}

// R3: one drain's selector never decides another's. Two drains pin the same
// label revision with different selectors; after pool:web goes web, db, web,
// checking site:west first doesn't bring the pool:web drain back. And a re-plan
// after the hold starts its runs afresh.
func TestDrainSelectorDecisionsAreTheirOwn(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.5})
		apply(t, e, propose(t, e, "Label A", labelled("srv_A", map[string]string{"pool": "web", "site": "west"})))
		resolve := func(d *r.DrainSpec) {
			t.Helper()
			if err := db.View(t.Context(), func(tx *store.Tx) error { return e.resolveDrainServers(t.Context(), tx, d) }); err != nil {
				t.Fatal(err)
			}
			stampDrainApprovals(nil, d, 1)
		}
		west := &r.DrainSpec{Sources: []string{drain.SourceSystemLog}, ServerSelector: "site:west"}
		web := &r.DrainSpec{Sources: []string{drain.SourceSystemLog}, ServerSelector: "pool:web"}
		resolve(west)
		resolve(web)
		allowed := func(d *r.DrainSpec) bool {
			var ok bool
			_ = db.View(t.Context(), func(tx *store.Tx) error {
				org, err := tx.Organization(t.Context())
				if err != nil {
					return err
				}
				ok = e.stillAllowed(t.Context(), tx, org.ID, d)
				return nil
			})
			return ok
		}
		apply(t, e, propose(t, e, "To db", labelled("srv_A", map[string]string{"pool": "db", "site": "west"})))
		apply(t, e, propose(t, e, "Back to web", labelled("srv_A", map[string]string{"pool": "web", "site": "west"})))
		if !allowed(west) {
			t.Fatal("site:west, matched all along, is held")
		}
		if allowed(web) {
			t.Fatal("site:west's decision brought pool:web back after it left")
		}
		// The re-plan after the hold stamps new runs.
		var next *r.DrainSpec
		err := db.Update(t.Context(), func(tx *store.Tx) error {
			org, err := tx.Organization(t.Context())
			if err != nil {
				return err
			}
			next = &r.DrainSpec{Connection: "logs", Sources: web.GetSources(), ServerSelector: "pool:web"}
			it := &item{ref: resource.Ref{Kind: "drain", Scope: org.ID, Name: "web"}, current: web, base: 4}
			return e.prepareDrain(t.Context(), tx, it, next)
		})
		if err != nil && !strings.Contains(err.Error(), "connection") {
			t.Fatal(err)
		}
		if got := next.GetServers()[0].GetSourceApprovals()[drain.SourceSystemLog]; got != 5 {
			t.Fatalf("a re-plan after the hold kept run %d", got)
		}
	})
}

// A stored spec naming the old unmanaged source needs a fresh approval,
// even if it carries the earlier experiment's approval.
func TestDrainRetiredSourceIsHeld(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setupFleet(t, b, map[string]float64{"srv_A": 0.5})
		apply(t, e, propose(t, e, "Label A", labelled("srv_A", map[string]string{"pool": "web"})))
		d := &r.DrainSpec{Sources: []string{drain.SourceSystemLog}, ServerSelector: "pool:web"}
		var held bool
		err := db.View(t.Context(), func(tx *store.Tx) error {
			if err := e.resolveDrainServers(t.Context(), tx, d); err != nil {
				return err
			}
			stampDrainApprovals(nil, d, 1)
			org, err := tx.Organization(t.Context())
			if err != nil {
				return err
			}
			if !e.stillAllowed(t.Context(), tx, org.ID, d) {
				t.Fatal("the drain without the retired source is held")
			}
			d.Sources = append(d.Sources, "unmanaged-logs")
			if e.stillAllowed(t.Context(), tx, org.ID, d) {
				t.Fatal("allowed without an approval")
			}
			d.Servers[0].SourceApprovals[drain.SourceUnmanagedLogs] = 1
			held = !e.stillAllowed(t.Context(), tx, org.ID, d)
			stampDrainApprovals(nil, d, 2)
			if !e.stillAllowed(t.Context(), tx, org.ID, d) || d.Servers[0].SourceApprovals[drain.ApprovalKey(drain.SourceUnmanagedLogs)] != 2 {
				t.Fatal("fresh run not approved")
			}
			notes := serverNotes(resource.Ref{}, nil, d, func(id string) string { return id })
			if !slices.ContainsFunc(notes, func(n Note) bool { return n.Reason == "drain_unmasked" && strings.Contains(n.Message, "unmasked") }) {
				t.Fatal(notes)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !held {
			t.Fatal("a stored spec with a retired source is still allowed")
		}
	})
}
