// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"errors"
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
