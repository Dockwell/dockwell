// SPDX-License-Identifier: AGPL-3.0-only

package githooks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/gitlab"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// GitLabConnections resolves connection reach and opens the token for the
// control plane's webhook API. Neither value is sent to the agent.
type GitLabConnections interface {
	GitLabPushTarget(ctx context.Context, repoURL, serviceID string) (string, *store.GitHookRegistration, error)
	GitLabPushToken(context.Context, store.GitHookRegistration) (string, error)
}

const (
	// GitLabHookScopeMissing means the connection token lacks API scope.
	GitLabHookScopeMissing = "gitlab_hook_scope"
	noHookPermission       = "gitlab_hook_permission"
	noHookConnection       = "gitlab_hook_connection"
	noHookReach            = "gitlab_hook_unreachable"
	hookRejected           = "gitlab_hook_rejected"
	hookTestLimited        = "gitlab_hook_test_limited"
	hookMissing            = "gitlab_hook_missing"
)

// GitLabHookStatus returns a view shared by the app and Integrations.
func GitLabHookStatus(r store.GitHookRegistration, deliveries []store.GitHookDelivery) *dockwellv1.GitLabHookStatus {
	out := &dockwellv1.GitLabHookStatus{
		HookId: r.HookID, ServiceId: r.ServiceID, ProjectPath: r.ProjectPath, Removing: r.Removing, Reason: r.Reason,
		Registered: !r.Held && r.InSync(), InSync: r.InSync(),
		Held: r.Held, Failed: r.Attempts >= store.MaxGitHookAttempts, Rotating: r.HasPendingSecret,
		ProjectUrl:            gitlab.ProjectWebhooksURL(r.InstanceURL, r.ProjectPath),
		ConfirmedSecretActive: !r.Removing && r.SyncedGeneration > 0,
	}
	if until := r.RetryUntil(); !until.IsZero() {
		out.RetryUntil = timestamppb.New(until)
	}
	for i := range deliveries {
		delivery := &deliveries[i]
		if delivery.Outcome == store.HookRefused {
			if out.LastRefusal == nil {
				out.LastRefusal = deliveryProto(delivery)
			}
		} else if out.LastDelivery == nil {
			out.LastDelivery = deliveryProto(delivery)
		}
		if out.LastDelivery != nil && out.LastRefusal != nil {
			break
		}
	}
	return out
}

func (h *Handler) gitLabSetup(ctx context.Context, repo, serviceID string) (string, *store.GitHookRegistration, error) {
	if h.cfg.GitLabConnections == nil {
		return "", nil, nil
	}
	panel, err := url.Parse(h.url(ctx, ""))
	if err != nil {
		return "", nil, err
	}
	if panel.Host == "" || panel.User != nil || panel.Scheme != "https" && !h.gitLabFixturePanel(panel) {
		return "", nil, nil // a secret token must only be delivered over TLS
	}
	return h.cfg.GitLabConnections.GitLabPushTarget(ctx, repo, serviceID)
}

// The isolated end-to-end fixture has a loopback HTTP panel and fake GitLab.
func (h *Handler) gitLabFixturePanel(panel *url.URL) bool {
	return h.cfg.GitLab != nil && h.cfg.GitLab.TestBase != "" && panel.Scheme == "http" &&
		(net.ParseIP(panel.Hostname()).IsLoopback() || panel.Hostname() == "localhost")
}

func gitLabReason(err error) string {
	var remote *gitlab.Error
	if errors.As(err, &remote) {
		switch remote.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return noHookPermission
		case http.StatusNotFound:
			return hookMissing
		case http.StatusTooManyRequests:
			return hookTestLimited
		}
		if !remote.Transient() {
			return hookRejected
		}
	}
	return noHookReach
}

func gitLabProblem(code string) error {
	var words string
	switch code {
	case GitLabHookScopeMissing:
		words = "The GitLab token needs api scope. Dockwell could not register the hook. Update the connection or use manual setup."
	case noHookPermission, hookMissing:
		words = "GitLab did not allow access to this project's hook. Give the connection token Maintainer access and api scope, then try again."
	case noHookConnection:
		words = "The GitLab connection no longer reaches this repository. Restore access in Integrations, then try again."
	case hookTestLimited:
		words = "GitLab limited webhook requests. Wait a moment and try again."
	case hookRejected:
		words = "GitLab refused the hook settings. Check that GitLab can reach the panel's HTTPS address, then try again."
	default:
		words = "GitLab did not answer. Check the connection in Integrations, then try again."
	}
	return authapi.ReasonError(connect.CodeFailedPrecondition, errors.New(words), code)
}

func (h *Handler) attemptGitLab(ctx context.Context, hookID string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// One worker and RPCs use this gate, so a list and create for the same
	// URL cannot race. Work committed while we call GitLab is picked up next.
	select {
	case h.gitLabGate <- struct{}{}:
		defer func() { <-h.gitLabGate }()
	case <-ctx.Done():
		return
	}
	var reg store.GitHookRegistration
	var hook store.GitHook
	now := h.now()
	err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		reg, err = tx.GitHookRegistration(ctx, hookID)
		if err != nil || !reg.Ready(now) || reg.Removing {
			return err
		}
		hook, err = tx.GetGitHook(ctx, hookID)
		if err != nil {
			return err
		}
		staged, _, err := tx.GitHookPendingSecret(ctx, hookID)
		if len(staged) > 0 {
			hook.Secret = staged
		}
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		h.cfg.Logger.WarnContext(ctx, "can't read the pending GitLab push hook")
		return
	}
	if !reg.Ready(now) {
		return
	}
	remoteID, reason := reg.RemoteID, ""
	if reg.OverlapUntil.UnixMilli() > 0 && !now.Before(reg.OverlapUntil) {
		reg.Attempts = store.MaxGitHookAttempts - 1
		reason = "gitlab_hook_overlap_ended"
	} else {
		remoteID, reason = h.syncGitLab(ctx, reg, hook)
	}
	// Let the database record the attempt even if GitLab's timeout fired.
	record, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := h.cfg.DB.Update(record, func(tx *store.Tx) error {
		return tx.FinishGitHookRegistration(record, reg, remoteID, reason, h.now())
	}); err != nil {
		h.cfg.Logger.WarnContext(ctx, "can't record the GitLab push hook's result")
	}
}

