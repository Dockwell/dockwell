// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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
// must be stripped (either durably marked shared_strip_owed or holding
// shared-values while its source environment is protected without applicable
// protected-made marks) and drives each one to completion (H1).
func (h *Handler) reconcileSharedValueStrips(ctx context.Context) {
	h.reconcileSharedValueStripsForSource(ctx, "")
}

func (h *Handler) reconcileSharedValueStripsForSource(ctx context.Context, onlySourceEnvID string) {
	if h == nil || h.engine == nil || h.db == nil {
		return
	}
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	var candidates []store.Preview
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
			hasShared := slices.Contains(store.SplitPreviewCapabilities(p.Capabilities), "shared-values")
			if p.SharedStripOwed {
				candidates = append(candidates, p)
				continue
			}
			if !hasShared {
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
				candidates = append(candidates, p)
			}
		}
		return nil
	}); err != nil {
		h.logger.WarnContext(ctx, "could not list previews needing shared values removed",
			slog.String("source", onlySourceEnvID), slog.String("error", err.Error()))
		return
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

const teardownBlockedSharedValuesWarning = "Shared values from the now-protected source environment are still present in this preview because automatic teardown paused. Review and apply the teardown change (or remove outside changes and close the preview) to remove them."

func (h *Handler) stripOnePreviewSharedValues(ctx context.Context, previewID string, sys revision.By) {
	var (
		p            store.Preview
		envLive      bool
		envHasShared bool
		changeState  string
	)
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		p, err = tx.GetPreview(ctx, previewID)
		if err != nil {
			return err
		}
		if r, rerr := tx.GetResourceByID(ctx, p.EnvironmentID); rerr == nil && r.Spec != nil {
			envLive = true
			var es resourcev1.Environment
			if proto.Unmarshal(r.Spec, &es) == nil && es.GetPreview() != nil {
				envHasShared = slices.Contains(es.GetPreview().GetCapabilities(), "shared-values")
			}
		}
		if p.ChangeID != "" {
			if ch, cerr := tx.GetChange(ctx, p.ChangeID); cerr == nil {
				changeState = ch.State
			}
		}
		return nil
	}); err != nil {
		return
	}
	if store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing {
		return
	}
	// First sync any completed change so a finished deploy transitions to active
	// before we decide whether the preview is busy or already stripped.
	if p.ChangeID != "" && changeState != store.ChangeApplying && changeState != store.ChangePlanned {
		p = h.syncState(ctx, p)
		// Re-read envLive/envHasShared after syncState.
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			if fresh, gerr := tx.GetPreview(ctx, previewID); gerr == nil {
				p = fresh
			}
			envLive, envHasShared = false, false
			if r, rerr := tx.GetResourceByID(ctx, p.EnvironmentID); rerr == nil && r.Spec != nil {
				envLive = true
				var es resourcev1.Environment
				if proto.Unmarshal(r.Spec, &es) == nil && es.GetPreview() != nil {
					envHasShared = slices.Contains(es.GetPreview().GetCapabilities(), "shared-values")
				}
			}
			changeState = ""
			if p.ChangeID != "" {
				if ch, cerr := tx.GetChange(ctx, p.ChangeID); cerr == nil {
					changeState = ch.State
				}
			}
			return nil
		})
	}
	if store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing {
		return
	}

	// Ensure shared_strip_owed is durably set on the row before attempting to strip.
	if !p.SharedStripOwed {
		origState, origChangeID := p.State, p.ChangeID
		p.SharedStripOwed = true
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			_, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			return err
		})
	}

	// If the environment is not live or its live spec already dropped shared-values,
	// clear shared-values and shared_strip_owed directly.
	if !envLive || !envHasShared {
		origState, origChangeID := p.State, p.ChangeID
		p.Capabilities = dropSharedValuesCap(p.Capabilities)
		p.SharedStripOwed = false
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			ok, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			if err != nil || !ok {
				return err
			}
			return h.recordEvent(ctx, tx, ActionSharedValuesStripped, p, "source_protected", sys)
		})
		return
	}

	// If another deploy change is actively applying on this preview, do not
	// overwrite ChangeID or leave an unstarted plan behind; keep SharedStripOwed
	// true so watchChangeCompletion and the next reconcile/expiry pass retry.
	if p.State == store.PreviewDeploying && changeState == store.ChangeApplying {
		return
	}

	// For teardown_blocked previews with shared values still present:
	// 1) Immediately surface the warning and operator action on the card;
	// 2) Also attempt to strip shared values from the live preview environment
	//    while keeping the preview in teardown_blocked so secrets are removed as
	//    soon as the preview server can apply the strip.
	isTeardownBlocked := p.State == store.PreviewTeardownBlocked
	if isTeardownBlocked && !strings.Contains(p.WaitingReason, "Shared values from the now-protected source environment") {
		p.WaitingReasonCode = revision.PreviewReasonTeardownBlocked
		p.WaitingReason = teardownBlockedSharedValuesWarning
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.SetPreviewWaitingReason(ctx, p.ID, revision.PreviewReasonTeardownBlocked, teardownBlockedSharedValuesWarning)
		})
	}

	scopedCtx := place.WithCaller(ctx, revision.ScopedPreviewCaller(p.ProjectID, ""))
	plan, err := h.engine.PlanPreviewStripSharedValues(scopedCtx, revision.PreviewStripSharedValuesRequest{
		PreviewEnvID: p.EnvironmentID,
		By:           sys,
	})
	if err != nil {
		h.logger.WarnContext(ctx, "could not plan removing shared values from preview after source became protected",
			slog.String("preview", p.ID), slog.String("error", err.Error()))
		return
	}

	// Start the strip change BEFORE mutating the preview row's state/change_id so
	// a busy-server or Start refusal never leaves the preview stuck pointing at
	// an unstarted change (H1).
	if err := h.engine.Start(scopedCtx, plan.Change, sys); err != nil {
		_ = h.engine.Discard(scopedCtx, plan.Change, sys)
		h.logger.WarnContext(ctx, "removing shared values from preview deferred because apply could not start; will retry",
			slog.String("preview", p.ID), slog.String("change", plan.Change), slog.String("error", err.Error()))
		return
	}

	if isTeardownBlocked {
		// Keep p.State = teardown_blocked and p.ChangeID pointing at the blocked
		// teardown change; watch the strip change to clear shared-values &
		// SharedStripOwed once it applies.
		go h.watchStripCompletion(context.WithoutCancel(ctx), p.ID, plan.Change, sys)
		return
	}

	origState, origChangeID := p.State, p.ChangeID
	p.ChangeID = plan.Change
	p.State = store.PreviewDeploying
	// Keep SharedStripOwed=true until syncState observes ChangeApplied and
	// confirms the live Environment.preview.capabilities no longer has shared-values.
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
		return uerr
	}); err != nil || !updated {
		return
	}
	go h.watchChangeCompletion(context.WithoutCancel(ctx), p.ID, plan.Change)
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
		if ch.State == store.ChangeApplied {
			_ = h.db.Update(ctx, func(tx *store.Tx) error {
				p, err := tx.GetPreview(ctx, previewID)
				if err != nil {
					return err
				}
				origState, origChangeID := p.State, p.ChangeID
				p.Capabilities = dropSharedValuesCap(p.Capabilities)
				p.SharedStripOwed = false
				ok, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
				if err != nil || !ok {
					return err
				}
				return h.recordEvent(ctx, tx, ActionSharedValuesStripped, p, "source_protected", sys)
			})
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
