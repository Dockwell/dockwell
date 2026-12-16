// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// SharePreviewValue plans marking or unmarking a source environment's variable,
// secret, or connection as "Shared with previews" (ADR 0139, section 7).
func (h *Handler) SharePreviewValue(ctx context.Context, req *connect.Request[dockwellv1.SharePreviewValueRequest]) (*connect.Response[dockwellv1.SharePreviewValueResponse], error) {
	m := req.Msg
	who := actorFrom(ctx)
	kind, err := sharedValueKindString(m.GetKind())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	name := strings.TrimSpace(m.GetName())
	if name == "" {
		return nil, authapi.Invalid(errors.New("name the variable, secret, or connection to share with previews"))
	}

	var (
		proj   scope.Project
		srcEnv scope.Environment
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		var verr error
		proj, srcEnv, _, verr = resolveSourceEnv(ctx, tx, tree, m.GetProject(), m.GetId())
		return verr
	}); err != nil {
		return nil, mapScopeErr(err)
	}

	plan, info, err := h.engine.PlanPreviewShareValue(ctx, revision.PreviewShareValueRequest{
		ProjectID:           proj.ID,
		SourceEnvironmentID: srcEnv.ID,
		Kind:                kind,
		Name:                name,
		Shared:              m.GetShared(),
		Summary:             m.GetSummary(),
		By:                  who,
	})
	if err != nil {
		return nil, mapEngineErr(err)
	}

	chProto, err := h.changeProto(ctx, plan.Change)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.SharePreviewValueResponse{
		Change:      chProto,
		SharedValue: sharedValueProto(info),
	}), nil
}

// ListPreviewSharedValues returns the active "Shared with previews" marks on a
// source environment (metadata only, never secret values). Enforces the resolved
// source environment's read-secrets role (developer on open, admin on protected).
func (h *Handler) ListPreviewSharedValues(ctx context.Context, req *connect.Request[dockwellv1.ListPreviewSharedValuesRequest]) (*connect.Response[dockwellv1.ListPreviewSharedValuesResponse], error) {
	m := req.Msg
	var (
		proj   scope.Project
		srcEnv scope.Environment
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		var verr error
		proj, srcEnv, _, verr = resolveSourceEnv(ctx, tx, tree, m.GetProject(), m.GetEnvironment())
		return verr
	}); err != nil {
		return nil, mapScopeErr(err)
	}
	// L6: check caller rights against the resolved source environment's protection,
	// not only project-level middleware when environment was omitted.
	if caller, hasCaller := place.CallerFrom(ctx); hasCaller {
		if !callerCanReadSourceValues(caller, proj.ID, srcEnv.Protected) {
			return nil, authapi.ReasonError(connect.CodePermissionDenied,
				errors.New("you do not have permission to read shared values on this environment"),
				authapi.ReasonNeedsRole)
		}
	}

	list, err := h.engine.ListPreviewSharedValues(ctx, srcEnv.ID)
	if err != nil {
		return nil, mapEngineErr(err)
	}
	out := make([]*dockwellv1.PreviewSharedValue, 0, len(list))
	for i := range list {
		out = append(out, sharedValueProto(&list[i]))
	}
	return connect.NewResponse(&dockwellv1.ListPreviewSharedValuesResponse{
		Values: out,
	}), nil
}

// callerCanReadSourceValues reports whether caller holds the role needed to
// read secrets/values in source environment (developer on open, admin on protected).
func callerCanReadSourceValues(caller place.Caller, projectID string, sourceProtected bool) bool {
	need := store.RoleDeveloper
	if sourceProtected {
		need = store.RoleAdmin
	}
	held := place.Holds(caller.Grants, place.Place{Project: projectID, Protected: sourceProtected})
	return store.RoleRank(held) >= store.RoleRank(need)
}

// HandleSourceProtected is the fast-path callback invoked by revision.Engine
// when a source environment transitions from open to protected. Durable
// level-triggered reconciliation (reconcileSharedValueStrips) also runs on
// every ReconcileOnce and ExpireOnce pass so process restarts, busy deploys,
// plan errors, and teardown_blocked previews always converge (H1).
func (h *Handler) HandleSourceProtected(ctx context.Context, sourceEnvID string) {
	if h == nil || h.engine == nil || h.db == nil || sourceEnvID == "" {
		return
	}
	h.reconcileSharedValueStripsForSource(ctx, sourceEnvID)
}

