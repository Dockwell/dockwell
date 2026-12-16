// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/control/gitproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

const githubLinkStateTTL = 10 * time.Minute

// GitHubUserAuthResolver resolves a connected GitHub App for GitHub user
// identity authorization (implemented by *gitproviders.Handler).
type GitHubUserAuthResolver interface {
	ResolveGitHubUserAuth(ctx context.Context) (*gitproviders.GitHubUserAuthApp, error)
}

type pendingGitHubLink struct {
	userID      string
	sessionID   string
	redirectURI string
	expires     time.Time
}

// GetGitHubAccount returns the caller's linked GitHub identity (if any) and
// whether GitHub user linking is configured on the connected GitHub App.
func (h *Handler) GetGitHubAccount(ctx context.Context, _ *connect.Request[dockwellv1.GetGitHubAccountRequest]) (*connect.Response[dockwellv1.GetGitHubAccountResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || p.User.ID == "" {
		return nil, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	resp := &dockwellv1.GetGitHubAccountResponse{}
	var ident store.GitHubIdentity
	var found bool
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		ident, err = tx.GetGitHubIdentityByUser(ctx, p.User.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		return nil
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if found {
		resp.Identity = githubIdentityProto(ident)
	}
	if h.ghAuth != nil {
		if app, err := h.ghAuth.ResolveGitHubUserAuth(ctx); err == nil && app != nil {
			resp.LinkingAvailable = app.ClientID != "" && app.ClientSecret != "" && !app.CallbackMissing
			resp.AppSettingsUrl = app.SettingsURL
			if !resp.LinkingAvailable {
				resp.UnavailableReason = "The connected GitHub App needs a user-authorization callback and client secret before accounts can link."
			}
		} else {
			resp.UnavailableReason = "Connect a GitHub App in Settings, Integrations before linking a GitHub account."
		}
	} else {
		resp.UnavailableReason = "Connect a GitHub App in Settings, Integrations before linking a GitHub account."
	}
	return connect.NewResponse(resp), nil
}

// LinkGitHubAccount starts or completes linking the caller's Dockwell user to
// their numeric GitHub user ID via GitHub App user authorization (ADR 0139, section 6).
// Linking is always the user's own browser-session action.
func (h *Handler) LinkGitHubAccount(ctx context.Context, req *connect.Request[dockwellv1.LinkGitHubAccountRequest]) (*connect.Response[dockwellv1.LinkGitHubAccountResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || p.User.ID == "" || p.Session.ID == "" || p.Token != nil {
		return nil, authapi.ReasonError(connect.CodePermissionDenied,
			errors.New("linking a GitHub account requires signing in to the panel; API tokens cannot link an account"),
			authapi.ReasonNeedsSession)
	}
	if h.ghAuth == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("GitHub App integration is not configured on this server. Connect a GitHub App in Settings, Integrations first"),
			"no_github_app")
	}
	app, err := h.ghAuth.ResolveGitHubUserAuth(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if app == nil {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("no GitHub App is connected on this install. Connect a GitHub App in Settings, Integrations first"),
			"no_github_app")
	}
	if app.ClientID == "" || app.ClientSecret == "" || app.CallbackMissing {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			errors.New("the connected GitHub App is missing its user-authorization callback or client secret. An admin can add the callback URL on GitHub and save the client secret in Settings, Integrations"),
			"github_user_auth_unavailable")
	}

	code := strings.TrimSpace(req.Msg.GetCode())
	if code == "" {
		redirectURI := h.githubLinkCallbackURL(ctx, app)
		if redirectURI == "" || (!strings.HasPrefix(redirectURI, "https://") && !strings.HasPrefix(redirectURI, "http://")) {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
				errors.New("could not determine the panel address for GitHub's callback. Open the panel by its address or configure a panel domain"),
				"no_panel_address")
		}
		state := randomOAuthState()
		h.putGitHubLinkState(state, pendingGitHubLink{
			userID:      p.User.ID,
			sessionID:   p.Session.ID,
			redirectURI: redirectURI,
			expires:     h.now().Add(githubLinkStateTTL),
		})
		return connect.NewResponse(&dockwellv1.LinkGitHubAccountResponse{
			AuthorizeUrl: github.AuthorizeUserURL(app.WebBase, app.ClientID, redirectURI, state),
		}), nil
	}

	pending, ok := h.takeGitHubLinkState(req.Msg.GetState(), p.User.ID, p.Session.ID)
	if !ok {
		return nil, authapi.ReasonError(connect.CodePermissionDenied,
			errors.New("this GitHub authorization link isn't for your session, was already used, or expired after 10 minutes. Start linking again from your profile"),
			"github_state")
	}

	user, err := github.ExchangeUserCode(ctx, app.Client, app.WebBase, app.APIBase, app.ClientID, app.ClientSecret, code, pending.redirectURI)
	if err != nil {
		var ge *github.Error
		if errors.As(err, &ge) && ge.Status >= 500 {
			return nil, authapi.ReasonError(connect.CodeUnavailable,
				fmt.Errorf("GitHub could not verify your account right now: %s. Try again from your profile", ge.Error()),
				"github_unreachable")
		}
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("GitHub refused the user authorization code: %s. Try linking again from your profile", err.Error()),
			"github_refused")
	}

	now := h.now()
	ident := store.GitHubIdentity{
		UserID:       p.User.ID,
		GitHubUserID: user.ID,
		GitHubLogin:  user.Login,
		AppID:        app.AppResourceID,
		LinkedAt:     now,
		UpdatedAt:    now,
	}
	who := actorFrom(ctx)
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SetGitHubIdentity(ctx, ident); err != nil {
			return err
		}
		detail, _ := json.Marshal(map[string]any{
			"user_id":        ident.UserID,
			"github_user_id": ident.GitHubUserID,
			"github_login":   ident.GitHubLogin,
		})
		return tx.RecordEvent(ctx, store.Event{
			ID:      id.New(id.Event),
			At:      now,
			Actor:   who.Actor,
			Action:  ActionGitHubLinked,
			Subject: ident.UserID,
			Detail:  string(detail),
			Surface: who.Via,
		})
	}); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil, authapi.ReasonError(connect.CodeAlreadyExists,
				fmt.Errorf("GitHub account @%s is already linked to another Dockwell user. Unlink it from that user first", user.Login),
				"already_exists")
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	return connect.NewResponse(&dockwellv1.LinkGitHubAccountResponse{
		Identity: githubIdentityProto(ident),
	}), nil
}

