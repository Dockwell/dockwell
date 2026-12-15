// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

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

	action := ActionValueShared
	reason := "shared"
	if !m.GetShared() {
		action = ActionValueUnshared
		reason = "unshared"
	}
	_ = h.db.Update(ctx, func(tx *store.Tx) error {
		return h.recordEvent(ctx, tx, action, store.Preview{
			ProjectID:           proj.ID,
			SourceEnvironmentID: srcEnv.ID,
			EnvironmentName:     kind + ":" + name,
			ChangeID:            plan.Change,
		}, reason, who)
	})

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
// source environment (metadata only, never secret values).
func (h *Handler) ListPreviewSharedValues(ctx context.Context, req *connect.Request[dockwellv1.ListPreviewSharedValuesRequest]) (*connect.Response[dockwellv1.ListPreviewSharedValuesResponse], error) {
	m := req.Msg
	var srcEnv scope.Environment
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		var verr error
		_, srcEnv, _, verr = resolveSourceEnv(ctx, tx, tree, m.GetProject(), m.GetEnvironment())
		return verr
	}); err != nil {
		return nil, mapScopeErr(err)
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

// HandleSourceProtected is invoked by revision.Engine when a source environment
// transitions from open to protected. It plans and applies removing shared values
// from every live preview environment built from sourceEnvID (ADR 0139, section 7).
func (h *Handler) HandleSourceProtected(ctx context.Context, sourceEnvID string) {
	if h == nil || h.engine == nil || h.db == nil || sourceEnvID == "" {
		return
	}
	sys := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	var active []store.Preview
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		active, err = tx.ListPreviews(ctx, store.PreviewFilter{
			SourceEnvironmentID: sourceEnvID,
			IncludeClosed:       false,
		})
		return err
	}); err != nil {
		h.logger.WarnContext(ctx, "could not list previews after source environment became protected",
			slog.String("source", sourceEnvID), slog.String("error", err.Error()))
		return
	}
	for i := range active {
		p := active[i]
		caps := store.SplitPreviewCapabilities(p.Capabilities)
		if !slices.Contains(caps, "shared-values") {
			continue
		}
		unlock := h.lockLane(previewLaneKey(p.SourceEnvironmentID, p.PullRequest, p.ID))
		h.stripOnePreviewSharedValues(ctx, p.ID, sys)
		unlock()
	}
}

func (h *Handler) stripOnePreviewSharedValues(ctx context.Context, previewID string, sys revision.By) {
	var p store.Preview
	var envLive bool
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		p, err = tx.GetPreview(ctx, previewID)
		if err != nil {
			return err
		}
		if r, rerr := tx.GetResourceByID(ctx, p.EnvironmentID); rerr == nil && r.Spec != nil {
			envLive = true
		}
		return nil
	}); err != nil {
		return
	}
	if store.PreviewIsClosed(p.State) || p.State == store.PreviewClosing || p.State == store.PreviewTeardownBlocked {
		return
	}
	if !envLive {
		// Never deployed yet: just drop shared-values from capabilities.
		origState, origChangeID := p.State, p.ChangeID
		p.Capabilities = dropSharedValuesCap(p.Capabilities)
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			ok, err := tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
			if err != nil || !ok {
				return err
			}
			return h.recordEvent(ctx, tx, ActionSharedValuesStripped, p, "source_protected", sys)
		})
		return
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
	origState, origChangeID := p.State, p.ChangeID
	p.Capabilities = dropSharedValuesCap(p.Capabilities)
	p.ChangeID = plan.Change
	p.State = store.PreviewDeploying
	var updated bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var uerr error
		updated, uerr = tx.UpdatePreviewIf(ctx, p, origState, origChangeID)
		if uerr != nil || !updated {
			return uerr
		}
		return h.recordEvent(ctx, tx, ActionSharedValuesStripped, p, "source_protected", sys)
	}); err != nil || !updated {
		_ = h.engine.Discard(scopedCtx, plan.Change, sys)
		return
	}
	if err := h.engine.Start(scopedCtx, plan.Change, sys); err != nil {
		h.logger.WarnContext(ctx, "planned removing shared values from preview after source became protected, but apply did not start",
			slog.String("preview", p.ID), slog.String("change", plan.Change), slog.String("error", err.Error()))
		return
	}
	go h.watchChangeCompletion(context.WithoutCancel(ctx), p.ID, plan.Change)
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