// reconcileSharedValueStrips scans every non-closed preview whose shared values
// must be stripped (either durably marked shared_strip_owed, tracking an
// in-flight/failed strip_change_id, or still holding shared values in its live
// environment while its source environment is protected without applicable
// protected-made marks) and drives each one to completion (H1).
func (h *Handler) reconcileSharedValueStrips(ctx context.Context) {
	h.reconcileSharedValueStripsForSource(ctx, "")
}

func (h *Handler) reconcileSharedValueStripsForSource(ctx context.Context, onlySourceEnvID string) {
	if h == nil || h.engine == nil || h.db == nil {
		return
	}
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	var (
		candidates      []store.Preview
		protectedChecks []store.Preview
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		filter := store.PreviewFilter{
			SourceEnvironmentID: onlySourceEnvID,
			IncludeClosed:       false,
		}
		all, err := tx.ListPreviews(ctx, filter)
		if err != nil {
			return err
		}
		protectedCache := map[string]bool{}
		hasProtectedMarksCache := map[string]bool{}
		for i := range all {
			p := all[i]
			if store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing {
				continue
			}
			if p.SharedStripOwed || p.StripChangeID != "" {
				candidates = append(candidates, p)
				continue
			}
			prot, seen := protectedCache[p.SourceEnvironmentID]
			if !seen {
				if srcRec, serr := tx.GetResourceByID(ctx, p.SourceEnvironmentID); serr == nil && srcRec.Spec != nil {
					prot = scope.ProtectedSpec(srcRec.Name, srcRec.Spec)
				}
				protectedCache[p.SourceEnvironmentID] = prot
			}
			if !prot {
				continue
			}
			hasProtMark, seenMark := hasProtectedMarksCache[p.SourceEnvironmentID]
			if !seenMark {
				if marks, merr := tx.ListPreviewSharedValues(ctx, p.SourceEnvironmentID, false); merr == nil {
					for j := range marks {
						if marks[j].SourceProtected {
							hasProtMark = true
							break
						}
					}
				}
				hasProtectedMarksCache[p.SourceEnvironmentID] = hasProtMark
			}
			if !hasProtMark {
				// H1: check live environment state (not only p.Capabilities) so a
				// preview whose row lost the flag or capability is still found.
				protectedChecks = append(protectedChecks, p)
			}
		}
		return nil
	}); err != nil {
		h.logger.WarnContext(ctx, "could not list previews needing shared values removed",
			slog.String("source", onlySourceEnvID), slog.String("error", err.Error()))
		return
	}
	for i := range protectedChecks {
		p := protectedChecks[i]
		if envLive, holdsShared := h.engine.PreviewHoldsSourceSharedValues(ctx, p.EnvironmentID, p.SourceEnvironmentID); envLive && holdsShared {
			candidates = append(candidates, p)
		}
	}
	for i := range candidates {
		if ctx.Err() != nil {
			return
		}
		p := candidates[i]
		unlock := h.lockLane(previewLaneKey(p.SourceEnvironmentID, p.PullRequest, p.ID))
		h.stripOnePreviewSharedValues(ctx, p.ID, sys)
		unlock()
	}
}

const (
	// The warnings state only the fact; the teardown-blocked reason after them
	// already says what paused and how to finish.
	teardownBlockedSharedValuesWarning = "Shared values from the protected source are still present."
	teardownBlockedDefaultReason       = "Automatic teardown paused because the plan needs a person. Review and apply the teardown change."
	teardownBlockedStripFailedWarning  = "Shared values from the protected source could not be removed."

	stripPlanFailed  = "shared_values_strip_plan_failed"
	stripPlanWarning = "Shared values from the protected source are still in this preview. Dockwell will retry removing them."

	revokeRetryMin = time.Minute
	revokeRetryMax = time.Hour
)

type revokeRetryState struct {
	nextAttempt time.Time
	delay       time.Duration
	failing     bool
	inFlight    bool
}

func stripTeardownSharedWarning(reason string) string {
	for _, prefix := range []string{teardownBlockedSharedValuesWarning, teardownBlockedStripFailedWarning} {
		if rest, ok := strings.CutPrefix(reason, prefix); ok {
			return strings.TrimSpace(rest)
		}
	}
	return reason
}

func withTeardownSharedWarning(reason, warning string) string {
	return warning + " " + asSentence(cmp.Or(stripTeardownSharedWarning(reason), teardownBlockedDefaultReason))
}

