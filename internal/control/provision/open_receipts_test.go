// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The rule these tests hold (ADR 0146, the review's highs): a Droplet that may
// be billed stays in the admin's view until DigitalOcean confirms it gone, or
// the admin keeps it with its billing said.

func lostCreate(t *testing.T, m *Manager) store.CloudAsset {
	t.Helper()
	if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); !errors.Is(err, revision.ErrCloudCleanup) {
		t.Fatalf("a lost answer = %v", err)
	}
	return onlyAsset(t, m)
}

// H1: DigitalOcean can't be disconnected while a create runs there: the change
// holds the DigitalOcean connection until it's done, and a disconnect is
// refused while any receipt is open.
func TestADisconnectWaitsForTheCreateAndEveryOpenReceipt(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		disconnect, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, Disconnect: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		fake.mu.Lock()
		fake.hold = hold
		fake.mu.Unlock()
		plan := planDroplet(t, m)
		done := make(chan error, 1)
		go func() { done <- m.Engine.Apply(context.WithoutCancel(t.Context()), plan.Change) }()
		deadline := time.Now().Add(10 * time.Second)
		for len(fake.saw("POST /v2/droplets")) == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if err := m.Engine.Apply(t.Context(), disconnect.Change); err == nil {
			t.Error("DigitalOcean was disconnected while a create ran there")
		}
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, Disconnect: true}, byAdmin); err == nil ||
			!strings.Contains(err.Error(), "web-4 at DigitalOcean is still open") {
			t.Errorf("a disconnect planned mid-create = %v", err)
		}
		close(hold)
		if err := <-done; err != nil {
			t.Fatalf("the create, once the disconnect was refused: %v", err)
		}
		if a := onlyAsset(t, m); a.State != stateReady || a.Account != "team-1" {
			t.Fatalf("receipt = %+v", a)
		}
		// A receipt that's only ready doesn't hold the connection.
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, Disconnect: true}, byAdmin); err != nil {
			t.Errorf("a disconnect with only a server in the fleet: %v", err)
		}
	})
}

// H2: a resolution whose delete DigitalOcean refuses keeps the receipt open,
// with the server it still deletes, why, and the alert, until DigitalOcean
// confirms it gone; Dockwell tries again and closes it then.
func TestARefusedResolutionDeleteStaysInReviewUntilConfirmed(t *testing.T) {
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
		err = m.Engine.Apply(t.Context(), resolve.Change)
		if !errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "didn't confirm deleting DigitalOcean server 501, so it may still be billed") {
			t.Fatalf("a refused delete = %v", err)
		}
		left := onlyAsset(t, m)
		if left.State != stateDeleting || left.PendingDelete != "501" || left.FailedAt.IsZero() {
			t.Fatalf("receipt after a refused delete = %+v", left)
		}
		assertTicket(t, m, a.TokenID, true)
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if u := review.GetUnresolved(); len(u) != 1 || !slices.Equal(u[0].GetDeleting(), []string{"501"}) ||
			!strings.Contains(u[0].GetFailure(), "may still be billed") {
			t.Fatalf("review = %v", u)
		}
		summary, err := m.Accounts(t.Context())
		if err != nil || summary.GetProviders()[1].GetNeedsReview() != 1 {
			t.Fatalf("summary = %v, %v", summary, err)
		}
		fake.mu.Lock()
		fake.failure = ""
		fake.mu.Unlock()
		m.reconcile(t.Context(), time.Now())
		if a := onlyAsset(t, m); a.State != stateClosed || a.PendingDelete != "" || !a.FailedAt.IsZero() {
			t.Fatalf("after DigitalOcean deleted it: %+v", a)
		}
		if deletes := fake.saw("DELETE"); len(deletes) != 2 || deletes[1] != "DELETE /v2/droplets/501" {
			t.Fatalf("deletes = %v", deletes)
		}
	})
}

