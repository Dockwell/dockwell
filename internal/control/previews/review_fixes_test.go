// SPDX-License-Identifier: AGPL-3.0-only

package previews_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/cistatus"
	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/control/github/ghtest"
	"github.com/dockwell/dockwell/internal/control/gitproviders"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (pf *prFixture) latestPR(t *testing.T, prNum uint32) store.Preview {
	t.Helper()
	var got store.Preview
	if err := pf.db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		got, err = tx.LatestPreviewForPR(t.Context(), pf.staging, prNum)
		return err
	}); err != nil {
		t.Fatalf("LatestPreviewForPR(%d): %v", prNum, err)
	}
	return got
}

// M1: Opening a PR preview manually while generation 1 is still active is
// refused with "Close #<n> first", and merging the PR closes generation 1.
func TestM1ManualOpenWhileGenerationLiveRefusedAndMergeClosesGen1(t *testing.T) {
	fx := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")

	commitA := strings.Repeat("a", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 81, Title: "Manual open guard", State: "open",
		Branch: "feat/m1", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
	})
	fx.enqueueAndReconcile(t, 81, "opened")
	gen1 := fx.latestPR(t, 81)
	if _, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: gen1.ID, Commit: commitA, Capabilities: []string{"deploy"},
	})); err != nil {
		t.Fatalf("ApprovePreview gen 1: %v", err)
	}
	fx.eng.Wait()
	gen1 = fx.waitPreviewState(t, gen1.ID, store.PreviewActive)

	// Manual OpenPreview while gen 1 is active MUST be refused with "Close #81 first".
	_, err := fx.h.OpenPreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project: "shop", Environment: "staging", PullRequest: 81,
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "Close #81 first") {
		t.Fatalf("OpenPreview while gen1 active = %v, want FailedPrecondition mentioning Close #81 first", err)
	}

	// Merge the PR -> generation 1 is torn down to closed (never orphaned).
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 81, Title: "Manual open guard", State: "closed", Merged: true,
		Branch: "feat/m1", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
	})
	fx.enqueueAndReconcile(t, 81, "closed")
	fx.eng.Wait()
	gen1After := fx.latestPR(t, 81)
	if gen1After.ID != gen1.ID || (gen1After.State != store.PreviewClosed && gen1After.State != store.PreviewClosing) {
		t.Fatalf("gen1 after merge = (%s, %s), want closing/closed", gen1After.ID, gen1After.State)
	}
}

// M2: A stand-in GitHub server blocks ListPullRequestFiles while a person
// closes the preview; after unblocking, the closed tombstone stays intact and
// is never overwritten back to waiting.
func TestM2TombstoneHoldsAgainstConcurrentReconcileDuringListFiles(t *testing.T) {
	fx := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	ctx := t.Context()

	commitA := strings.Repeat("b", 40)
	commitB := strings.Repeat("c", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 82, Title: "Race close vs reconcile", State: "open",
		Branch: "feat/m2", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
		Files: []string{"main.go"},
	})
	fx.enqueueAndReconcile(t, 82, "opened")
	p := fx.latestPR(t, 82)
	if p.State != store.PreviewWaiting {
		t.Fatalf("initial state = %s, want waiting", p.State)
	}

	// Wrap the stand-in GitHub server so /pulls/82/files blocks on a barrier.
	inFiles := make(chan struct{})
	releaseFiles := make(chan struct{})
	var blockOnce sync.Once
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/pulls/82/files") {
			blockOnce.Do(func() {
				close(inFiles)
				<-releaseFiles
			})
		}
		fx.gh.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	proxiedApp := &github.App{
		ID:     fx.app.ID,
		Base:   proxy.URL,
		Client: proxy.Client(),
		Key:    fx.app.Key,
	}
	fx.resolver.mu.Lock()
	fx.resolver.target = &gitproviders.PreviewRepoTarget{
		AppID:          fx.resolver.target.AppID,
		InstallationID: fx.resolver.target.InstallationID,
		RepositoryID:   fx.resolver.target.RepositoryID,
		FullName:       fx.resolver.target.FullName,
		WebURL:         fx.resolver.target.WebURL,
		App:            proxiedApp,
	}
	fx.resolver.mu.Unlock()

	// Update PR to commitB and start reconciliation in the background; it will
	// pause inside ListPullRequestFiles.
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 82, Title: "Race close vs reconcile", State: "open",
		Branch: "feat/m2", HeadSHA: commitB, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
		Files: []string{"main.go", "util.go"},
	})
	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		fx.enqueueAndReconcile(t, 82, "synchronize")
	}()

	select {
	case <-inFiles:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ListPullRequestFiles to start")
	}

	// While reconciliation is blocked in ListPullRequestFiles, close the preview
	// (leaving a closed tombstone at commitA — wait: first set commitB on the
	// preview? Even with commitA vs commitB, closing MUST NOT overwrite p.ID's
	// closed tombstone back to waiting!).
	if _, err := fx.h.ClosePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{
		Id: p.ID, Project: "shop",
	})); err != nil {
		t.Fatalf("ClosePreview while ListPullRequestFiles blocked: %v", err)
	}
	close(releaseFiles)
	<-reconcileDone

	// The closed row p.ID MUST stay closed (never overwritten back to waiting).
	var got store.Preview
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		var err error
		got, err = tx.GetPreview(ctx, p.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got.State != store.PreviewClosed {
		t.Fatalf("tombstone %s state = %s, want closed (reconciliation overwrote tombstone!)", got.ID, got.State)
	}
}