// asSentence capitalizes a reason that comes from an error message and ends it
// with a period, so it reads as a sentence after the warning.
func asSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	r, n := utf8.DecodeRuneInString(s)
	s = string(unicode.ToUpper(r)) + s[n:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

func (h *Handler) stripOnePreviewSharedValues(ctx context.Context, previewID string, sys revision.By) {
	readRow := func() (p store.Preview, changeState, stripState string, ok bool) {
		err := h.db.View(ctx, func(tx *store.Tx) error {
			var gerr error
			p, gerr = tx.GetPreview(ctx, previewID)
			if gerr != nil {
				return gerr
			}
			if p.ChangeID != "" {
				if ch, cerr := tx.GetChange(ctx, p.ChangeID); cerr == nil {
					changeState = ch.State
				}
			}
			if p.StripChangeID != "" {
				if ch, cerr := tx.GetChange(ctx, p.StripChangeID); cerr == nil {
					stripState = ch.State
				}
			}
			return nil
		})
		return p, changeState, stripState, err == nil
	}

	p, changeState, stripState, ok := readRow()
	if !ok || store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing {
		return
	}

	// H1 (decision 2): check any recorded strip change BEFORE any branch that
	// clears SharedStripOwed. Never clear the flag while a strip is applying,
	// because commitOwned writes the stripped spec before agent steps run.
	if p.StripChangeID != "" {
		switch stripState {
		case store.ChangeApplying:
			return
		case store.ChangePlanned:
			// Every caller holds the lane lock, so a planned strip still on the row
			// was orphaned between saving StripChangeID and calling Start (e.g., crash
			// or cancelled request ctx). Discard it with a detached context, clear
			// StripChangeID, and re-plan below.
			orphanedID := p.StripChangeID
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			cleanupScoped := place.WithCaller(cleanupCtx, revision.ScopedPreviewCaller(p.ProjectID, ""))
			_ = h.engine.Discard(cleanupScoped, orphanedID, sys)
			origState, origChangeID := p.State, p.ChangeID
			p.StripChangeID = ""
			p.SharedStripOwed = true
			_ = h.db.Update(cleanupCtx, func(tx *store.Tx) error {
				_, err := tx.UpdatePreviewIf(cleanupCtx, p, origState, origChangeID)
				return err
			})
			cancel()
		case store.ChangeApplied:
			if p.State != store.PreviewTeardownBlocked && p.ChangeID == p.StripChangeID {
				_ = h.syncState(ctx, p)
				return
			}
			h.finishPreviewStripApplied(ctx, p, sys, true)
			return
		case store.ChangeFailed:
			if p.State == store.PreviewTeardownBlocked {
				origState, origChangeID := p.State, p.ChangeID
				p.StripChangeID = ""
				_, holds := h.engine.PreviewHoldsSourceSharedValues(ctx, p.EnvironmentID, p.SourceEnvironmentID)
				p.SharedStripOwed = holds
				p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
				p.WaitingReason = withTeardownSharedWarning(p.WaitingReason, teardownBlockedStripFailedWarning)
				_ = h.db.Update(ctx, func(tx *store.Tx) error {
					_, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
					return err
				})
				return
			}
			// H1 (decision 1): a strip never rolls back into shared values; if it
			// fails, tear the preview down cleanly.
			h.teardownForFailedStrip(ctx, p, sys)
			return
		default:
			// Discarded or missing strip change: clear StripChangeID and re-plan below.
			origState, origChangeID := p.State, p.ChangeID
			p.StripChangeID = ""
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
				return err
			})
		}
	}

	// H1 (decision 2): busy check on any in-flight deploy sits BEFORE any branch
	// that clears SharedStripOwed.
	if p.ChangeID != "" && changeState == store.ChangeApplying {
		if !p.SharedStripOwed {
			origState, origChangeID := p.State, p.ChangeID
			p.SharedStripOwed = true
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
				return err
			})
		}
		return
	}

	// Sync any completed non-strip change before deciding whether shared values remain.
	if p.ChangeID != "" && changeState != store.ChangeApplying && changeState != store.ChangePlanned {
		p = h.syncState(ctx, p)
		p, changeState, stripState, ok = readRow()
		if !ok || store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing {
			return
		}
		if p.StripChangeID != "" && stripState == store.ChangeApplying {
			return
		}
		if p.ChangeID != "" && changeState == store.ChangeApplying {
			return
		}
	}

	// Ensure shared_strip_owed is durably set on the row before checking/planning.
	if !p.SharedStripOwed {
		origState, origChangeID := p.State, p.ChangeID
		p.SharedStripOwed = true
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			return err
		})
	}

	// Now that no strip or deploy is applying, check the live environment state.
	envLive, holdsShared := h.engine.PreviewHoldsSourceSharedValues(ctx, p.EnvironmentID, p.SourceEnvironmentID)
	if !envLive || !holdsShared {
		h.finishPreviewStripApplied(ctx, p, sys, false)
		return
	}

	// For teardown_blocked previews with shared values still present, prepend the
	// concise warning while keeping the original teardown-blocked reason intact.
	isTeardownBlocked := p.State == store.PreviewTeardownBlocked
	if isTeardownBlocked {
		warned := withTeardownSharedWarning(p.WaitingReason, teardownBlockedSharedValuesWarning)
		if p.WaitingReason != warned {
			p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
			p.WaitingReason = warned
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				return tx.SetPreviewWaitingReason(ctx, p.ID, revision.PreviewReasonTeardownBlocked, warned)
			})
		}
	}

	scopedCtx := place.WithCaller(ctx, revision.ScopedPreviewCaller(p.ProjectID, ""))
	plan, err := h.engine.PlanPreviewStripSharedValues(scopedCtx, revision.PreviewStripSharedValuesRequest{
		PreviewEnvID: p.EnvironmentID,
		By:           sys,
	})
	if err != nil {
		if !isTeardownBlocked {
			// Keep an existing approval or deployment reason and its action.
			if p.WaitingReasonCode == "" {
				p.WaitingReasonCode = stripPlanFailed
			}
			if !strings.HasPrefix(p.WaitingReason, stripPlanWarning) {
				p.WaitingReason = strings.TrimSpace(stripPlanWarning + " " + p.WaitingReason)
			}
			p.SharedStripOwed = true
			if saveErr := h.db.Update(ctx, func(tx *store.Tx) error {
				_, err := tx.UpdatePreviewIf(ctx, p, p.State, p.ChangeID)
				return err
			}); saveErr != nil {
				h.logger.WarnContext(ctx, "could not record pending removal of shared values", "preview", p.ID, "error", saveErr)
			}
		}
		h.logger.WarnContext(ctx, "could not plan removing shared values from preview after source became protected",
			slog.String("preview", p.ID), slog.String("error", err.Error()))
		return
	}

	// Backstop: a strip plan with no resource changes is discarded, never started,
	// and the owed flag clears.
	if plan == nil || plan.Empty() {
		if plan != nil && plan.Change != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = h.engine.Discard(place.WithCaller(cleanupCtx, revision.ScopedPreviewCaller(p.ProjectID, "")), plan.Change, sys)
			cancel()
		}
		h.finishPreviewStripApplied(ctx, p, sys, false)
		return
	}

	// Record StripChangeID BEFORE calling Start (while leaving State and ChangeID
	// untouched) so any concurrent reconcile/expiry pass sees the strip as planned
	// or applying and never clears SharedStripOwed mid-apply (H1 decision 2).
	preState, preChangeID := p.State, p.ChangeID
	p.StripChangeID = plan.Change
	p.SharedStripOwed = true
	var recorded bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		recorded, uerr = tx.UpdatePreviewIf(ctx, p, preState, preChangeID)
		return uerr
	}); err != nil || !recorded {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		_ = h.engine.Discard(place.WithCaller(cleanupCtx, revision.ScopedPreviewCaller(p.ProjectID, "")), plan.Change, sys)
		cancel()
		return
	}

	// Start the strip change BEFORE mutating State/ChangeID so a busy-server
	// refusal never leaves the preview stuck pointing at an unstarted change.
	if err := h.engine.Start(scopedCtx, plan.Change, sys); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		_ = h.engine.Discard(place.WithCaller(cleanupCtx, revision.ScopedPreviewCaller(p.ProjectID, "")), plan.Change, sys)
		p.StripChangeID = ""
		_ = h.db.Update(cleanupCtx, func(tx *store.Tx) error {
			_, uerr := tx.UpdatePreviewIf(cleanupCtx, p, preState, preChangeID)
			return uerr
		})
		cancel()
		h.logger.WarnContext(ctx, "removing shared values from preview deferred because apply could not start; will retry",
			slog.String("preview", p.ID), slog.String("change", plan.Change), slog.String("error", err.Error()))
		return
	}

	if isTeardownBlocked {
		// Keep p.State = teardown_blocked and p.ChangeID pointing at the blocked
		// teardown change; watch the recorded StripChangeID to clear shared-values,
		// SharedStripOwed, and the temporary warning once it applies.
		go h.watchStripCompletion(context.WithoutCancel(ctx), p.ID, plan.Change, sys)
		return
	}

	p.ChangeID = plan.Change
	p.State = store.PreviewDeploying
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, p, preState, preChangeID)
		return uerr
	}); err != nil || !updated {
		return
	}
	go h.watchChangeCompletion(context.WithoutCancel(ctx), p.ID, plan.Change)
}