func (h *Handler) syncGitLab(ctx context.Context, reg store.GitHookRegistration, hook store.GitHook) (int64, string) {
	token, err := h.cfg.GitLabConnections.GitLabPushToken(ctx, reg)
	if err != nil || token == "" {
		return reg.RemoteID, noHookConnection
	}
	if !reg.Removing {
		info, err := h.cfg.GitLab.CheckToken(ctx, reg.InstanceURL, token)
		if err != nil {
			return reg.RemoteID, gitLabReason(err)
		}
		if !info.HasAPIScope() {
			return reg.RemoteID, GitLabHookScopeMissing
		}
	}
	remote, err := h.cfg.GitLab.FindProjectHook(ctx, reg.InstanceURL, token, reg.ProjectPath, reg.URL)
	if err != nil {
		// A project can be gone, or GitLab can mask missing access with a
		// 404. Keep the removal queued when we cannot distinguish them.
		return reg.RemoteID, gitLabReason(err)
	}
	if reg.Removing {
		if remote.ID == 0 {
			return 0, ""
		}
		if err := h.cfg.GitLab.DeleteProjectHook(ctx, reg.InstanceURL, token, reg.ProjectPath, remote.ID); err != nil {
			return remote.ID, gitLabReason(err)
		}
		return 0, ""
	}
	secret, err := h.cfg.Auth.GitHookRegistrationSecret(hook)
	if err != nil {
		return remote.ID, hookRejected
	}
	saved, err := h.cfg.GitLab.SaveProjectHook(ctx, reg.InstanceURL, token, reg.ProjectPath, reg.URL, secret, remote.ID)
	if err != nil {
		return remote.ID, gitLabReason(err)
	}
	return saved.ID, ""
}

// KeepGitLabHooks resumes unfinished registrations, rotations and removals.
func (h *Handler) KeepGitLabHooks(ctx context.Context) {
	if h.cfg.GitLabConnections == nil {
		return
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		var pending []store.GitHookRegistration
		err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			pending, err = tx.PendingGitHookRegistrations(ctx, h.now())
			return err
		})
		if err != nil && ctx.Err() == nil {
			h.cfg.Logger.WarnContext(ctx, "can't read pending GitLab push hooks")
		}
		for i := range pending {
			if ctx.Err() != nil {
				return
			}
			h.attemptGitLab(ctx, pending[i].HookID)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-h.gitLabWake:
		}
	}
}

func (h *Handler) wakeGitLab() {
	select {
	case h.gitLabWake <- struct{}{}:
	default:
	}
}

// TestGitHook requests a real GitLab delivery, which uses the normal receiver.
func (h *Handler) TestGitHook(ctx context.Context, req *connect.Request[dockwellv1.TestGitHookRequest]) (*connect.Response[dockwellv1.TestGitHookResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("sign in to test a GitLab push webhook"))
	}
	msg := req.Msg
	app, err := h.cfg.Services.Find(ctx, msg.GetId(), msg.GetProject(), msg.GetEnvironment())
	if err != nil {
		return nil, err
	}
	var reg store.GitHookRegistration
	err = h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		hook, err := tx.GitHookOf(ctx, app.ID)
		if err != nil {
			return err
		}
		reg, err = tx.GitHookRegistration(ctx, hook.ID)
		return err
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("there is no registered GitLab hook to test. Turn on deploy on push and wait for registration"), "gitlab_hook_not_registered")
	}
	if err != nil {
		return nil, h.internal(ctx, "reading the GitLab push hook", err)
	}
	if reg.Held {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("this GitLab webhook is on hold. Resume it before sending a test"), "gitlab_hook_held")
	}
	if !GitLabHookStatus(reg, nil).GetRegistered() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("there is no registered GitLab hook to test. Turn on deploy on push and wait for registration"), "gitlab_hook_not_registered")
	}
	token, err := h.cfg.GitLabConnections.GitLabPushToken(ctx, reg)
	if err != nil || token == "" {
		return nil, gitLabProblem(noHookConnection)
	}
	if err := h.cfg.GitLab.TestProjectHook(ctx, reg.InstanceURL, token, reg.ProjectPath, reg.RemoteID); err != nil {
		if gitLabReason(err) == hookMissing {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition, errors.New("the GitLab test endpoint is unavailable. Send a push to check the hook"), "gitlab_hook_test_unavailable")
		}
		return nil, gitLabProblem(gitLabReason(err))
	}
	client, _ := authapi.ClientFrom(ctx)
	err = h.cfg.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: h.now(), Actor: p.Actor(), Action: "git_hook.test",
			Subject: p.User.ID, Surface: client.Surface(p), Target: app.ID, Detail: "GitLab accepted a test delivery request",
		})
	})
	if err != nil {
		return nil, h.internal(ctx, "recording a GitLab hook test", err)
	}
	return connect.NewResponse(&dockwellv1.TestGitHookResponse{}), nil
}