// M3: N concurrent approvals at max-1 leave at most max previews active/deploying
// and the rest waiting with limit_reached; closing one active preview
// automatically deploys the oldest waiting limit_reached preview.
func TestM3ConcurrentApprovalsRespectMaxPreviewsAndPromoteOldestOnClose(t *testing.T) {
	fx := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	ctx := t.Context()

	// Lower max_previews to 2 on staging.
	polRes, err := fx.h.PlanPreviewPolicy(fx.ownerCtx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id: "staging", Project: "shop", Enabled: true, Server: "srv_1", Zone: "preview.example.com",
		DnsProvider: "cf", MaxPreviews: 2, TtlDays: 7, Repository: "acme/web",
		Selection: resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL,
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy(max=2): %v", err)
	}
	if err := fx.eng.Apply(fx.ownerCtx, polRes.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply max=2: %v", err)
	}

	commit := func(ch string) string { return strings.Repeat(ch, 40) }
	// Fill 1 of 2 slots (max - 1 = 1) with PR #90.
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 90, Title: "Slot 1", State: "open",
		Branch: "feat/s1", HeadSHA: commit("1"), HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
	})
	fx.enqueueAndReconcile(t, 90, "opened")
	p90 := fx.latestPR(t, 90)
	if _, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: p90.ID, Commit: commit("1"), Capabilities: []string{"deploy"},
	})); err != nil {
		t.Fatalf("approve PR 90: %v", err)
	}
	fx.eng.Wait()

	// Create 3 waiting PRs (#91, #92, #93) at distinct created_at timestamps.
	prs := []struct {
		num uint32
		sha string
	}{
		{91, commit("2")},
		{92, commit("3")},
		{93, commit("4")},
	}
	var waitingIDs []string
	for _, pr := range prs {
		fx.gh.SetPullRequest(ghtest.PullRequest{
			Repo: "acme/web", Number: pr.num, Title: "Concurrent PR", State: "open",
			Branch: "feat/c", HeadSHA: pr.sha, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
		})
		fx.enqueueAndReconcile(t, pr.num, "opened")
		waitingIDs = append(waitingIDs, fx.latestPR(t, pr.num).ID)
		time.Sleep(5 * time.Millisecond)
	}

	// Approve all 3 concurrently from a start barrier.
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, len(prs))
	for i, pr := range prs {
		wg.Add(1)
		go func(idx int, id, sha string) {
			defer wg.Done()
			<-start
			_, errs[idx] = fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
				Id: id, Commit: sha, Capabilities: []string{"deploy"},
			}))
		}(i, waitingIDs[i], pr.sha)
	}
	close(start)
	wg.Wait()
	for i, e := range errs {
		if e != nil {
			t.Fatalf("concurrent ApprovePreview #%d failed: %v", i, e)
		}
	}
	fx.eng.Wait()

	// Exactly 2 previews may be active/deploying (PR 90 + 1 winner), and 2 must
	// wait with waiting_reason_code == limit_reached.
	var activeCount int
	var limitWaiting []store.Preview
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		var cerr error
		activeCount, cerr = tx.CountActivePreviews(ctx, fx.projID)
		if cerr != nil {
			return cerr
		}
		limitWaiting, cerr = tx.ListWaitingPreviewsByReason(ctx, fx.projID, revision.PreviewReasonLimitReached)
		return cerr
	}); err != nil {
		t.Fatal(err)
	}
	if activeCount != 2 {
		t.Fatalf("CountActivePreviews after 3 concurrent approvals at max-1 = %d, want 2", activeCount)
	}
	if len(limitWaiting) != 2 {
		t.Fatalf("limit_reached waiting count = %d, want 2", len(limitWaiting))
	}
	oldestWaitingID := limitWaiting[0].ID

	// Close PR #90 -> frees a slot -> oldest limit_reached preview is promoted and deployed automatically!
	closeRes, err := fx.h.ClosePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{
		Id: p90.ID, Project: "shop",
	}))
	if err != nil {
		t.Fatalf("ClosePreview PR 90: %v", err)
	}
	if closeRes.Msg.GetChange().GetId() != "" {
		if err := fx.eng.Apply(fx.ownerCtx, closeRes.Msg.GetChange().GetId()); err != nil {
			t.Fatalf("Apply close PR 90: %v", err)
		}
	}

	// Wait for watchChangeCompletion + promoteWaitingForSlot to promote and deploy oldestWaitingID.
	deadline := time.Now().Add(10 * time.Second)
	var promoted store.Preview
	for time.Now().Before(deadline) {
		fx.eng.Wait()
		_ = fx.db.View(ctx, func(tx *store.Tx) error {
			promoted, _ = tx.GetPreview(ctx, oldestWaitingID)
			return nil
		})
		if promoted.State == store.PreviewActive || promoted.State == store.PreviewDeploying {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if promoted.State != store.PreviewActive && promoted.State != store.PreviewDeploying {
		t.Fatalf("oldest waiting preview %s state = %s (code=%s), want promoted to deploying/active",
			oldestWaitingID, promoted.State, promoted.WaitingReasonCode)
	}
}

// M4: Force-push between approval, planning, and the agent's fetch builds only
// the approved commit while marking the newer head commit as waiting.
func TestForcePushBetweenApprovalPlanningAndAgentFetchBuildsOnlyApprovedCommit(t *testing.T) {
	fx := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	ctx := t.Context()

	commitA := strings.Repeat("5", 40)
	commitB := strings.Repeat("6", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 85, Title: "Force push race", State: "open",
		Branch: "feat/fp", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
	})
	fx.enqueueAndReconcile(t, 85, "opened")
	p := fx.latestPR(t, 85)

	// Force-push PR #85 on GitHub to commitB BEFORE ApprovePreview(commitA)
	// even runs planning (simulating a push in flight after the reviewer clicked
	// Approve for commitA but before the webhook reconciled).
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 85, Title: "Force push race", State: "open",
		Branch: "feat/fp", HeadSHA: commitB, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
	})

	res, err := fx.h.ApprovePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ApprovePreviewRequest{
		Id: p.ID, Commit: commitA, Capabilities: []string{"deploy"},
	}))
	if err != nil {
		t.Fatalf("ApprovePreview(commitA): %v", err)
	}
	fx.eng.Wait()

	// The planned & applied change MUST pin strictly commitA (never commitB).
	got := fx.latestPR(t, 85)
	if got.Commit != commitA {
		t.Fatalf("deployed commit = %s, want strictly approved %s (got change %s)", got.Commit, commitA, res.Msg.GetChange().GetId())
	}

	// Now reconcile the synchronize webhook for commitB -> commitB waits for
	// fresh approval while the running preview stays pinned on commitA.
	fx.enqueueAndReconcile(t, 85, "synchronize")
	got = fx.latestPR(t, 85)
	if got.Commit != commitA || got.HeadCommit != commitB || got.WaitingReasonCode != revision.PreviewReasonNeedsApproval {
		t.Fatalf("after force-push reconcile: commit=%s head=%s code=%s, want commit=%s head=%s code=needs_approval",
			got.Commit, got.HeadCommit, got.WaitingReasonCode, commitA, commitB)
	}
	_ = ctx
}

