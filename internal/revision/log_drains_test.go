// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"errors"
	"slices"
	"strings"
	"testing"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestDrainRoles(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		e, _, db := setup(t, b, "srv_A")
		e.RequireRoles()
		env := production(t, db)
		project := envProjectOf(t, db, env)
		protected := &r.DrainSpec{Allow: []*r.DrainAllow{{Environment: env}}}
		public := &r.DrainSpec{}
		private := &r.DrainSpec{PrivateDestination: true}
		for _, tc := range []struct {
			name, role     string
			before, after  *r.DrainSpec
			token, exports bool
			action         act
			ok             bool
		}{
			{"developer plans production", store.RoleDeveloper, nil, protected, false, false, planning, true},
			{"developer waits in production", store.RoleDeveloper, nil, protected, false, false, applying, false},
			{"protection before removal", store.RoleDeveloper, protected, public, false, false, applying, false},
			{"viewer cannot export", store.RoleViewer, nil, public, false, false, planning, false},
			{"developer open", store.RoleDeveloper, nil, public, false, false, applying, true},
			{"private needs admin", store.RoleDeveloper, nil, private, false, false, applying, false},
			{"token without logs or write", store.RoleAdmin, nil, public, true, false, planning, false},
			{"write token with logs", store.RoleDeveloper, nil, public, true, true, planning, true},
			{"admin token cannot approve", store.RoleAdmin, nil, protected, true, true, applying, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				caller := place.Caller{UserID: "usr_ada", Grants: []store.Grant{{UserID: "usr_ada", ProjectID: project, Role: tc.role}}}
				if tc.token {
					caller.TokenID = "tok_test"
					caller.TokenExports = tc.exports
				}
				ctx := place.WithCaller(t.Context(), caller)
				it := item{ref: resource.Ref{Kind: "drain", Scope: project, Name: "logs"}, level: resource.LevelProject, spec: tc.after}
				if tc.before != nil {
					it.current = tc.before
				}
				err := db.View(ctx, func(tx *store.Tx) error {
					return e.checkRolesOf(ctx, tx, "user:usr_ada", nil, nil, []item{it}, tc.action)
				})
				if (err == nil) != tc.ok || err != nil && !errors.Is(err, ErrNeedsRole) {
					t.Fatalf("allowed=%t, got %v", tc.ok, err)
				}
			})
		}
	})
}

func TestDrainHistoryBound(t *testing.T) {
	var c drainHistoryCache
	key := drainInterval{"svc_web", 1}
	reads := 0
	read := func(n int) (bool, error) { reads++; return n != 5002, nil }
	for range 100 {
		if !c.permits(key, 5001, read) {
			t.Fatal("valid history refused")
		}
	}
	if reads != 4999 {
		t.Fatal("rescanned history", reads)
	}
	if !c.permits(key, 5002, read) || reads != 5000 {
		t.Fatal("did not read only the new interval", reads)
	}
	for range 10 {
		if c.permits(key, 5004, read) {
			t.Fatal("a move back revived the approval")
		}
	}
	if reads != 5001 || !c.permits(drainInterval{"svc_web", 5003}, 5005, read) {
		t.Fatal("a new approval must have an independent interval", reads)
	}
	retry := drainInterval{"svc_other", 1}
	if c.permits(retry, 3, func(int) (bool, error) { return false, errors.New("temporary read error") }) || !c.permits(retry, 3, read) {
		t.Fatal("a failed read authorized the service or cached a permanent refusal")
	}
}

func TestDrainKeyOnlyEdit(t *testing.T) {
	loki := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://logs.example", User: "user", Tenant: "company", Password: "old"}}
	next := withDrainKey(loki, &r.ConnectionSpec{Loki: &r.ConnectionLoki{Password: "new"}})
	if next.Loki.Password != "new" || next.Loki.User != "user" || next.Loki.Tenant != "company" || next.Loki.Url != loki.Loki.Url || loki.Loki.Password != "old" {
		t.Fatal("lost settings")
	}
	full := &r.ConnectionSpec{Loki: &r.ConnectionLoki{Url: "https://other.example", Password: "new"}}
	if withDrainKey(loki, full) != full {
		t.Fatal("retarget inherited credentials")
	}
	otlp := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Url: "https://logs.example", Uncompressed: true, Headers: []*r.DrainHeader{{Name: "X-Key", Value: "old"}, {Name: "X-Other", Value: "keep"}}}}
	edit := &r.ConnectionSpec{Otlp: &r.ConnectionOtlp{Headers: []*r.DrainHeader{{Value: "new"}}}}
	if withDrainKey(otlp, edit) != edit {
		t.Fatal("chose an ambiguous header")
	}
	edit.Otlp.Headers[0].Name = "x-key"
	next = withDrainKey(otlp, edit)
	if next.Otlp.Headers[0].Value != "new" || next.Otlp.Headers[1].Value != "keep" || !next.Otlp.Uncompressed || otlp.Otlp.Headers[0].Value != "old" {
		t.Fatal("lost headers")
	}
}

func TestDrainApprovalRevision(t *testing.T) {
	propose := func(previous *r.DrainSpec, revision int64, services ...string) *r.DrainSpec {
		d := &r.DrainSpec{}
		for _, service := range services {
			d.Allow = append(d.Allow, &r.DrainAllow{Service: service, Servers: []string{"srv_a"}, ApprovalRevision: 99, ServiceRevision: revision})
		}
		stampDrainApprovals(previous, d, revision)
		return d
	}
	first := propose(nil, 1, "api", "web")
	second := propose(first, 2, "web")
	third := propose(second, 3, "api", "web")
	if first.Allow[0].ApprovalRevision != 1 || third.Allow[0].ApprovalRevision != 3 || third.Allow[1].ApprovalRevision != 1 {
		t.Fatal("accepted an untrusted identity or reset an uninterrupted authorization", first, third)
	}
	third.Paused = true
	fourth := propose(third, 4, "api")
	if fourth.Allow[0].ApprovalRevision != 4 {
		t.Fatal("pause did not break authorization")
	}
	fourth.Allow[0].Servers = []string{"srv_b"}
	if propose(fourth, 5, "api").Allow[0].ApprovalRevision != 5 {
		t.Fatal("move did not break authorization")
	}
}

func TestDrainRemovedServerPlan(t *testing.T) {
	e, _, _ := setup(t, store.SQLite, "srv_A")
	ids := []string{"srv_gone", "srv_also_gone"}
	old := &r.DrainSpec{Allow: []*r.DrainAllow{{Service: "svc_web", ServiceName: "web", ProjectName: "shop", EnvironmentName: "prod", Servers: ids}}}
	notes, err := e.drainNotes(t.Context(), []item{{ref: resource.Ref{Kind: "drain", Name: "logs"}, current: old}})
	if err != nil {
		t.Fatal(err)
	}
	var stops int
	for _, n := range notes {
		if strings.Contains(n.Message, "srv_") {
			t.Fatal("raw ID in plan", n)
		}
		if n.Reason == "drain_stop" {
			stops++
			if !slices.Equal(n.ServerIDs, ids) || !slices.Equal(n.Names, []string{"shop", "prod", "web", "", ""}) || strings.Count(n.Message, "a removed server") != 2 {
				t.Fatal(n)
			}
		}
	}
	if stops != 1 {
		t.Fatal(notes)
	}
}
