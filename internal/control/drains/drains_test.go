// SPDX-License-Identifier: AGPL-3.0-only

package drains

import (
	"strings"
	"testing"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/revision"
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

// H3: a connection saved with an address that can't be read, as a syslog host
// with a newline from before it was refused, lists its drain without a host,
// never a panic.
func TestDrainUnreadableEndpoint(t *testing.T) {
	s := &Service{}
	for _, c := range []*r.ConnectionSpec{
		{Syslog: &r.ConnectionSyslog{Host: "logs.example.com\n", Port: 6514}},
		{Loki: &r.ConnectionLoki{Url: "https://logs.example.com/\x7f"}},
	} {
		info := s.info(t.Context(), revision.LogDrain{ID: "drn_1", Name: "papertrail", Spec: &r.DrainSpec{Paused: true}, Connection: c})
		if info.GetHost() != "" {
			t.Fatalf("%q", info.GetHost())
		}
	}
}

// M3: a saved connection is checked for what its drains send: metrics alone
// when no drain on it sends logs.
func TestDrainSourcesOfAConnection(t *testing.T) {
	rows := []revision.LogDrain{
		{Spec: &r.DrainSpec{Connection: "dd", Sources: []string{"container-metrics"}}},
		{Spec: &r.DrainSpec{Connection: "dd", Sources: []string{"host-metrics", "container-metrics"}}},
		{Spec: &r.DrainSpec{Connection: "loki"}},
	}
	if got := sourcesOn(rows, "dd"); strings.Join(got, ",") != "container-metrics,host-metrics" {
		t.Fatal(got)
	}
	if got := sourcesOn(rows, "loki"); strings.Join(got, ",") != "container-logs" {
		t.Fatal(got)
	}
	if got := sourcesOn(rows, "unused"); got != nil {
		t.Fatal(got)
	}
}