// UnlinkGitHubAccount removes a Dockwell user's linked GitHub identity.
// A user may unlink their own account; an install admin may unlink any user's.
func (h *Handler) UnlinkGitHubAccount(ctx context.Context, req *connect.Request[dockwellv1.UnlinkGitHubAccountRequest]) (*connect.Response[dockwellv1.UnlinkGitHubAccountResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || p.User.ID == "" {
		return nil, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	targetUserID := strings.TrimSpace(req.Msg.GetUserId())
	if targetUserID == "" {
		targetUserID = p.User.ID
	}
	if targetUserID != p.User.ID {
		caller, hasCaller := place.CallerFrom(ctx)
		if !hasCaller || store.RoleRank(place.Holds(caller.Grants, place.Place{})) < store.RoleRank(store.RoleAdmin) {
			return nil, authapi.ReasonError(connect.CodePermissionDenied,
				errors.New("only an install administrator can unlink another user's GitHub account"),
				authapi.ReasonNeedsRole)
		}
	}
	who := actorFrom(ctx)
	now := h.now()
	var deleted bool
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		deleted, err = tx.DeleteGitHubIdentity(ctx, targetUserID)
		if err != nil || !deleted {
			return err
		}
		detail, _ := json.Marshal(map[string]any{"user_id": targetUserID})
		return tx.RecordEvent(ctx, store.Event{
			ID:      id.New(id.Event),
			At:      now,
			Actor:   who.Actor,
			Action:  ActionGitHubUnlinked,
			Subject: targetUserID,
			Detail:  string(detail),
			Surface: who.Via,
		})
	}); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&dockwellv1.UnlinkGitHubAccountResponse{}), nil
}

func (h *Handler) githubLinkCallbackURL(ctx context.Context, app *gitproviders.GitHubUserAuthApp) string {
	if app != nil && (strings.HasPrefix(app.CallbackURL, "https://") || strings.HasPrefix(app.CallbackURL, "http://")) {
		return app.CallbackURL
	}
	if client, ok := authapi.ClientFrom(ctx); ok && client.Site.Origin != "" {
		return strings.TrimRight(client.Site.Origin, "/") + "/profile/github/linked"
	}
	if h.panelURL != nil {
		if base := strings.TrimRight(strings.TrimSpace(h.panelURL()), "/"); base != "" {
			return base + "/profile/github/linked"
		}
	}
	if app != nil {
		return app.CallbackURL
	}
	return "/profile/github/linked"
}

func (h *Handler) putGitHubLinkState(state string, pending pendingGitHubLink) {
	now := h.now()
	h.oauthMu.Lock()
	defer h.oauthMu.Unlock()
	if h.oauthStates == nil {
		h.oauthStates = map[string]pendingGitHubLink{}
	}
	for k, v := range h.oauthStates {
		if !now.Before(v.expires) {
			delete(h.oauthStates, k)
		}
	}
	h.oauthStates[state] = pending
}

func (h *Handler) takeGitHubLinkState(state, userID, sessionID string) (pendingGitHubLink, bool) {
	if state == "" {
		return pendingGitHubLink{}, false
	}
	now := h.now()
	h.oauthMu.Lock()
	defer h.oauthMu.Unlock()
	p, ok := h.oauthStates[state]
	if !ok {
		return pendingGitHubLink{}, false
	}
	if p.userID != userID || p.sessionID != sessionID || !now.Before(p.expires) {
		if !now.Before(p.expires) {
			delete(h.oauthStates, state)
		}
		return pendingGitHubLink{}, false
	}
	delete(h.oauthStates, state)
	return p, true
}

func randomOAuthState() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func githubIdentityProto(ident store.GitHubIdentity) *dockwellv1.GitHubIdentity {
	return &dockwellv1.GitHubIdentity{
		UserId:       ident.UserID,
		GithubUserId: ident.GitHubUserID,
		GithubLogin:  ident.GitHubLogin,
		AppId:        ident.AppID,
		LinkedAt:     timestamppb.New(ident.LinkedAt),
	}
}

func unixMilliTime(ms int64) time.Time {
	return time.UnixMilli(ms).UTC()
}