func clearStripPlanWarning(p *store.Preview) {
	p.WaitingReason = strings.TrimSpace(strings.TrimPrefix(p.WaitingReason, stripPlanWarning))
	if p.WaitingReasonCode == stripPlanFailed {
		p.WaitingReasonCode = ""
	}
}

func (h *Handler) finishPreviewStripApplied(ctx context.Context, p store.Preview, sys revision.By, recordEvent bool) {
	origState, origChangeID := p.State, p.ChangeID
	clearStripPlanWarning(&p)
	p.Capabilities = dropSharedValuesCap(p.Capabilities)
	p.SharedStripOwed = false
	p.StripChangeID = ""
	// Once shared values are removed on a teardown_blocked preview, strip the
	// temporary warning prefix and restore the original teardown-blocked reason.
	if p.State == store.PreviewTeardownBlocked {
		cleaned := stripTeardownSharedWarning(p.WaitingReason)
		if cleaned != p.WaitingReason {
			if cleaned != "" {
				p.WaitingReason = cleaned
			} else {
				p.WaitingReason = teardownBlockedDefaultReason
			}
		}
	}
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		ok, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
		if err != nil || !ok {
			return err
		}
		if !recordEvent {
			return nil
		}
		return h.recordEvent(ctx, tx, ActionSharedValuesStripped, p, "source_protected", sys)
	})
}