// L2: Unseen close-and-reopen compares GitHub's closed_at strictly against
// GitHub timestamps (never the control server's local clock).
func TestL2ClockSkewGitHubClosedAtComparesOnlyGitHubTimestamps(t *testing.T) {
	fx := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	commitA := strings.Repeat("7", 40)

	// Put the control server's clock 2 hours BEHIND GitHub's timestamps.
	ghT0 := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	ghClosedBeforeStart := ghT0.Add(-10 * time.Minute)
	ghUpdatedAtStart := ghT0

	// PR was closed earlier (before generation 1 existed) and reopened before
	// Dockwell first saw it: its closed_at == ghClosedBeforeStart.
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 86, Title: "Clock skew PR", State: "open",
		Branch: "feat/clock", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
		ClosedAt: &ghClosedBeforeStart, UpdatedAt: &ghUpdatedAtStart,
	})
	fx.enqueueAndReconcile(t, 86, "opened")
	gen1 := fx.latestPR(t, 86)
	if gen1.Generation != 1 {
		t.Fatalf("initial generation = %d, want 1", gen1.Generation)
	}

	// Reconciling again with the same historical closed_at MUST NOT treat it as
	// closed-and-reopened even though ghClosedBeforeStart > control server now!
	fx.enqueueAndReconcile(t, 86, "periodic")
	stillGen1 := fx.latestPR(t, 86)
	if stillGen1.Generation != 1 || stillGen1.ID != gen1.ID {
		t.Fatalf("historical closed_at caused false reopen under clock skew: got g%d (%s), want g1 (%s)",
			stillGen1.Generation, stillGen1.ID, gen1.ID)
	}

	// Now an unseen close+reopen advances GitHub's closed_at past ghClosedBeforeStart:
	// MUST start generation 2.
	ghClosedAgain := ghT0.Add(5 * time.Minute)
	ghUpdatedAgain := ghT0.Add(6 * time.Minute)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 86, Title: "Clock skew PR", State: "open",
		Branch: "feat/clock", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
		ClosedAt: &ghClosedAgain, UpdatedAt: &ghUpdatedAgain,
	})
	fx.enqueueAndReconcile(t, 86, "periodic")
	gen2 := fx.latestPR(t, 86)
	if gen2.Generation != 2 {
		t.Fatalf("unseen close+reopen did not start generation 2: got g%d", gen2.Generation)
	}
}

