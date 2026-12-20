// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The review's second round (ADR 0146).

// A lost create that no search has found a server for, yet.
func lostAndHidden(t *testing.T, m *Manager, fake *fakeDO) store.CloudAsset {
	t.Helper()
	fake.mu.Lock()
	fake.hide = 1 << 20
	fake.mu.Unlock()
	lostCreate(t, m)
	m.reconcile(t.Context(), time.Now())
	return onlyAsset(t, m)
}

func show(fake *fakeDO) {
	fake.mu.Lock()
	fake.hide = 0
	fake.mu.Unlock()
}

// High: a resolution planned before a search found Droplet 501 lists nothing,
// so its commit refuses it, as the receipt's version moved: 501 stays in review.
func TestAResolutionPlannedBeforeADiscoveryIsRefused(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		a := lostAndHidden(t, m, fake)
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if r := closing.CloudResolve; r == nil || r.Version != a.Version || len(r.Shown) != 0 {
			t.Fatalf("the plan pins %+v, the receipt is at %d", r, a.Version)
		}
		show(fake)
		m.reconcile(t.Context(), time.Now())
		if found := onlyAsset(t, m); found.Configured != "501" || found.Version <= a.Version {
			t.Fatalf("the search's discovery = %+v", found)
		}
		if err := m.Engine.Apply(t.Context(), closing.Change); err == nil || !strings.Contains(err.Error(), "changed since review") {
			t.Fatalf("a resolution from before the discovery = %v", err)
		}
		if after := onlyAsset(t, m); after.State != stateUnsure {
			t.Fatalf("the refused resolution closed it: %+v", after)
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if u := review.GetUnresolved(); len(u) != 1 || len(u[0].GetCandidates()) != 1 || u[0].GetCandidates()[0].GetId() != "501" {
			t.Fatalf("review = %v", u)
		}
		// Planned again, it lists 501, and closes over exactly that.
		again, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), again.Change); err != nil {
			t.Fatal(err)
		}
		if closed := onlyAsset(t, m); closed.State != stateClosed || closed.Configured != "501" {
			t.Fatalf("closed = %+v", closed)
		}
	})
}

// M1: a receipt keeps its account for the whole search, closed or not: a
// tagged server seen through another team's token never reopens it.
func TestDiscoveryUnderAnotherAccountNeverReopensAReceipt(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		a := lostAndHidden(t, m, fake)
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), closing.Change); err != nil {
			t.Fatal(err)
		}
		disconnect, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, Disconnect: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), disconnect.Change); err != nil {
			t.Fatal(err)
		}
		other, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken + "-other"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), other.Change); err != nil {
			t.Fatal(err)
		}
		show(fake)
		m.reconcile(t.Context(), time.Now())
		if after := onlyAsset(t, m); after.State != stateClosed || after.Account != "team-1" {
			t.Fatalf("a team-1 receipt under team 2's token = %+v", after)
		}
	})
}

// M2: a delete refused again keeps the time it first failed, so its alert's
// hour isn't reset, until DigitalOcean confirms the server gone.
func TestARepeatedRefusalKeepsTheFirstFailureTime(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		a := lostCreate(t, m)
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID, DeleteIds: []string{"501"}}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.failure = "delete-refused"
		fake.mu.Unlock()
		if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		first := onlyAsset(t, m)
		first.FailedAt = time.Now().Add(-59 * time.Minute).UTC().Truncate(time.Millisecond)
		if err := m.record(t.Context(), first); err != nil {
			t.Fatal(err)
		}
		m.reconcile(t.Context(), time.Now())
		if again := onlyAsset(t, m); again.State != stateDeleting || !again.FailedAt.Equal(first.FailedAt) {
			t.Fatalf("after a second refusal, failed at %v, want %v", again.FailedAt, first.FailedAt)
		}
	})
}

