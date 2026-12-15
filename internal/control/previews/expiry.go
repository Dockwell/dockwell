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

// ExpireOnce syncs active preview states and tears down any preview whose TTL
// has elapsed (ADR 0139, section 1 & 2).
func (h *Handler) ExpireOnce(ctx context.Context) error {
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
	// If the environment doesn't exist (e.g. preview waited on slot/collision and expired),
	// write the tombstone directly.
	var envLive bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, p.EnvironmentID)
		envLive = err == nil && r.Spec != nil
		return nil
	})
	now := h.now()
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	if !envLive {
		p.State = store.PreviewExpired
		p.CloseReason = "expired"
		p.ClosedAt = &now
		p.WaitingReason = ""
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.UpdatePreview(ctx, p); err != nil {
				return err
			}
			return h.recordEvent(ctx, tx, ActionExpired, p, "expired", sys)
		})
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
		p.State = store.PreviewWaiting
		p.ChangeID = plan.Change
		p.CloseReason = "expired"
		if plan.PreviewTeardownInfo != nil && plan.PreviewTeardownInfo.BlockedReason != "" {
			p.WaitingReason = plan.PreviewTeardownInfo.BlockedReason
		} else {
			p.WaitingReason = "automatic teardown paused because the plan needs a person to review"
		}
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpdatePreview(ctx, p)
		})
		return
	}

	p.State = store.PreviewClosing
	p.CloseReason = "expired"
	p.ChangeID = plan.Change
	p.WaitingReason = ""
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		return tx.UpdatePreview(ctx, p)
	})

	if err := h.engine.ApplyBy(ctx, plan.Change, sys); err != nil {
		if errors.Is(err, revision.ErrPreviewTeardownBlocked) {
			p.State = store.PreviewWaiting
			p.WaitingReason = err.Error()
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				return tx.UpdatePreview(ctx, p)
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
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.UpdatePreview(ctx, p); err != nil {
			return err
		}
		return h.recordEvent(ctx, tx, ActionExpired, p, "expired", sys)
	})
}
