// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// ExpiryCheckEvery is how often the background worker checks for expired previews.
const ExpiryCheckEvery = time.Minute

// RunExpiry runs periodic preview state sync and TTL expiry until ctx is cancelled.
func (h *Handler) RunExpiry(ctx context.Context) {
	t := time.NewTicker(ExpiryCheckEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := h.ExpireOnce(ctx); err != nil && ctx.Err() == nil {
				h.logger.WarnContext(ctx, "preview expiry pass failed", slog.String("error", err.Error()))
			}
		}
	}
}

// ExpireOnce syncs active preview states, strips any owed shared values after
// source protection, and tears down any preview whose TTL has elapsed
// (ADR 0139, section 1, 2 & 7).
func (h *Handler) ExpireOnce(ctx context.Context) error {
	h.releaseStaleSlots(ctx)
	var all []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		all, err = tx.ListPreviews(ctx, store.PreviewFilter{IncludeClosed: false})
		return err
	}); err != nil {
		return err
	}
	for i := range all {
		_ = h.syncState(ctx, all[i])
	}
	h.reconcileSharedValueStrips(ctx)
	h.retryPendingCredentialRevocations(ctx)

	now := h.now()
	var expired []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		expired, err = tx.ListExpiredPreviews(ctx, now)
		return err
	}); err != nil {
		return err
	}
	for i := range expired {
		h.expireOne(ctx, expired[i])
	}
	return nil
}

func (h *Handler) expireOne(ctx context.Context, p store.Preview) {
	unlock := h.lockLane(previewLaneKey(p.SourceEnvironmentID, p.PullRequest, p.ID))
	defer unlock()
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		fresh, gerr := tx.GetPreview(ctx, p.ID)
		if gerr == nil {
			p = fresh
		}
		return gerr
	}); err != nil {
		return
	}
	if store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing || p.State == store.PreviewTeardownBlocked {
		return
	}
	origState, origChangeID := p.State, p.ChangeID
	// If the environment doesn't exist (its open change was never applied),
	// discard the pending change and write the expired tombstone directly (M1).
	var envLive bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, p.EnvironmentID)
		envLive = err == nil && r.Spec != nil
		return nil
	})
	now := h.now()
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	if !envLive {
		if p.ChangeID != "" {
			if derr := h.engine.Discard(ctx, p.ChangeID, sys); derr != nil {
				h.logger.DebugContext(ctx, "discarding pending preview open change on expiry",
					slog.String("preview", p.ID), slog.String("change", p.ChangeID), slog.String("error", derr.Error()))
			}
		}
		p.State = store.PreviewExpired
		p.CloseReason = "expired"
		p.ClosedAt = &now
		p.WaitingReason = ""
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var err error
			updated, err = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			if err != nil || !updated {
				return err
			}
			return h.recordEvent(ctx, tx, ActionExpired, p, "expired", sys)
		})
		if updated {
			if p.PullRequest > 0 {
				h.syncPreviewComment(ctx, p)
			}
			go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
		}
		return
	}

	plan, err := h.engine.PlanPreviewTeardown(ctx, revision.PreviewTeardownRequest{
		PreviewEnvID: p.EnvironmentID,
		Generation:   p.Generation,
		Reason:       "expired",
		By:           sys,
	})
	if err != nil {
		h.logger.WarnContext(ctx, "could not plan expiry teardown for preview",
			slog.String("preview", p.ID), slog.String("error", err.Error()))
		return
	}

	// Only a teardown verified against provenance with no remaining destructive or
	// person-gated reasons applies automatically as the system (ADR 0139, section 2).
	if !plan.PreviewTeardown || plan.Destructive() || plan.HostAccess() || h.engine.TouchesAccess(plan) {
		p.State = store.PreviewTeardownBlocked
		p.ChangeID = plan.Change
		p.CloseReason = "expired"
		if plan.PreviewTeardownInfo != nil && plan.PreviewTeardownInfo.BlockedReason != "" {
			p.WaitingReason = plan.PreviewTeardownInfo.BlockedReason
		} else {
			p.WaitingReason = "automatic teardown paused because the plan needs a person. Review and apply the teardown change to finish closing this preview"
		}
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			return uerr
		})
		if !updated {
			_ = h.engine.Discard(ctx, plan.Change, sys)
		}
		return
	}

	p.State = store.PreviewClosing
	p.CloseReason = "expired"
	p.ChangeID = plan.Change
	p.WaitingReason = ""
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
		return uerr
	}); err != nil || !updated {
		_ = h.engine.Discard(ctx, plan.Change, sys)
		return
	}

	if err := h.engine.ApplyBy(ctx, plan.Change, sys); err != nil {
		if errors.Is(err, revision.ErrPreviewTeardownBlocked) {
			p.State = store.PreviewTeardownBlocked
			p.WaitingReason = err.Error()
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, uerr := tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
				return uerr
			})
		}
		h.logger.WarnContext(ctx, "automatic expiry teardown did not finish",
			slog.String("preview", p.ID), slog.String("change", plan.Change), slog.String("error", err.Error()))
		return
	}

	doneAt := h.now()
	p.State = store.PreviewExpired
	p.CloseReason = "expired"
	p.ClosedAt = &doneAt
	p.WaitingReason = ""
	var doneUpdated bool
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		doneUpdated, err = tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
		if err != nil || !doneUpdated {
			return err
		}
		return h.recordEvent(ctx, tx, ActionExpired, p, "expired", sys)
	})
	if doneUpdated {
		if p.PullRequest > 0 {
			h.syncPreviewComment(ctx, p)
		}
		go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
	}
}
