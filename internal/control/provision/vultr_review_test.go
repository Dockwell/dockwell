// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The review of slice 2 (ADR 0146). Each holds for both providers, as the code
// is shared; these run at Vultr, and the ID check at DigitalOcean too.

func lostAtVultr(t *testing.T, m *Manager) store.CloudAsset {
	t.Helper()
	if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); !errors.Is(err, revision.ErrCloudCleanup) {
		t.Fatalf("a lost answer = %v", err)
	}
	return onlyVultr(t, m)
}

// M1: a cleanup whose own deadline has passed still records what it left,
// and a create left creating with its server's ID, past its ticket and
// cleanup's time, goes to review.
func TestACleanupThatRanOutOfTimeIsStillRecorded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := vultrFixture(t, backend, "")
		connectVultr(t, m)
		a := store.CloudAsset{
			ResourceID: "csv_late", ChangeID: "chg_late", Marker: "dw-late", Kind: "cloud.server", Name: "web-8", Location: "fra",
			Provider: Vultr, ProviderKey: vid(508), ProviderClaim: vid(508), State: stateCreating,
		}
		if err := m.record(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		expired, cancel := context.WithCancel(t.Context())
		cancel()
		err := m.cleanupWith(expired, store.Change{ID: "chg_late"}, &a, true, func() error { return context.DeadlineExceeded })
		if err == nil {
			t.Fatal("a cleanup that couldn't delete reported nothing")
		}
		if left, err := m.asset(t.Context(), "csv_late"); err != nil || left.State != stateCleanup || left.FailedAt.IsZero() {
			t.Fatalf("after a cleanup out of time, the receipt is %+v, %v", left, err)
		}
		stuck := store.CloudAsset{
			ResourceID: "csv_stuck", ChangeID: "chg_stuck", Marker: "dw-stuck", Kind: "cloud.server", Name: "web-9", Location: "fra",
			Provider: Vultr, ProviderKey: vid(509), ProviderClaim: vid(509), State: stateCreating,
			ExpiresAt: time.Now().Add(-joinTTL - operationTimeout - time.Minute),
		}
		if err := m.record(t.Context(), stuck); err != nil {
			t.Fatal(err)
		}
		m.reconcile(t.Context(), time.Now())
		if left, _ := m.asset(t.Context(), "csv_stuck"); left.State != stateCleanup || left.FailedAt.IsZero() {
			t.Fatalf("a create left creating past its deadline = %+v", left)
		}
		summary, err := m.Accounts(t.Context())
		if err != nil || summary.GetProviders()[2].GetNeedsReview() != 2 {
			t.Fatalf("summary = %v, %v", summary, err)
		}
	})
}

// M2: while a restored control plane is held, no delete at the provider runs,
// a resumed resolution's included, and the receipt stays in review.
func TestAResumedResolutionWaitsForTheRestoreHold(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "lost")
		connectVultr(t, m)
		a := lostAtVultr(t, m)
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID, DeleteIds: []string{vid(501)}}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.failure = "delete-refused"
		fake.mu.Unlock()
		if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutSetting(t.Context(), "dns_guarded_held", []byte("1"))
		}); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.failure = ""
		fake.mu.Unlock()
		before := len(fake.saw("DELETE"))
		// As a resumed change runs its step again.
		edit := revision.CloudEdit{ID: a.ResourceID, Ref: resolve.Resources[0].Ref, Resolve: resolve.CloudResolve}
		err = m.ApplyCloud(t.Context(), store.Change{ID: resolve.Change}, edit, resource.ProviderStep{Action: resource.ProviderResolveCreate})
		if !errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "paused after the restore") {
			t.Fatalf("a resumed resolution while held = %v", err)
		}
		if after := len(fake.saw("DELETE")); after != before {
			t.Fatal("a held plane deleted at Vultr")
		}
		if left := onlyVultr(t, m); left.State != stateDeleting {
			t.Fatalf("receipt = %+v", left)
		}
	})
}

