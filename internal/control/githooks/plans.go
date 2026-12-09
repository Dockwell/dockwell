// SPDX-License-Identifier: AGPL-3.0-only

package githooks

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (h *Handler) planHookCreation(ctx context.Context, app store.Resource, action string, manual bool) (revision.GitHookEdit, error) {
	edit := revision.GitHookEdit{Action: action, Mode: "manual", URLPrefix: h.url(ctx, "")}
	b, _, _, err := h.cfg.Services.BuildOf(ctx, app.ID, "", "")
	if err != nil {
		return edit, h.internal(ctx, "reading a service's build", err)
	}
	g := b.GetGit()
	switch {
	case g == nil:
		return edit, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("the app does not build from Git"), "no_build")
	case isCommit(g.GetRef()):
		return edit, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("the app builds a fixed commit. Choose a branch before enabling deploy on push"), "no_branch")
	}
	if manual || action == "manual" {
		return edit, nil
	}
	if h.cfg.Apps != nil {
		name, err := h.cfg.Apps.Serves(ctx, g.GetUrl(), app.ID)
		if err != nil {
			return edit, h.internal(ctx, "finding the GitHub App for the push hook", err)
		}
		if name != "" {
			edit.Mode, edit.Connection = store.ViaGitHub, name
			return edit, nil
		}
	}
	name, reg, err := h.gitLabSetup(ctx, g.GetUrl(), app.ID)
	if err != nil {
		return edit, h.internal(ctx, "finding the GitLab connection for the push hook", err)
	}
	if reg != nil && reg.Reason != GitLabHookScopeMissing {
		edit.Mode, edit.Connection, edit.Registration = store.ViaGitLab, name, reg
	}
	return edit, nil
}

func (h *Handler) reviewHook(ctx context.Context, actor string, app store.Resource, edit revision.GitHookEdit) (*dockwellv1.GitHookPlan, error) {
	plan, err := h.cfg.Engine.PlanGitHook(ctx, actor, app, edit)
	if errors.Is(err, store.ErrConflict) {
		return nil, h.writeError(ctx, auth.ErrHookExists)
	}
	if err != nil {
		return nil, h.writeError(ctx, err)
	}
	return gitHookPlanProto(plan), nil
}

func gitHookPlanProto(plan *revision.Plan) *dockwellv1.GitHookPlan {
	out := &dockwellv1.GitHookPlan{
		Id: plan.Change, Summary: plan.Summary, SummaryMessage: plan.SummaryMessage, Connection: plan.GitHook.Connection,
	}
	if len(plan.Notes) != 0 {
		note := &plan.Notes[0]
		out.Effect = &dockwellv1.PlanNote{
			Reason: note.Reason, Message: note.Message, Resource: resourcepb.Ref(note.Ref),
			Names: note.Names, Named: note.Named,
		}
	}
	for _, resume := range plan.GitHook.Resumes {
		out.Resumes = append(out.Resumes, &dockwellv1.GitLabHookResume{
			Project: resume.Project, Connection: resume.Connection, Action: resume.Action, HookId: resume.HookID,
			ServiceId: resume.ServiceID, ServiceName: resume.ServiceName, ServiceRemoved: resume.ServiceRemoved,
		})
	}
	return out
}

func (h *Handler) applyingHook(ctx context.Context, actor, app, action, planID string) (context.Context, revision.GitHookEdit, error) {
	edit, err := h.cfg.Engine.GitHookPlan(ctx, planID, actor, app, action)
	if err != nil {
		return ctx, edit, h.writeError(ctx, err)
	}
	return revision.WithGitHookPlan(ctx, planID), edit, nil
}