// teardownForFailedStrip tears down a preview whose shared-values strip failed
// instead of rolling secrets back into the preview (H1 decision 1).
func (h *Handler) teardownForFailedStrip(ctx context.Context, p store.Preview, sys revision.By) {
	const (
		reason      = "shared_values_withdrawn"
		closedNote  = "Preview removed because its shared values had to be withdrawn."
		blockedNote = "Preview teardown paused after shared values had to be withdrawn. Review and apply the teardown change."
	)
	origState, origChangeID, origStripChangeID := p.State, p.ChangeID, p.StripChangeID
	h.cancelPreviewBuilds(ctx, p)

	var envLive bool
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, p.EnvironmentID)
		envLive = err == nil && r.Spec != nil
		return nil
	})
	if !envLive {
		now := h.now()
		p.State = store.PreviewClosed
		p.CloseReason = reason
		p.ClosedAt = &now
		p.Capabilities = dropSharedValuesCap(p.Capabilities)
		p.SharedStripOwed = false
		p.StripChangeID = ""
		p.WaitingReasonCode = reason
		p.WaitingReason = closedNote
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			ok, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			if err != nil || !ok {
				return err
			}
			return h.recordEvent(ctx, tx, ActionClosed, p, reason, sys)
		})
		h.enqueuePreviewCheckRun(ctx, p, store.CIStatusDiscarded, closedNote)
		h.syncPreviewComment(ctx, p)
		go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
		return
	}

	scopedCtx := place.WithCaller(ctx, revision.ScopedPreviewCaller(p.ProjectID, ""))
	plan, err := h.engine.PlanPreviewTeardown(scopedCtx, revision.PreviewTeardownRequest{
		PreviewEnvID: p.EnvironmentID,
		Generation:   p.Generation,
		Reason:       reason,
		By:           sys,
	})
	if err != nil {
		h.logger.WarnContext(ctx, "could not plan teardown after failed shared-values strip; will retry",
			slog.String("preview", p.ID), slog.String("error", err.Error()))
		return
	}
	if !plan.PreviewTeardown || plan.Destructive() || plan.HostAccess() || h.engine.TouchesAccess(plan) {
		p.State = store.PreviewTeardownBlocked
		p.ChangeID = plan.Change
		p.CloseReason = reason
		p.StripChangeID = ""
		_, holds := h.engine.PreviewHoldsSourceSharedValues(ctx, p.EnvironmentID, p.SourceEnvironmentID)
		p.SharedStripOwed = holds
		p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
		p.WaitingReason = blockedNote
		var updated bool
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			var uerr error
			updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			return uerr
		})
		if !updated {
			_ = h.engine.Discard(scopedCtx, plan.Change, sys)
		}
		return
	}

	p.State = store.PreviewClosing
	p.CloseReason = reason
	p.ChangeID = plan.Change
	p.StripChangeID = ""
	p.SharedStripOwed = false
	p.WaitingReasonCode = reason
	p.WaitingReason = closedNote
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
		return uerr
	}); err != nil || !updated {
		_ = h.engine.Discard(scopedCtx, plan.Change, sys)
		return
	}

	if err := h.engine.ApplyBy(scopedCtx, plan.Change, sys); err != nil {
		if errors.Is(err, revision.ErrPreviewTeardownBlocked) {
			p.State = store.PreviewTeardownBlocked
			p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
			p.WaitingReason = blockedNote
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				_, uerr := tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
				return uerr
			})
			return
		}
		// Keep SharedStripOwed=true and restore failed StripChangeID on transient
		// teardown failure so the next pass retries teardown cleanly.
		p.State = origState
		p.ChangeID = origChangeID
		p.StripChangeID = origStripChangeID
		p.SharedStripOwed = true
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			_, uerr := tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
			return uerr
		})
		h.logger.WarnContext(ctx, "automatic teardown after failed shared-values strip did not finish; will retry",
			slog.String("preview", p.ID), slog.String("change", plan.Change), slog.String("error", err.Error()))
		return
	}

	doneAt := h.now()
	p.State = store.PreviewClosed
	p.CloseReason = reason
	p.ClosedAt = &doneAt
	p.Capabilities = dropSharedValuesCap(p.Capabilities)
	p.SharedStripOwed = false
	p.StripChangeID = ""
	// Preserve credential_revoke_failed written by teardown if revoke failed.
	var currentReasonCode, currentReason string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		if fresh, ferr := tx.GetPreview(ctx, p.ID); ferr == nil {
			currentReasonCode = fresh.WaitingReasonCode
			currentReason = fresh.WaitingReason
		}
		return nil
	})
	if currentReasonCode == "credential_revoke_failed" {
		p.WaitingReasonCode = currentReasonCode
		p.WaitingReason = currentReason
	} else {
		p.WaitingReasonCode = reason
		p.WaitingReason = closedNote
	}
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		ok, err := tx.UpdatePreviewIf(ctx, p, store.PreviewClosing, plan.Change)
		if err != nil || !ok {
			return err
		}
		return h.recordEvent(ctx, tx, ActionClosed, p, reason, sys)
	})
	h.enqueuePreviewCheckRun(ctx, p, store.CIStatusDiscarded, closedNote)
	h.syncPreviewComment(ctx, p)
	go h.promoteWaitingForSlot(context.WithoutCancel(ctx), p.ProjectID)
}