// M3: with the old key revoked, a retirement plan, with a new key or the old
// one kept, closes what's open as retired, says what may still be billed, and
// lets the connection be replaced or disconnected.
func TestARetirementRecoversFromARevokedKey(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Run("cleanup, with a new key", func(t *testing.T) {
			m, fake := vultrFixture(t, backend, "")
			connectVultr(t, m)
			if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); err != nil {
				t.Fatal(err)
			}
			a := onlyVultr(t, m)
			edit, notes, err := m.Removal(t.Context(), a.ServerID)
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			delete(fake.droplets, 501)
			fake.revoked = vultrKey
			fake.mu.Unlock()
			remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "Vultr", Notes: notes}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Engine.Apply(t.Context(), remove.Change); !errors.Is(err, revision.ErrCloudCleanup) {
				t.Fatalf("a delete with a revoked key = %v", err)
			}
			if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-rotated"}, byAdmin); err == nil {
				t.Fatal("a new key was taken while the old receipt couldn't be checked")
			}
			retire, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-rotated", RetireOpen: true}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			if notes := notesOf(retire); !strings.Contains(notes, "Dockwell can't check web-4 at Vultr (Vultr server "+vid(501)+"). If it exists, Vultr keeps billing it") ||
				!strings.Contains(notes, "Look for servers tagged "+ownerTag(a.Marker)+" at Vultr") || retire.Summary != "Retire what Dockwell can't check at Vultr" {
				t.Fatalf("retirement %q: %s", retire.Summary, notes)
			}
			if !retire.CloudChange() {
				t.Fatal("a retirement asks no passkey")
			}
			if err := m.Engine.Apply(t.Context(), retire.Change); err != nil {
				t.Fatal(err)
			}
			if left := onlyVultr(t, m); left.State != stateRetired {
				t.Fatalf("receipt = %+v", left)
			}
			review, err := m.Review(t.Context(), Vultr)
			if err != nil || len(review.GetServers()) != 1 || !review.GetServers()[0].GetRetired() {
				t.Fatalf("review = %v, %v", review, err)
			}
			disconnect, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, Disconnect: true}, byAdmin)
			if err != nil {
				t.Fatalf("a disconnect after retiring: %v", err)
			}
			if err := m.Engine.Apply(t.Context(), disconnect.Change); err != nil {
				t.Fatal(err)
			}
		})
		t.Run("unresolved, keeping the revoked key", func(t *testing.T) {
			m, fake := vultrFixture(t, backend, "lost")
			connectVultr(t, m)
			a := lostAtVultr(t, m)
			fake.mu.Lock()
			fake.revoked = vultrKey
			fake.mu.Unlock()
			retire, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, RetireOpen: true}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Engine.Apply(t.Context(), retire.Change); err != nil {
				t.Fatal(err)
			}
			if left := onlyVultr(t, m); left.State != stateRetired {
				t.Fatalf("receipt = %+v", left)
			}
			assertTicket(t, m, a.TokenID, true)
		})
	})
}

// M4: a create closed at Vultr isn't reopened by what a later connection
// sees after a disconnect: Vultr gives no account ID to prove it's the same.
func TestAClosedCreateIsNotReopenedAfterADisconnect(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "lost")
		connectVultr(t, m)
		fake.mu.Lock()
		fake.hide = 1 << 20
		fake.mu.Unlock()
		a := lostAtVultr(t, m)
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), closing.Change); err != nil {
			t.Fatal(err)
		}
		disconnect, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, Disconnect: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), disconnect.Change); err != nil {
			t.Fatal(err)
		}
		other, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-other"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), other.Change); err != nil {
			t.Fatal(err)
		}
		show(fake)
		m.reconcile(t.Context(), time.Now())
		if after := onlyVultr(t, m); after.State != stateClosed {
			t.Fatalf("a closed create after a disconnect and reconnect = %+v", after)
		}
	})
}

// M5: a resolution is refused when a server it didn't show carries the marker
// as it commits, however old the create, past the hourly search's day.
func TestAResolutionIsRefusedWhenAnUnshownServerIsLive(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "lost")
		connectVultr(t, m)
		fake.mu.Lock()
		fake.hide = 1 << 20
		fake.mu.Unlock()
		a := lostAtVultr(t, m)
		a.AttemptedAt = time.Now().Add(-searchFor - time.Hour)
		if err := m.record(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		show(fake)
		if err := m.Engine.Apply(t.Context(), closing.Change); err == nil || !strings.Contains(err.Error(), "turned up with web-4's tag since review") {
			t.Fatalf("a close with an unshown server live = %v", err)
		}
		if left := onlyVultr(t, m); left.State != stateUnsure {
			t.Fatalf("receipt = %+v", left)
		}
	})
}

// M6: a read that answers with another server than the one asked for is no
// proof of it, at Vultr and at DigitalOcean, so a key can't be bound by it.
func TestAReadOfAnotherServerIsNotTaken(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		connectVultr(t, m)
		if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.otherID = true
		fake.mu.Unlock()
		if _, err := m.serversFor(Vultr, vultrKey).Server(t.Context(), vid(501)); err == nil || !strings.Contains(err.Error(), "another instance") {
			t.Fatalf("a read answered with another instance = %v", err)
		}
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-other"}, byAdmin); err == nil {
			t.Fatal("a key was bound by an answer about another instance")
		}
		dm, dfake := doFixture(t, backend, "")
		connectDO(t, dm)
		if err := dm.Engine.Apply(t.Context(), planDroplet(t, dm).Change); err != nil {
			t.Fatal(err)
		}
		dfake.mu.Lock()
		dfake.otherID = true
		dfake.mu.Unlock()
		if _, err := dm.serversFor(DigitalOcean, doToken).Server(t.Context(), "501"); err == nil || !strings.Contains(err.Error(), "another Droplet") {
			t.Fatalf("a DigitalOcean read answered with another Droplet = %v", err)
		}
	})
}

// L1: Vultr's OS IDs are numbers, so Ubuntu 24.04 comes first by its name,
// among the releases Vultr offers.
func TestUbuntu2404IsOfferedFirstAtVultr(t *testing.T) {
	t.Parallel()
	c := Catalog{Images: []Choice{
		{Name: "2136", Label: "Debian 12 x64 (bookworm)"},
		{Name: "1743", Label: "Ubuntu 22.04 LTS x64"},
		{Name: "2465", Label: "Ubuntu 25.04 x64"},
		{Name: "2284", Label: "Ubuntu 24.04 LTS x64"},
	}}
	(&Manager{}).order(&c)
	if c.Images[0].Name != "2284" {
		t.Fatalf("first image = %+v", c.Images[0])
	}
}