// MaintainGitLabHook reviews and applies changes to the provider's recorded work.
func (h *Handler) MaintainGitLabHook(ctx context.Context, req *connect.Request[dockwellv1.MaintainGitLabHookRequest]) (*connect.Response[dockwellv1.MaintainGitLabHookResponse], error) {
	m := req.Msg
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return nil, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	if !strings.HasPrefix(m.GetHookId(), "ghk_") {
		return nil, authapi.Invalid(errors.New("name a GitLab webhook"))
	}
	var reg store.GitHookRegistration
	var app store.Resource
	err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		reg, err = tx.GitHookRegistration(ctx, m.GetHookId())
		if err != nil {
			return err
		}
		app, err = tx.GetResourceByID(ctx, reg.ServiceID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("the GitLab webhook is gone"))
	}
	if err != nil {
		return nil, h.internal(ctx, "reading a GitLab webhook", err)
	}
	if app.Spec != nil {
		ctx, err = authapi.Check(ctx, h.cfg.Auth, h.cfg.Logger, dockwellv1connect.GitHookServiceTestGitHookProcedure,
			&dockwellv1.TestGitHookRequest{Id: app.ID})
	} else {
		// Once the app is gone, only an install admin can clean up its hook.
		ctx, err = authapi.Check(ctx, h.cfg.Auth, h.cfg.Logger, dockwellv1connect.GitProviderServiceCheckGitLabConnectionProcedure,
			&dockwellv1.CheckGitLabConnectionRequest{})
	}
	if err != nil {
		return nil, err
	}
	action := m.GetAction()
	switch {
	case action == "resume" && reg.Held:
	case action == "retry" && !reg.Held && reg.Reason != "":
	case action == "forget" && !reg.Held && reg.Removing && reg.Attempts >= store.MaxGitHookAttempts:
	default:
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("the webhook's state changed. Review it again"), "plan_stale")
	}
	if m.GetPlanOnly() {
		plan, err := h.reviewHook(ctx, p.Actor(), app, revision.GitHookEdit{Action: action, Mode: store.ViaGitLab, HookID: reg.HookID})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&dockwellv1.MaintainGitLabHookResponse{Plan: plan}), nil
	}
	ctx, edit, err := h.applyingHook(ctx, p.Actor(), app.ID, action, m.GetPlanId())
	if err != nil {
		return nil, err
	}
	if edit.HookID != reg.HookID {
		return nil, authapi.Invalid(errors.New("this plan reviews a different webhook"))
	}
	err = h.cfg.Engine.RecordGitHookChange(ctx, p.Actor(), app.ID, action, "", 0, func(tx *store.Tx) error {
		if action == "forget" {
			return tx.ForgetGitHookRegistration(ctx, edit.HookID)
		}
		return tx.ResumeGitHookRegistration(ctx, edit.HookID, h.now().Add(auth.GitHookSecretOverlap))
	})
	if err != nil {
		return nil, h.writeError(ctx, err)
	}
	h.wakeGitLab()
	return connect.NewResponse(&dockwellv1.MaintainGitLabHookResponse{}), nil
}

// ResumeGitLabHooks reviews and lifts the install's GitLab webhook holds together.
func (h *Handler) ResumeGitLabHooks(ctx context.Context, req *connect.Request[dockwellv1.ResumeGitLabHooksRequest]) (*connect.Response[dockwellv1.ResumeGitLabHooksResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return nil, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	if req.Msg.GetPlanOnly() {
		plan, err := h.cfg.Engine.PlanGitHookResumes(ctx, p.Actor())
		if err != nil {
			return nil, h.writeError(ctx, err)
		}
		return connect.NewResponse(&dockwellv1.ResumeGitLabHooksResponse{Plan: gitHookPlanProto(plan)}), nil
	}
	if err := h.cfg.Engine.ApplyGitHookResumes(ctx, p.Actor(), req.Msg.GetPlanId(), h.now().Add(auth.GitHookSecretOverlap)); err != nil {
		return nil, h.writeError(ctx, err)
	}
	h.wakeGitLab()
	return connect.NewResponse(&dockwellv1.ResumeGitLabHooksResponse{}), nil
}