// L3: Disabling preview rules on the source environment does not prevent a
// preview's "Preview closed." check run from delivering to GitHub.
func TestL3PreviewCheckRunPostsClosedAfterPolicyDisabled(t *testing.T) {
	fx := setupPRPreviews(t, resourcev1.PreviewSelection_PREVIEW_SELECTION_ALL, "")
	ctx := t.Context()

	commitA := strings.Repeat("8", 40)
	fx.gh.SetPullRequest(ghtest.PullRequest{
		Repo: "acme/web", Number: 87, Title: "Disable before close status", State: "open",
		Branch: "feat/l3", HeadSHA: commitA, HeadRepoID: fx.repoID, BaseRepoID: fx.repoID, Author: "alice",
	})
	fx.enqueueAndReconcile(t, 87, "opened")
	p := fx.latestPR(t, 87)

	// Disable preview rules on staging first.
	disRes, err := fx.h.PlanPreviewPolicy(fx.ownerCtx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id: "staging", Project: "shop", Enabled: false,
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy(disable): %v", err)
	}
	if err := fx.eng.Apply(fx.ownerCtx, disRes.Msg.GetChange().GetId()); err != nil {
		t.Fatalf("Apply disable: %v", err)
	}

	// Close the waiting preview -> enqueues "Preview closed." check run.
	if _, err := fx.h.ClosePreview(fx.ownerCtx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{
		Id: p.ID, Project: "shop",
	})); err != nil {
		t.Fatalf("ClosePreview: %v", err)
	}

	// Deliver pending CI status outbox entries and verify the closed check run
	// actually posted to GitHub (not skipped!).
	targets := &previewStatusTargets{
		target: &cistatus.GitHubTarget{
			App:            fx.app,
			AppID:          "gha_1",
			AppName:        "dockwell-pr",
			InstallationID: 7,
			RepositoryID:   fx.repoID,
			FullName:       "acme/web",
			CredentialRef:  "github_app:gha_1/7",
		},
	}
	worker := cistatus.New(cistatus.Config{DB: fx.db, Targets: targets, Now: func() time.Time { return fx.now.Get() }})
	fx.now.Set(fx.now.Add(5 * time.Second))
	if err := worker.DeliverOnce(ctx); err != nil {
		t.Fatalf("cistatus DeliverOnce: %v", err)
	}

	runs := fx.gh.CheckRuns()
	var sawClosed bool
	for _, r := range runs {
		if r.HeadSHA == commitA && r.Status == "completed" && strings.Contains(r.Summary, "Preview closed") {
			sawClosed = true
		}
	}
	if !sawClosed {
		t.Fatalf("expected 'Preview closed' check run to post after policy disabled; got runs: %+v", runs)
	}
}