// M3: after a server was deleted by hand and its token revoked, a token of the
// same team replaces it, and the next delete's 404 confirms the server gone.
func TestTheSameTeamsTokenFinishesACleanupAfterAManualDelete(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		a := onlyAsset(t, m)
		edit, notes, err := m.Removal(t.Context(), a.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		delete(fake.droplets, 501)
		fake.revoked = doToken
		fake.mu.Unlock()
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "DigitalOcean", Notes: notes}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), remove.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatalf("a delete with a revoked token = %v", err)
		}
		if left := onlyAsset(t, m); left.State != stateCleanup {
			t.Fatalf("receipt = %+v", left)
		}
		replace, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken + "-rotated"}, byAdmin)
		if err != nil {
			t.Fatalf("replacing the token with the same team's: %v", err)
		}
		if err := m.Engine.Apply(t.Context(), replace.Change); err != nil {
			t.Fatal(err)
		}
		retry, err := m.PlanDeleteServer(t.Context(), "web-4", byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), retry.Change); err != nil {
			t.Fatalf("the delete after the server was gone: %v", err)
		}
		if assets, _ := m.assetsAt(t.Context(), DigitalOcean); len(assets) != 0 {
			t.Fatalf("receipts after DigitalOcean confirmed it gone: %+v", assets)
		}
	})
}

// M4: a server's price is the one its own creating change recorded, not that
// of an earlier server of the same name.
func TestAServersPriceIsItsOwnCreationsNotAnEarlierNamesakes(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		a := onlyAsset(t, m)
		edit, notes, err := m.Removal(t.Context(), a.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "DigitalOcean", Notes: notes}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.bigSize = true
		fake.mu.Unlock()
		again, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Provider: DigitalOcean, Name: "web-4", ServerType: "s-2vcpu-4gb"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), again.Change); err != nil {
			t.Fatal(err)
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if s := review.GetServers(); len(s) != 1 || s[0].GetMonthly() != "USD 36" || s[0].GetHourly() != "USD 0.05357" {
			t.Fatalf("the second web-4 = %v", s)
		}
	})
}

// M5: after a control-plane restore, recovered deletions wait until an admin
// resumes the restored plane's provider work, and the review says so.
func TestARestoreHoldsRecoveredDeletionsUntilResumed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		a := lostCreate(t, m)
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID, DeleteIds: []string{"501"}}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.failure = "delete-refused"
		fake.mu.Unlock()
		if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		// As a staged restore leaves the store (store.HoldDNSInSnapshot).
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutSetting(t.Context(), "dns_guarded_held", []byte("1"))
		}); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		fake.failure = ""
		fake.mu.Unlock()
		before := len(fake.saw("DELETE"))
		m.reconcile(t.Context(), time.Now())
		if after := len(fake.saw("DELETE")); after != before {
			t.Fatal("a restored plane retried a deletion before it was resumed")
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if u := review.GetUnresolved(); len(u) != 1 || !strings.Contains(u[0].GetFailure(), "paused after the restore") {
			t.Fatalf("review = %v", u)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error { return tx.ResumeDNSWork(t.Context()) }); err != nil {
			t.Fatal(err)
		}
		m.reconcile(t.Context(), time.Now())
		if deletes := fake.saw("DELETE"); !slices.Contains(deletes[before:], "DELETE /v2/droplets/501") {
			t.Fatalf("after resuming, deletes = %v", deletes)
		}
		if closed := onlyAsset(t, m); closed.State != stateClosed {
			t.Fatalf("receipt = %+v", closed)
		}
	})
}

// L1: a Retry-After is honored in full, and a create it would push past its
// deadline isn't sent late: it stays unknown, not refused.
func TestRetryAfterIsHonoredInFullWithinTheDeadline(t *testing.T) {
	t.Parallel()
	if got := retryAfter(http.Header{"Retry-After": {"120"}}, time.Second); got != 120*time.Second {
		t.Fatalf("Retry-After 120 = %v", got)
	}
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	d := newDigitalOcean(doToken, srv.URL+"/v2", &doBudget{})
	d.client.Transport, d.interval = srv.Client().Transport, time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := time.Now()
	_, _, err := d.CreateServer(ctx, ServerSpec{Name: "web-9", Owner: "dw-9"})
	if err == nil || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "past this plan's deadline") {
		t.Fatalf("a create told to wait past its deadline = %v", err)
	}
	if posts != 1 || time.Since(started) > 2*time.Second {
		t.Fatalf("it sent %d creates over %v", posts, time.Since(started))
	}
}
