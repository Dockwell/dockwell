// SPDX-License-Identifier: AGPL-3.0-only

package drains

import (
	"strings"
	"testing"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDrainReadAudit(t *testing.T) {
	testDrainReadAudit(t, false)
}

func TestDrainKeptReadAudit(t *testing.T) {
	testDrainReadAudit(t, true)
}

func testDrainReadAudit(t *testing.T, kept bool) {
	ctx := t.Context()
	db, _ := storetest.Open(t, store.SQLite)
	events := func(n int) {
		t.Helper()
		if err := db.View(ctx, func(tx *store.Tx) error {
			got, err := tx.EventsOfAction(ctx, "logs.read")
			if len(got) != n {
				t.Errorf("got %d events, want %d", len(got), n)
			}
			for i := range got {
				e := &got[i]
				if e.Target != "svc_web" || e.Actor != "drain:drn_a" || !strings.Contains(e.Detail, "receiver") {
					t.Error(e)
				}
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	const server = "srv_one"
	allow := map[string]string{"drn_a/svc_web": "receiver"}
	s := New(db, nil, nil)
	s.replaceSources(ctx, server, allow)
	events(0)
	st := &v.DrainStatus{Drain: "drn_a", Sources: make([]*v.DrainCounts, 1025)}
	st.Sources[0] = &v.DrainCounts{Service: "svc_web"}
	s.record(server, st)
	if len(s.status) != 0 {
		t.Fatal("accepted oversized status")
	}
	events(0)
	st.Sources = st.Sources[:1]
	if kept {
		st.Sources = nil
		st.KeptServices = []string{"svc_unapproved"}
		s.record(server, st)
		events(0)
		st.KeptServices = []string{"svc_web", "svc_web"}
	}
	s.record("srv_wrong", st)
	events(0)
	s.record(server, st)
	s.record(server, st)
	if len(s.status[server+"/drn_a"].GetSources()) != len(st.GetSources()) {
		t.Fatal("missing live source")
	}
	events(1)
	s = New(db, nil, nil)
	s.replaceSources(ctx, server, allow)
	s.record(server, st)
	events(1)
	s.record(server, &v.DrainStatus{Drain: "drn_a", Sources: []*v.DrainCounts{{Service: "svc_web"}}})
	events(1)
	s.replaceSources(ctx, server, nil)
	s.record(server, st)
	events(2)
}

func TestDrainHostVisibility(t *testing.T) {
	for _, g := range []store.Grant{{ProjectID: store.Install, Role: store.RoleViewer}, {ProjectID: store.Install, Role: store.RoleDeveloper}, {ProjectID: "prj_test", Role: store.RoleAdmin}, {ProjectID: store.Install, Role: store.RoleAdmin}} {
		ctx := place.WithCaller(t.Context(), place.Caller{Grants: []store.Grant{g}})
		if maySeeEndpoint(ctx) != (g.Role == store.RoleAdmin && g.ProjectID == store.Install) {
			t.Error(g)
		}
	}
}

func TestDrainFailureCodes(t *testing.T) {
	for _, code := range []string{"limit", "mask", "policy", "blocked", "loki_blocked", "key", "checkpoint", "gap", "unreachable"} {
		if !failing(&v.DrainStatus{Code: code}) {
			t.Error(code)
		}
	}
	if failing(&v.DrainStatus{Code: "api"}) || failing(&v.DrainStatus{Code: "sending"}) {
		t.Fatal("healthy delivery counted as failure")
	}
	if !failing(&v.DrainStatus{Code: "sending", Metrics: &v.DrainMetrics{Code: "key"}}) {
		t.Fatal("a refused key for metrics isn't a failure")
	}
	for _, code := range []string{"sending", "lost", "no_cgroup"} {
		if failing(&v.DrainStatus{Code: "sending", Metrics: &v.DrainMetrics{Code: code}}) {
			t.Fatal(code, "is a state, not a failing drain")
		}
	}
}