// H3: closing a lost create that no server has turned up for says a server may
// still appear and be billed; one that does, within the day, reopens review.
func TestClosingWithNothingFoundWarnsAndALateServerReopensIt(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		fake.mu.Lock()
		fake.hide = 1 << 20
		fake.mu.Unlock()
		a := lostCreate(t, m)
		m.reconcile(t.Context(), time.Now())
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if notes := notesOf(closing); !strings.Contains(notes, "No server with web-4's tag has turned up, but one may still appear at DigitalOcean and be billed.") ||
			!strings.Contains(notes, "reopens this if one does") {
			t.Fatalf("closing notes = %s", notes)
		}
		if steps := closing.Steps(); len(steps) != 1 || steps[0].Provider.Action != resource.ProviderResolveCreate || steps[0].Destroys {
			t.Fatalf("a close-only resolution's steps = %+v", steps)
		}
		if err := m.Engine.Apply(t.Context(), closing.Change); err != nil {
			t.Fatal(err)
		}
		if a := onlyAsset(t, m); a.State != stateClosed {
			t.Fatalf("closed = %+v", a)
		}
		fake.mu.Lock()
		fake.hide = 0
		fake.mu.Unlock()
		m.reconcile(t.Context(), time.Now())
		if a := onlyAsset(t, m); a.State != stateUnsure || a.Configured != "501" {
			t.Fatalf("a server that turned up after closing = %+v", a)
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil || len(review.GetUnresolved()) != 1 {
			t.Fatalf("review = %v, %v", review, err)
		}
	})
}

// H4: a server removed from the fleet and kept at DigitalOcean says, in its
// plan, that it's billed there, and stays in view with what it costs.
func TestAServerKeptAtDigitalOceanStaysInViewWithItsCost(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := doFixture(t, backend, "")
		connectDO(t, m)
		if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		a := onlyAsset(t, m)
		kept := m.KeptNotes(t.Context(), a.ServerID)
		if len(kept) != 1 || !strings.Contains(kept[0].Message, "web-4 stays at DigitalOcean and is billed there, USD 0.02679 an hour, until you delete it.") {
			t.Fatalf("kept notes = %+v", kept)
		}
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, Notes: kept}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if notes := notesOf(remove); !strings.Contains(notes, "billed there") {
			t.Fatalf("removal notes = %s", notes)
		}
		if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
			t.Fatal(err)
		}
		summary, err := m.Accounts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if do := summary.GetProviders()[1]; do.GetKept() != 1 || do.GetServers() != 1 || do.GetNeedsReview() != 0 {
			t.Fatalf("summary = %v", do)
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if s := review.GetServers(); len(s) != 1 || !s[0].GetKept() || s[0].GetHourly() != "USD 0.02679" {
			t.Fatalf("review servers = %v", s)
		}
	})
}

// M5: receipts keep the account they were made in, so a token of another team
// is refused for as long as one is open, even after a disconnect.
func TestReceiptsKeepTheirAccountAcrossADisconnect(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := doFixture(t, backend, "")
		connectDO(t, m)
		if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		disconnect, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, Disconnect: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), disconnect.Change); err != nil {
			t.Fatal(err)
		}
		_, err = m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken + "-other"}, byAdmin)
		if err == nil || !strings.Contains(err.Error(), "another DigitalOcean account than the one web-4 was made in") {
			t.Fatalf("reconnecting with another team = %v", err)
		}
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken}, byAdmin); err != nil {
			t.Fatalf("reconnecting the same team: %v", err)
		}
	})
}

// M6: a search that read a create before it was resolved can't write it back
// unsure: it writes only while the receipt is as it read it.
func TestASearchAcrossAResolutionLeavesItClosed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		a := lostCreate(t, m)
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		fake.mu.Lock()
		fake.searchHold = hold
		fake.mu.Unlock()
		searched := make(chan struct{})
		go func() {
			m.reconcile(context.WithoutCancel(t.Context()), time.Now())
			close(searched)
		}()
		deadline := time.Now().Add(10 * time.Second)
		for len(fake.saw("GET /v2/droplets?tag_name=dockwell-owner")) < 2 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		fake.mu.Lock()
		fake.searchHold = nil
		fake.mu.Unlock()
		if err := m.Engine.Apply(t.Context(), closing.Change); err != nil {
			t.Fatal(err)
		}
		close(hold)
		<-searched
		if a := onlyAsset(t, m); a.State != stateClosed {
			t.Fatalf("a search that ran across the resolution wrote %+v", a)
		}
	})
}

// M7: a server left behind keeps its prices after it leaves the fleet, read
// from the revision that made it, and its alert counts from the failure.
func TestALeftBehindServerKeepsItsPricesAndFailureTime(t *testing.T) {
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
		fake.failure = "delete-refused"
		fake.mu.Unlock()
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "DigitalOcean", Notes: notes}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		before := time.Now().Add(-time.Second)
		if err := m.Engine.Apply(t.Context(), remove.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatalf("a refused delete = %v", err)
		}
		left := onlyAsset(t, m)
		if left.State != stateCleanup || left.FailedAt.Before(before) {
			t.Fatalf("receipt = %+v", left)
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if s := review.GetServers(); len(s) != 1 || s[0].GetHourly() != "USD 0.02679" || s[0].GetMonthly() != "USD 18" || !s[0].GetCleanupNeeded() {
			t.Fatalf("a server left behind = %v", s)
		}
	})
}