// retryPendingCredentialRevocations retries revoking any per-preview
// integration credentials left by a strip or teardown, backing off per preview
// (1m to 1h), and warning only on state changes.
func (h *Handler) retryPendingCredentialRevocations(ctx context.Context) {
	if h == nil || h.engine == nil || h.db == nil {
		return
	}
	var pending []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		pending, err = tx.ListPreviewsPendingRevocation(ctx)
		return err
	}); err != nil {
		return
	}
	now := h.now()
	activeIDs := make(map[string]bool, len(pending))
	for i := range pending {
		if ctx.Err() != nil {
			return
		}
		p := pending[i]
		activeIDs[p.ID] = true

		h.revokeMu.Lock()
		st := h.revokeBackoff[p.ID]
		if st.inFlight || now.Before(st.nextAttempt) {
			h.revokeMu.Unlock()
			continue
		}
		if h.revokeBackoff == nil {
			h.revokeBackoff = map[string]revokeRetryState{}
		}
		st.inFlight = true
		h.revokeBackoff[p.ID] = st
		h.revokeMu.Unlock()

		remaining, err := h.engine.RetryPreviewCredentialRevocations(ctx, p.EnvironmentID, p.Generation)
		if err == nil && remaining == 0 && p.WaitingReasonCode == "credential_revoke_failed" {
			err = h.db.Update(ctx, func(tx *store.Tx) error {
				return tx.ClearPreviewRevokeWarning(ctx, p.ID)
			})
		}
		if err != nil || remaining > 0 {
			nextDelay := revokeRetryMin
			if st.delay > 0 {
				nextDelay = min(st.delay*2, revokeRetryMax)
			}
			if !st.failing {
				h.logger.WarnContext(ctx, "preview credential revocation retry failed; backing off automatic retries",
					slog.String("preview", p.ID), slog.Int("remaining", remaining), slog.Duration("next_retry_in", nextDelay))
			}
			h.revokeMu.Lock()
			h.revokeBackoff[p.ID] = revokeRetryState{
				nextAttempt: now.Add(nextDelay),
				delay:       nextDelay,
				failing:     true,
			}
			h.revokeMu.Unlock()
			continue
		}

		h.revokeMu.Lock()
		wasFailing := h.revokeBackoff[p.ID].failing
		delete(h.revokeBackoff, p.ID)
		h.revokeMu.Unlock()
		if wasFailing {
			h.logger.InfoContext(ctx, "preview credential revocation retry succeeded",
				slog.String("preview", p.ID))
		}
	}
	h.revokeMu.Lock()
	for id, st := range h.revokeBackoff {
		if !st.inFlight && !activeIDs[id] {
			delete(h.revokeBackoff, id)
		}
	}
	h.revokeMu.Unlock()
}

