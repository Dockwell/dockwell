// SPDX-License-Identifier: AGPL-3.0-only

package previews_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/store"
)

// Deferred Low #1 + #3:
// Concurrent OpenPreview calls racing against max_previews must be atomic so
// at most max_previews previews are created, losers fail cleanly with
// preview_limit_reached, and every loser discards its planned open change so
// no orphaned open change is left behind.
func TestDeferredLow1And3ConcurrentOpensAtomicAndDiscardOrphanedChanges(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	enableStagingPreviewPolicy(t, fx, 2, 7)

	const workers = 6
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var succeeded []string
	var failedLimit int
	var otherErrs []error

	for i := range workers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			res, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
				Project:     "shop",
				Environment: "staging",
				Branch:      fmt.Sprintf("feature/race-%d", n),
			}))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if connect.CodeOf(err) == connect.CodeFailedPrecondition && strings.Contains(err.Error(), "limit") {
					failedLimit++
				} else {
					otherErrs = append(otherErrs, err)
				}
				return
			}
			succeeded = append(succeeded, res.Msg.GetPreview().GetId())
		}(i)
	}
	close(start)
	wg.Wait()

	if len(otherErrs) > 0 {
		t.Fatalf("unexpected non-limit errors during concurrent opens: %v", otherErrs)
	}
	if len(succeeded) != 2 {
		t.Fatalf("succeeded concurrent opens = %d, want exactly max_previews=2 (failedLimit=%d)", len(succeeded), failedLimit)
	}
	if failedLimit != workers-2 {
		t.Fatalf("failedLimit = %d, want %d", failedLimit, workers-2)
	}

	// Verify no orphaned ChangePlanned open changes remain for the rejected branches.
	var plannedOrphans []string
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		previewsList, err := tx.ListPreviews(ctx, store.PreviewFilter{IncludeClosed: true})
		if err != nil {
			return err
		}
		if len(previewsList) != 2 {
			t.Errorf("stored previews = %d, want 2", len(previewsList))
		}
		knownChanges := map[string]bool{}
		for _, p := range previewsList {
			knownChanges[p.ChangeID] = true
		}
		changesList, err := tx.ListChanges(ctx, store.ChangePage{}, 100)
		if err != nil {
			return err
		}
		for _, ch := range changesList {
			if ch.State == store.ChangePlanned && strings.HasPrefix(ch.Summary, "Open preview ") && !knownChanges[ch.ID] {
				plannedOrphans = append(plannedOrphans, ch.ID)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(plannedOrphans) > 0 {
		t.Fatalf("orphaned planned open changes were not discarded: %v", plannedOrphans)
	}
}

// Deferred Low #4:
// Calling ClosePreview twice while the preview is already closing or
// teardown_blocked returns the existing teardown change instead of planning a
// second teardown change and leaving the first one pending.
func TestDeferredLow4DoubleCloseReturnsExistingTeardown(t *testing.T) {
	ctx := t.Context()
	fx := setupControlPreviews(t)
	enableStagingPreviewPolicy(t, fx, 2, 7)

	openRes, err := fx.h.OpenPreview(ctx, connect.NewRequest(&dockwellv1.OpenPreviewRequest{
		Project:     "shop",
		Environment: "staging",
		Branch:      "feature/double-close",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.eng.Apply(ctx, openRes.Msg.GetChange().GetId()); err != nil {
		t.Fatal(err)
	}
	if err := fx.h.ExpireOnce(ctx); err != nil {
		t.Fatal(err)
	}

	id := openRes.Msg.GetPreview().GetId()
	firstClose, err := fx.h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{Id: id}))
	if err != nil {
		t.Fatalf("first ClosePreview: %v", err)
	}
	teardownID := firstClose.Msg.GetChange().GetId()
	if teardownID == "" {
		t.Fatal("first ClosePreview returned empty teardown change ID")
	}

	// Second close while closing must return the exact same teardown change ID.
	secondClose, err := fx.h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{Id: id}))
	if err != nil {
		t.Fatalf("second ClosePreview while closing: %v", err)
	}
	if got := secondClose.Msg.GetChange().GetId(); got != teardownID {
		t.Fatalf("second ClosePreview change ID = %q, want existing %q", got, teardownID)
	}

	// Also verify teardown_blocked returns the same existing teardown change.
	if err := fx.db.Update(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetPreview(ctx, id)
		if err != nil {
			return err
		}
		rec.State = store.PreviewTeardownBlocked
		return tx.UpdatePreview(ctx, rec)
	}); err != nil {
		t.Fatal(err)
	}
	thirdClose, err := fx.h.ClosePreview(ctx, connect.NewRequest(&dockwellv1.ClosePreviewRequest{Id: id}))
	if err != nil {
		t.Fatalf("third ClosePreview while teardown_blocked: %v", err)
	}
	if got := thirdClose.Msg.GetChange().GetId(); got != teardownID {
		t.Fatalf("third ClosePreview change ID = %q, want existing %q", got, teardownID)
	}

	// Only one Close preview change should exist in the store.
	var closeCount int
	if err := fx.db.View(ctx, func(tx *store.Tx) error {
		list, err := tx.ListChanges(ctx, store.ChangePage{}, 100)
		if err != nil {
			return err
		}
		for _, ch := range list {
			if strings.HasPrefix(ch.Summary, "Close preview ") {
				closeCount++
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if closeCount != 1 {
		t.Fatalf("planned Close preview changes = %d, want 1", closeCount)
	}
}