// M8: only the refusals DigitalOcean documents for a create made nothing; a
// create's 429 waits its Retry-After; and a delete is done only at 204 or 404.
func TestCreateAndDeleteTakeOnlyDocumentedAnswers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		p := m.serversFor(DigitalOcean, doToken)
		for _, c := range []struct {
			status  int
			refused bool
		}{{400, false}, {409, false}, {422, true}, {404, true}, {403, true}, {500, false}} {
			fake.mu.Lock()
			fake.createStatus = c.status
			fake.mu.Unlock()
			_, _, err := p.CreateServer(t.Context(), ServerSpec{Name: "web-9", Owner: "dw-9"})
			if err == nil || errors.Is(err, ErrRefused) != c.refused {
				t.Errorf("a create answered %d = %v, refused %t", c.status, err, errors.Is(err, ErrRefused))
			}
		}
		fake.mu.Lock()
		fake.createStatus, fake.limitOnce = 0, true
		fake.mu.Unlock()
		started := time.Now()
		// The second answer doesn't matter here: only that the create waited and went again.
		_, _, _ = p.CreateServer(t.Context(), ServerSpec{Name: "web-9", Owner: "dw-9"})
		if waited := time.Since(started); waited < time.Second || len(fake.saw("POST")) != 8 {
			t.Errorf("a create's 429 with Retry-After 1 waited %v, with %d creates sent in all", waited, len(fake.saw("POST")))
		}
		// These creates carry no ticket, which the fake records as a fault of its own.
		fake.mu.Lock()
		fake.err = nil
		fake.mu.Unlock()
		stranger := fake.stranger("dockwell-owner:dw-9")
		for _, status := range []int{http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusOK} {
			fake.mu.Lock()
			fake.deleteStatus = status
			fake.mu.Unlock()
			if _, err := p.DeleteServer(t.Context(), itoa(stranger)); err == nil {
				t.Errorf("a delete answered %d counted as done", status)
			}
		}
		fake.mu.Lock()
		fake.deleteStatus = 0
		fake.mu.Unlock()
		if _, err := p.DeleteServer(t.Context(), itoa(stranger)); err != nil {
			t.Errorf("a delete answered 204: %v", err)
		}
		if _, err := p.DeleteServer(t.Context(), itoa(stranger)); !errors.Is(err, ErrMissing) {
			t.Errorf("a delete of one already gone = %v", err)
		}
	})
}

func itoa(n int64) string { return providerID(n) }

// M9: the monthly cap is promised only for a size whose monthly price is its
// hourly over the cap's hours.
func TestTheMonthlyCapIsPromisedOnlyForCappedSizes(t *testing.T) {
	t.Parallel()
	if line := costLine(DigitalOcean, "web-4", Price{Hourly: "0.02679", Monthly: "18", Currency: "USD"}); !strings.Contains(line, "at most $18 a month") {
		t.Errorf("a capped size: %s", line)
	}
	line := costLine(DigitalOcean, "web-4", Price{Hourly: "0.5", Monthly: "100", Currency: "USD"})
	if strings.Contains(line, "at most") || !strings.Contains(line, "$0.5 an hour, and lists $100 a month") {
		t.Errorf("an uncapped size: %s", line)
	}
}

// L10: removing a DigitalOcean server says DigitalOcean, not Hetzner.
func TestRemovalWordsNameTheServersProvider(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := doFixture(t, backend, "")
		connectDO(t, m)
		if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		a := onlyAsset(t, m)
		if at := m.ProviderAt(t.Context(), a.ServerID); at != "DigitalOcean" {
			t.Fatalf("ProviderAt = %q", at)
		}
		edit, notes, err := m.Removal(t.Context(), a.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "DigitalOcean", Notes: notes}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if said := notesOf(remove) + " " + strings.Join(stepWords(remove), " "); strings.Contains(said, "Hetzner") || !strings.Contains(said, "at DigitalOcean") {
			t.Fatalf("a DigitalOcean removal says: %s", said)
		}
	})
}

func stepWords(plan *revision.Plan) []string {
	var out []string
	steps := plan.Steps()
	for i := range steps {
		if p := steps[i].Provider; p != nil {
			out = append(out, p.To)
		}
	}
	return out
}
