// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// One hold after a restore covers provider work: DNS changes wait, and so do
// server deletions at a cloud provider, and the one resume that
// DomainService.ResumeDnsWork runs releases both (#1296).
func TestOneResumeReleasesDNSChangesAndServerDeletions(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "lost")
		connectVultr(t, m)
		a := lostAtVultr(t, m)
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID, DeleteIds: []string{vid(501)}}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutSetting(t.Context(), "dns_guarded_held", []byte("1"))
		}); err != nil {
			t.Fatal(err)
		}
		lease := func() error {
			return m.DB.Update(t.Context(), func(tx *store.Tx) error {
				l := store.DNSLease{Provider: "desec", ZoneID: "example.org", Name: "app.example.org", Type: "A", Holder: "publish"}
				return tx.TakeDNSLease(t.Context(), &l)
			})
		}
		if err := lease(); !errors.Is(err, store.ErrDNSHeld) || !strings.Contains(err.Error(), "DNS changes and server deletions at providers are paused") {
			t.Fatalf("a DNS change while held = %v", err)
		}
		if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "resume provider work in Integrations") {
			t.Fatalf("a server deletion while held = %v", err)
		}
		m.reconcile(t.Context(), time.Now())
		if deletes := fake.saw("DELETE"); len(deletes) != 0 {
			t.Fatalf("deleted at Vultr while held: %v", deletes)
		}
		review, err := m.Review(t.Context(), Vultr)
		if u := review.GetUnresolved(); err != nil || len(u) != 1 || !strings.Contains(u[0].GetFailure(), "resume provider work in Integrations") {
			t.Fatalf("review while held = %v, %v", review, err)
		}

		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error { return tx.ResumeDNSWork(t.Context()) }); err != nil {
			t.Fatal(err)
		}
		if err := lease(); err != nil {
			t.Fatalf("a DNS change after the resume = %v", err)
		}
		m.reconcile(t.Context(), time.Now())
		if deletes := fake.saw("DELETE"); len(deletes) != 1 {
			t.Fatalf("deletes at Vultr after the resume = %v", deletes)
		}
		if left := onlyVultr(t, m); left.State != stateClosed {
			t.Fatalf("receipt after the resume = %+v", left)
		}
	})
}