func (h *Handler) watchStripCompletion(parent context.Context, previewID, stripChangeID string, sys revision.By) {
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	updates := h.engine.Watch(ctx, stripChangeID)
	check := func() bool {
		var ch store.Change
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var cerr error
			ch, cerr = tx.GetChange(ctx, stripChangeID)
			return cerr
		}); err != nil {
			return true
		}
		if ch.State == store.ChangeApplying || ch.State == store.ChangePlanned {
			return false
		}
		var p store.Preview
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var perr error
			p, perr = tx.GetPreview(ctx, previewID)
			return perr
		}); err == nil {
			unlock := h.lockLane(previewLaneKey(p.SourceEnvironmentID, p.PullRequest, p.ID))
			h.stripOnePreviewSharedValues(ctx, previewID, sys)
			unlock()
		}
		return true
	}
	if check() {
		return
	}
	safety := time.NewTicker(15 * time.Second)
	defer safety.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-updates:
			if !ok {
				if ctx.Err() != nil {
					return
				}
				updates = h.engine.Watch(ctx, stripChangeID)
			}
			if check() {
				return
			}
		case <-safety.C:
			if check() {
				return
			}
		}
	}
}

func dropSharedValuesCap(raw string) string {
	var kept []string
	for _, c := range store.SplitPreviewCapabilities(raw) {
		if c != "shared-values" {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		kept = []string{"deploy"}
	}
	return store.NormalizePreviewCapabilities(kept)
}

func sharedValueKindString(k dockwellv1.PreviewSharedValueKind) (string, error) {
	switch k {
	case dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_VARIABLE:
		return revision.PreviewSharedVariable, nil
	case dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_SECRET:
		return revision.PreviewSharedSecret, nil
	case dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_CONNECTION:
		return revision.PreviewSharedConnection, nil
	default:
		return "", errors.New("choose whether you are sharing a variable, secret, or connection")
	}
}

func sharedValueKindProto(k string) dockwellv1.PreviewSharedValueKind {
	switch k {
	case revision.PreviewSharedVariable:
		return dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_VARIABLE
	case revision.PreviewSharedSecret:
		return dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_SECRET
	case revision.PreviewSharedConnection:
		return dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_CONNECTION
	default:
		return dockwellv1.PreviewSharedValueKind_PREVIEW_SHARED_VALUE_KIND_UNSPECIFIED
	}
}

func sharedValueProto(info *revision.PreviewSharedValueInfo) *dockwellv1.PreviewSharedValue {
	if info == nil {
		return nil
	}
	out := &dockwellv1.PreviewSharedValue{
		Id:                  info.ID,
		ProjectId:           info.ProjectID,
		SourceEnvironmentId: info.SourceEnvironmentID,
		Kind:                sharedValueKindProto(info.Kind),
		Name:                info.Name,
		SourceProtected:     info.SourceProtected,
		CreatedBy:           info.CreatedBy,
	}
	if info.CreatedAt > 0 {
		out.CreatedAt = timestamppb.New(unixMilliTime(info.CreatedAt))
	}
	return out
}
