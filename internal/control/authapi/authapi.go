// SPDX-License-Identifier: AGPL-3.0-only

// Package authapi serves dockwell.v1.AuthService and guards the rest of the
// API listener: Guard checks the host and origin of every request, and
// Interceptor requires a session for every procedure that isn't public.
package authapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/store"
)

// Config configures a Handler.
type Config struct {
	Auth   *auth.Service
	Logger *slog.Logger
	// ControlServer returns the control server as the fleet sees it, for the
	// claim screen and the sign-in screen. Optional.
	ControlServer func() *dockwellv1.Server
	// PublicAddress is this server's public IP address, such as
	// "203.0.113.7", for pointing a domain at. Empty when it isn't known.
	PublicAddress string
	// ClaimCommand prints a new claim link on the control server, such as
	// "sudo dockwell claim". Empty leaves the panel to say "dockwell claim".
	ClaimCommand string
	// RecoverCommand prints a one-time sign-in link on the control server, such
	// as "sudo dockwell recover", for the owner. GetAuthState adds --user for
	// anyone else. Empty leaves it "dockwell recover" (#801).
	RecoverCommand string
}

// Handler implements AuthService.
type Handler struct {
	auth           *auth.Service
	logger         *slog.Logger
	controlServer  func() *dockwellv1.Server
	publicAddress  string
	claimCommand   string
	recoverCommand string
}

var _ dockwellv1connect.AuthServiceHandler = (*Handler)(nil)

// New returns a Handler.
func New(cfg Config) *Handler {
	if cfg.ControlServer == nil {
		cfg.ControlServer = func() *dockwellv1.Server { return nil }
	}
	return &Handler{auth: cfg.Auth, logger: cfg.Logger, controlServer: cfg.ControlServer, publicAddress: cfg.PublicAddress, claimCommand: cfg.ClaimCommand, recoverCommand: cfg.RecoverCommand}
}

func (h *Handler) client(ctx context.Context) (auth.Client, error) {
	c, ok := ClientFrom(ctx)
	if !ok {
		return auth.Client{}, connect.NewError(connect.CodeInternal, errors.New("the request didn't pass the API guard"))
	}
	return c, nil
}

// principal returns the signed-in user behind a call. AuthService and
// TokenService need a session, so it refuses an API token, as Interceptor
// already has.
func principal(ctx context.Context) (auth.Principal, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return auth.Principal{}, ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, ReasonUnauthenticated)
	}
	if p.Token != nil {
		return auth.Principal{}, ReasonError(connect.CodePermissionDenied, auth.ErrNeedsSession, ReasonNeedsSession)
	}
	return p, nil
}

// GetAuthState describes the install and this request's session.
func (h *Handler) GetAuthState(ctx context.Context, _ *connect.Request[dockwellv1.GetAuthStateRequest]) (*connect.Response[dockwellv1.GetAuthStateResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	claimed, err := h.auth.Claimed(ctx)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	msg := &dockwellv1.GetAuthStateResponse{
		Claimed: claimed,
		RpId:    client.Site.RPID,
		Domain:  h.auth.Sites().Domain,
	}
	if srv := h.controlServer(); srv != nil {
		msg.ServerName = srv.GetName()
	}
	if msg.InstallName, err = h.auth.InstallName(ctx); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	if !claimed {
		msg.ClaimCommand = h.claimCommand
	}
	// The providers that sign people in here, on the panel's own domain (ADR 0095).
	// One that can't be read leaves the rest of signing in as it is: a passkey still
	// works (#646's review, M3).
	msg.ProviderRedirect = h.auth.ProviderRedirect(client)
	providers, err := h.auth.SignInProviders(ctx, client)
	if err != nil {
		h.logger.WarnContext(ctx, "can't read the sign-in providers, so the sign-in page offers none; passkeys and codes work as before",
			slog.Any("error", err))
	}
	for i := range providers {
		msg.Providers = append(msg.Providers, &dockwellv1.SignInProvider{Id: providers[i].ID, DisplayName: providers[i].Label()})
	}
	res := connect.NewResponse(msg)
	if p, ok := PrincipalFrom(ctx); ok {
		msg.User = userProto(p.User)
		msg.SessionId = p.Session.ID
		msg.SignInMethod = methodProto(p.Session.Method)
		// Their own way back in, never anyone else's, and only from a session (#801).
		if claimed && p.Token == nil && p.Session.ID != "" {
			msg.RecoverCommand = h.recoverFor(p.User)
		}
		// What they hold, for the panel to offer only what they may do (ADR 0059).
		grants, err := h.auth.Grants(ctx, p)
		if err != nil {
			return nil, h.rpcError(ctx, err)
		}
		for _, g := range grants {
			msg.Grants = append(msg.Grants, &dockwellv1.RoleGrant{ProjectId: g.ProjectID, Role: RoleProto(g.Role)})
		}
	} else if req, ok := ctx.Value(requestKey{}).(request); ok && req.token != "" && !sessionUnchecked(ctx) {
		// A cookie for a session that ended: clear it. One that couldn't be
		// checked stays, as its session may still work.
		res.Header().Add("Set-Cookie", client.Site.ClearCookie().String())
	}
	return res, nil
}

// CheckClaim checks a claim link and describes the server it claims.
func (h *Handler) CheckClaim(ctx context.Context, req *connect.Request[dockwellv1.CheckClaimRequest]) (*connect.Response[dockwellv1.CheckClaimResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	expires, err := h.auth.CheckClaim(ctx, client, req.Msg.GetToken())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.CheckClaimResponse{
		Server:        h.controlServer(),
		PublicAddress: h.publicAddress,
		ExpireTime:    timestamppb.New(expires),
	}), nil
}

// BeginClaim starts creating the owner's passkey.
func (h *Handler) BeginClaim(ctx context.Context, req *connect.Request[dockwellv1.BeginClaimRequest]) (*connect.Response[dockwellv1.BeginClaimResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	cer, err := h.auth.BeginClaim(ctx, client, m.GetToken(), m.GetName(), m.GetEmail())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.BeginClaimResponse{CeremonyId: cer.ID, OptionsJson: string(cer.Options)}), nil
}

// FinishClaim creates the owner and signs them in.
func (h *Handler) FinishClaim(ctx context.Context, req *connect.Request[dockwellv1.FinishClaimRequest]) (*connect.Response[dockwellv1.FinishClaimResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	signedIn, err := h.auth.FinishClaim(ctx, client, m.GetCeremonyId(), m.GetToken(), []byte(m.GetCredentialJson()), m.GetPasskeyName())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return withCookie(connect.NewResponse(&dockwellv1.FinishClaimResponse{User: userProto(signedIn.User)}), client.Site, signedIn)
}

// BeginPasskeySignIn starts a passkey sign-in.
func (h *Handler) BeginPasskeySignIn(ctx context.Context, _ *connect.Request[dockwellv1.BeginPasskeySignInRequest]) (*connect.Response[dockwellv1.BeginPasskeySignInResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	cer, err := h.auth.BeginSignIn(ctx, client)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.BeginPasskeySignInResponse{CeremonyId: cer.ID, OptionsJson: string(cer.Options)}), nil
}

// FinishPasskeySignIn signs in with a passkey.
func (h *Handler) FinishPasskeySignIn(ctx context.Context, req *connect.Request[dockwellv1.FinishPasskeySignInRequest]) (*connect.Response[dockwellv1.FinishPasskeySignInResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	signedIn, err := h.auth.FinishSignIn(ctx, client, req.Msg.GetCeremonyId(), []byte(req.Msg.GetCredentialJson()))
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return withCookie(connect.NewResponse(&dockwellv1.FinishPasskeySignInResponse{User: userProto(signedIn.User)}), client.Site, signedIn)
}

// BeginProviderSignIn starts signing in with a provider, and sets the cookie the
// provider's way back is checked against (ADR 0095).
func (h *Handler) BeginProviderSignIn(ctx context.Context, req *connect.Request[dockwellv1.BeginProviderSignInRequest]) (*connect.Response[dockwellv1.BeginProviderSignInResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	target, flow, err := h.auth.BeginProviderSignIn(ctx, client, req.Msg.GetProvider())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	res := connect.NewResponse(&dockwellv1.BeginProviderSignInResponse{Url: target})
	res.Header().Add("Set-Cookie", flowCookie(flow, int(auth.ProviderFlowTTL/time.Second)).String())
	return res, nil
}

// flowCookie carries a sign-in's flow to the provider and back: HttpOnly, Secure,
// and SameSite=Lax, as the provider's top-level redirect brings it back.
func flowCookie(flow string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: auth.ProviderFlowCookie, Value: flow, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	}
}

// SignInWithCode signs in with an authenticator or recovery code.
func (h *Handler) SignInWithCode(ctx context.Context, req *connect.Request[dockwellv1.SignInWithCodeRequest]) (*connect.Response[dockwellv1.SignInWithCodeResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	out, err := h.auth.SignInWithCode(ctx, client, req.Msg.GetEmail(), req.Msg.GetCode())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return withCookie(connect.NewResponse(&dockwellv1.SignInWithCodeResponse{
		User:              userProto(out.User),
		UsedRecoveryCode:  out.UsedRecoveryCode,
		RecoveryCodesLeft: int32(out.RecoveryCodesLeft), //nolint:gosec // at most ten
	}), client.Site, out.SignedIn)
}

// SignInWithLink signs in with a link from dockwell recover.
func (h *Handler) SignInWithLink(ctx context.Context, req *connect.Request[dockwellv1.SignInWithLinkRequest]) (*connect.Response[dockwellv1.SignInWithLinkResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	signedIn, err := h.auth.SignInWithLink(ctx, client, req.Msg.GetToken())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return withCookie(connect.NewResponse(&dockwellv1.SignInWithLinkResponse{User: userProto(signedIn.User)}), client.Site, signedIn)
}

// SignOut ends this session and clears its cookie.
func (h *Handler) SignOut(ctx context.Context, _ *connect.Request[dockwellv1.SignOutRequest]) (*connect.Response[dockwellv1.SignOutResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.SignOut(ctx, p); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	res := connect.NewResponse(&dockwellv1.SignOutResponse{})
	res.Header().Add("Set-Cookie", client.Site.ClearCookie().String())
	return res, nil
}

// ListSessions lists the caller's sessions.
func (h *Handler) ListSessions(ctx context.Context, _ *connect.Request[dockwellv1.ListSessionsRequest]) (*connect.Response[dockwellv1.ListSessionsResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	all, err := h.auth.ListSessions(ctx, p)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	out := make([]*dockwellv1.Session, 0, len(all))
	for i := range all {
		s := &all[i]
		out = append(out, &dockwellv1.Session{
			Id:           s.ID,
			UserAgent:    s.UserAgent,
			Address:      s.LastIP,
			CreateTime:   timestamppb.New(s.CreatedAt),
			LastSeenTime: timestamppb.New(s.LastSeenAt),
			ExpireTime:   timestamppb.New(auth.SessionEnd(*s)),
			Current:      s.ID == p.Session.ID,
			SignInMethod: methodProto(s.Method),
			RpId:         s.RPID,
		})
	}
	return connect.NewResponse(&dockwellv1.ListSessionsResponse{Sessions: out}), nil
}

// RevokeSession ends one of the caller's sessions. Revoking the current one
// also clears its cookie.
func (h *Handler) RevokeSession(ctx context.Context, req *connect.Request[dockwellv1.RevokeSessionRequest]) (*connect.Response[dockwellv1.RevokeSessionResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.RevokeSession(ctx, p, req.Msg.GetId()); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	res := connect.NewResponse(&dockwellv1.RevokeSessionResponse{})
	if req.Msg.GetId() == p.Session.ID {
		res.Header().Add("Set-Cookie", client.Site.ClearCookie().String())
	}
	return res, nil
}

// RevokeOtherSessions ends the caller's other sessions.
func (h *Handler) RevokeOtherSessions(ctx context.Context, _ *connect.Request[dockwellv1.RevokeOtherSessionsRequest]) (*connect.Response[dockwellv1.RevokeOtherSessionsResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	n, err := h.auth.RevokeOtherSessions(ctx, p)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.RevokeOtherSessionsResponse{Revoked: int32(n)}), nil //nolint:gosec // a count of sessions
}

// ListPasskeys lists the caller's passkeys.
func (h *Handler) ListPasskeys(ctx context.Context, _ *connect.Request[dockwellv1.ListPasskeysRequest]) (*connect.Response[dockwellv1.ListPasskeysResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	all, err := h.auth.ListPasskeys(ctx, p)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	out := make([]*dockwellv1.Passkey, 0, len(all))
	for i := range all {
		out = append(out, passkeyProto(&all[i]))
	}
	return connect.NewResponse(&dockwellv1.ListPasskeysResponse{Passkeys: out}), nil
}

// BeginAddPasskey starts adding a passkey for this address.
func (h *Handler) BeginAddPasskey(ctx context.Context, req *connect.Request[dockwellv1.BeginAddPasskeyRequest]) (*connect.Response[dockwellv1.BeginAddPasskeyResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	cer, err := h.auth.BeginAddPasskey(ctx, client, p, req.Msg.GetProof())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.BeginAddPasskeyResponse{CeremonyId: cer.ID, OptionsJson: string(cer.Options)}), nil
}

// BeginStepUp starts confirming an action with a passkey.
func (h *Handler) BeginStepUp(ctx context.Context, req *connect.Request[dockwellv1.BeginStepUpRequest]) (*connect.Response[dockwellv1.BeginStepUpResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	action, ok := stepUpActions[req.Msg.GetAction()]
	if !ok {
		return nil, Invalid(errors.New("say which action the passkey confirms, such as revealing a secret"))
	}
	cer, err := h.auth.BeginStepUp(ctx, client, p, action, req.Msg.GetTarget())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.BeginStepUpResponse{CeremonyId: cer.ID, OptionsJson: string(cer.Options)}), nil
}

var stepUpActions = map[dockwellv1.StepUpAction]auth.StepUpAction{
	dockwellv1.StepUpAction_STEP_UP_ACTION_CONTROL_BACKUP_DESTINATION:            auth.StepUpControlBackupDestination,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CONTROL_BACKUP_SHOW_PASSPHRASE:        auth.StepUpControlBackupShow,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CONTROL_BACKUP_SET_PASSPHRASE:         auth.StepUpControlBackupSet,
	dockwellv1.StepUpAction_STEP_UP_ACTION_START_CONTROL_MOVE:                    auth.StepUpStartControlMove,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CONFIRM_CONTROL_MOVE:                  auth.StepUpConfirmControlMove,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REVEAL_SECRET:                         auth.StepUpRevealSecret,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ADD_PASSKEY:                           auth.StepUpAddPasskey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REMOVE_PASSKEY:                        auth.StepUpRemovePasskey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SET_UP_CODES:                          auth.StepUpSetUpCodes,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DISABLE_CODES:                         auth.StepUpDisableCodes,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REGENERATE_RECOVERY_CODES:             auth.StepUpRecoveryCodes,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CREATE_TOKEN:                          auth.StepUpCreateToken,
	dockwellv1.StepUpAction_STEP_UP_ACTION_APPLY_ROOT_CHANGE:                     auth.StepUpApplyRootChange,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SAVE_WAY_BACK_IN:                      auth.StepUpSaveWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CREATE_GIT_HOOK:                       auth.StepUpCreateGitHook,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ROTATE_GIT_HOOK:                       auth.StepUpRotateGitHook,
	dockwellv1.StepUpAction_STEP_UP_ACTION_WIDEN_GIT_HOOK:                        auth.StepUpWidenGitHook,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CONNECT_GITHUB_APP:                    auth.StepUpConnectGitHubApp,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ROTATE_GITHUB_APP:                     auth.StepUpRotateGitHubApp,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REMOVE_GITHUB_APP:                     auth.StepUpRemoveGitHubApp,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CREATE_GIT_DEPLOY_KEY:                 auth.StepUpCreateGitDeployKey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ROTATE_GIT_DEPLOY_KEY:                 auth.StepUpRotateGitDeployKey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DELETE_GIT_DEPLOY_KEY:                 auth.StepUpDeleteGitDeployKey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ACCEPT_GIT_HOST_KEY:                   auth.StepUpAcceptGitHostKey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_EDIT_SSH_KEY:                          auth.StepUpEditSSHKey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DISCONNECT_SSH_SESSION:                auth.StepUpDisconnectSSHSession,
	dockwellv1.StepUpAction_STEP_UP_ACTION_BAN_FAIL2BAN_ADDRESS:                  auth.StepUpBanFail2banAddress,
	dockwellv1.StepUpAction_STEP_UP_ACTION_BAN_SSH_ADDRESS:                       auth.StepUpBanSSHAddress,
	dockwellv1.StepUpAction_STEP_UP_ACTION_END_PROCESS:                           auth.StepUpEndProcess,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ACCEPT_TERMINAL_JOIN:                  auth.StepUpAcceptTerminalJoin,
	dockwellv1.StepUpAction_STEP_UP_ACTION_INVITE_TERMINAL_JOIN:                  auth.StepUpInviteTerminalJoin,
	dockwellv1.StepUpAction_STEP_UP_ACTION_OPEN_TERMINAL:                         auth.StepUpOpenTerminal,
	dockwellv1.StepUpAction_STEP_UP_ACTION_APPLY_HOST_TOOLBOX:                    auth.StepUpApplyHostToolbox,
	dockwellv1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE:                        auth.StepUpApproveChange,
	dockwellv1.StepUpAction_STEP_UP_ACTION_MAKE_WAY_BACK_IN:                      auth.StepUpMakeWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_MOVE_WAY_BACK_IN:                      auth.StepUpMoveWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DELETE_WAY_BACK_IN:                    auth.StepUpDeleteWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_RESTORE_WAY_BACK_IN:                   auth.StepUpRestoreWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_COMPRESS_WAY_BACK_IN:                  auth.StepUpCompressWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_EXTRACT_WAY_BACK_IN:                   auth.StepUpExtractWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CHANGE_FILE_ACCESS:                    auth.StepUpChangeFileAccess,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_WAY_BACK_IN:                  auth.StepUpDownloadWayBackIn,
	dockwellv1.StepUpAction_STEP_UP_ACTION_INVITE:                                auth.StepUpInvite,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CHANGE_ROLE:                           auth.StepUpChangeRole,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REMOVE_MEMBER:                         auth.StepUpRemoveMember,
	dockwellv1.StepUpAction_STEP_UP_ACTION_TRANSFER_OWNERSHIP:                    auth.StepUpTransferOwnership,
	dockwellv1.StepUpAction_STEP_UP_ACTION_ADD_SERVER:                            auth.StepUpAddServer,
	dockwellv1.StepUpAction_STEP_UP_ACTION_OPEN_SERVICE:                          auth.StepUpOpenService,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SET_UP_CATALOG_INSTALL:                auth.StepUpSetUpCatalogInstall,
	dockwellv1.StepUpAction_STEP_UP_ACTION_RESET_CATALOG_OWNER_PASSWORD:          auth.StepUpResetCatalogOwnerPassword,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REVEAL_CATALOG_OWNER_PENDING_PASSWORD: auth.StepUpRevealCatalogOwnerPendingPassword,
	dockwellv1.StepUpAction_STEP_UP_ACTION_KEEP_CATALOG_OWNER_PASSWORD:           auth.StepUpKeepCatalogOwnerPassword,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SET_PANEL_DOMAIN:                      auth.StepUpSetPanelDomain,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SIGN_IN_ON_PANEL_DOMAIN:               auth.StepUpSignInOnPanelDomain,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SET_STEP_UP_POLICY:                    auth.StepUpSetPolicy,
	dockwellv1.StepUpAction_STEP_UP_ACTION_SET_STEP_UP_FLOOR:                     auth.StepUpSetFloor,
	dockwellv1.StepUpAction_STEP_UP_ACTION_LINK_PROVIDER:                         auth.StepUpLinkProvider,
	dockwellv1.StepUpAction_STEP_UP_ACTION_CHANGE_EMAIL:                          auth.StepUpChangeEmail,
	dockwellv1.StepUpAction_STEP_UP_ACTION_REVEAL_SERVICE_VALUE:                  auth.StepUpRevealServiceValue,
	dockwellv1.StepUpAction_STEP_UP_ACTION_RESUME_DNS_WORK:                       auth.StepUpResumeDNSWork,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_CERTIFICATE_KEY:              auth.StepUpDownloadCertificateKey,
	dockwellv1.StepUpAction_STEP_UP_ACTION_APPROVE_FORK_PREVIEW:                  auth.StepUpApproveForkPreview,
	dockwellv1.StepUpAction_STEP_UP_ACTION_DOWNLOAD_BACKUP:                       auth.StepUpDownloadBackup,
}

// GetStepUpPolicy says how often you're asked for your passkey again.
func (h *Handler) GetStepUpPolicy(ctx context.Context, _ *connect.Request[dockwellv1.GetStepUpPolicyRequest]) (*connect.Response[dockwellv1.GetStepUpPolicyResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	c, err := h.auth.GetStepUpPolicy(ctx, p)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.GetStepUpPolicyResponse{Choice: stepUpChoiceProto(c)}), nil
}

// SetStepUpPolicy chooses how often you're asked for your passkey again.
func (h *Handler) SetStepUpPolicy(ctx context.Context, req *connect.Request[dockwellv1.SetStepUpPolicyRequest]) (*connect.Response[dockwellv1.SetStepUpPolicyResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	c, err := h.auth.SetStepUpPolicy(ctx, client, p, StepUpPolicyOf(req.Msg.GetPolicy()), req.Msg.GetProof())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.SetStepUpPolicyResponse{Choice: stepUpChoiceProto(c)}), nil
}

// UpdateProfile changes the caller's own name, email or time zone (#801, #834).
func (h *Handler) UpdateProfile(ctx context.Context, req *connect.Request[dockwellv1.UpdateProfileRequest]) (*connect.Response[dockwellv1.UpdateProfileResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	u, err := h.auth.UpdateProfile(ctx, client, p, req.Msg.Name, req.Msg.Email, req.Msg.TimeZone, req.Msg.GetProof())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.UpdateProfileResponse{User: userProto(u)}), nil
}

// StepUpPolicyProto is a choice of how often a passkey is asked for, as the API
// names it.
func StepUpPolicyProto(p auth.StepUpPolicy) dockwellv1.StepUpPolicy {
	switch p {
	case auth.AskEachTime:
		return dockwellv1.StepUpPolicy_STEP_UP_POLICY_EACH_TIME
	case auth.AskHourly:
		return dockwellv1.StepUpPolicy_STEP_UP_POLICY_HOURLY
	case auth.AskAtSignIn:
		return dockwellv1.StepUpPolicy_STEP_UP_POLICY_AT_SIGN_IN
	}
	return dockwellv1.StepUpPolicy_STEP_UP_POLICY_UNSPECIFIED
}

// StepUpPolicyOf is the choice the API names, or none Dockwell knows, which
// the auth package refuses.
func StepUpPolicyOf(p dockwellv1.StepUpPolicy) auth.StepUpPolicy {
	switch p {
	case dockwellv1.StepUpPolicy_STEP_UP_POLICY_EACH_TIME:
		return auth.AskEachTime
	case dockwellv1.StepUpPolicy_STEP_UP_POLICY_HOURLY:
		return auth.AskHourly
	case dockwellv1.StepUpPolicy_STEP_UP_POLICY_AT_SIGN_IN:
		return auth.AskAtSignIn
	case dockwellv1.StepUpPolicy_STEP_UP_POLICY_UNSPECIFIED:
		return ""
	}
	return ""
}

func stepUpChoiceProto(c auth.StepUpChoice) *dockwellv1.StepUpChoice {
	out := &dockwellv1.StepUpChoice{
		Policy:    StepUpPolicyProto(c.Policy),
		Floor:     StepUpPolicyProto(c.Floor),
		Effective: StepUpPolicyProto(c.Effective),
	}
	if c.Cover != nil {
		out.CoverTime, out.CoverExpireTime = timestamppb.New(c.Cover.Since), timestamppb.New(c.Cover.Until)
		out.CoverAtSignIn = c.Cover.AtSignIn
	}
	return out
}

// FinishStepUp checks the passkey's answer and returns a proof.
func (h *Handler) FinishStepUp(ctx context.Context, req *connect.Request[dockwellv1.FinishStepUpRequest]) (*connect.Response[dockwellv1.FinishStepUpResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	up, err := h.auth.FinishStepUp(ctx, client, p, req.Msg.GetCeremonyId(), []byte(req.Msg.GetCredentialJson()))
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.FinishStepUpResponse{Proof: up.Proof, ExpireTime: timestamppb.New(up.Expires)}), nil
}

// FinishAddPasskey saves a new passkey.
func (h *Handler) FinishAddPasskey(ctx context.Context, req *connect.Request[dockwellv1.FinishAddPasskeyRequest]) (*connect.Response[dockwellv1.FinishAddPasskeyResponse], error) {
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	m := req.Msg
	pk, err := h.auth.FinishAddPasskey(ctx, client, p, m.GetCeremonyId(), []byte(m.GetCredentialJson()), m.GetName())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.FinishAddPasskeyResponse{Passkey: passkeyProto(&pk)}), nil
}

// RemovePasskey removes a passkey.
func (h *Handler) RemovePasskey(ctx context.Context, req *connect.Request[dockwellv1.RemovePasskeyRequest]) (*connect.Response[dockwellv1.RemovePasskeyResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.RemovePasskey(ctx, p, req.Msg.GetId(), req.Msg.GetProof()); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.RemovePasskeyResponse{}), nil
}

// ListProviderLinks lists your accounts at sign-in providers.
func (h *Handler) ListProviderLinks(ctx context.Context, _ *connect.Request[dockwellv1.ListProviderLinksRequest]) (*connect.Response[dockwellv1.ListProviderLinksResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	links, err := h.auth.ListProviderLinks(ctx, p)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	out := &dockwellv1.ListProviderLinksResponse{}
	for i := range links {
		l := &links[i]
		link := &dockwellv1.ProviderLink{
			Id: l.ID, ProviderId: l.ProviderID, ProviderName: l.Provider, Account: l.Account,
			CreateTime: timestamppb.New(l.CreatedAt), State: linkStateProto(l.State), Here: l.Here,
		}
		if l.LastUsedAt != nil {
			link.LastUsedTime = timestamppb.New(*l.LastUsedAt)
		}
		out.Links = append(out.Links, link)
	}
	return connect.NewResponse(out), nil
}

func linkStateProto(s auth.LinkState) dockwellv1.ProviderLinkState {
	switch s {
	case auth.LinkWorks:
		return dockwellv1.ProviderLinkState_PROVIDER_LINK_STATE_WORKS
	case auth.LinkProviderOff:
		return dockwellv1.ProviderLinkState_PROVIDER_LINK_STATE_PROVIDER_OFF
	case auth.LinkIssuerMoved:
		return dockwellv1.ProviderLinkState_PROVIDER_LINK_STATE_ISSUER_MOVED
	}
	return dockwellv1.ProviderLinkState_PROVIDER_LINK_STATE_UNSPECIFIED
}

// BeginLinkProvider starts linking an account at a provider, with a passkey's
// proof, and sets the cookie the provider's way back is checked against.
func (h *Handler) BeginLinkProvider(ctx context.Context, req *connect.Request[dockwellv1.BeginLinkProviderRequest]) (*connect.Response[dockwellv1.BeginLinkProviderResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	client, err := h.client(ctx)
	if err != nil {
		return nil, err
	}
	target, flow, err := h.auth.BeginLinkProvider(ctx, client, p, req.Msg.GetProvider(), req.Msg.GetProof())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	res := connect.NewResponse(&dockwellv1.BeginLinkProviderResponse{Url: target})
	res.Header().Add("Set-Cookie", flowCookie(flow, int(auth.ProviderFlowTTL/time.Second)).String())
	return res, nil
}

// DeleteProviderLink unlinks one of your accounts at a provider.
func (h *Handler) DeleteProviderLink(ctx context.Context, req *connect.Request[dockwellv1.DeleteProviderLinkRequest]) (*connect.Response[dockwellv1.DeleteProviderLinkResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.DeleteProviderLink(ctx, p, req.Msg.GetId()); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.DeleteProviderLinkResponse{}), nil
}

// GetTotp describes code sign-in.
func (h *Handler) GetTotp(ctx context.Context, _ *connect.Request[dockwellv1.GetTotpRequest]) (*connect.Response[dockwellv1.GetTotpResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	st, err := h.auth.TOTP(ctx, p)
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	t := &dockwellv1.Totp{
		Enabled:           st.Enabled,
		RecoveryCodesLeft: int32(st.RecoveryCodesLeft), //nolint:gosec // at most ten
		FailedAttempts:    int32(st.FailedAttempts),    //nolint:gosec // a small count
	}
	if st.LockedAt != nil {
		t.LockTime = timestamppb.New(*st.LockedAt)
	}
	return connect.NewResponse(&dockwellv1.GetTotpResponse{Totp: t}), nil
}

// BeginTotpSetup makes a new authenticator secret.
func (h *Handler) BeginTotpSetup(ctx context.Context, req *connect.Request[dockwellv1.BeginTotpSetupRequest]) (*connect.Response[dockwellv1.BeginTotpSetupResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	setup, err := h.auth.BeginTOTP(ctx, p, req.Msg.GetProof())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.BeginTotpSetupResponse{Secret: setup.Secret, Uri: setup.URI}), nil
}

// ConfirmTotpSetup turns code sign-in on.
func (h *Handler) ConfirmTotpSetup(ctx context.Context, req *connect.Request[dockwellv1.ConfirmTotpSetupRequest]) (*connect.Response[dockwellv1.ConfirmTotpSetupResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := h.auth.ConfirmTOTP(ctx, p, req.Msg.GetCode())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.ConfirmTotpSetupResponse{RecoveryCodes: codes}), nil
}

// CancelTotpSetup forgets the setup this session began.
func (h *Handler) CancelTotpSetup(ctx context.Context, _ *connect.Request[dockwellv1.CancelTotpSetupRequest]) (*connect.Response[dockwellv1.CancelTotpSetupResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.CancelTOTP(ctx, p); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.CancelTotpSetupResponse{}), nil
}

// DisableTotp turns code sign-in off.
func (h *Handler) DisableTotp(ctx context.Context, req *connect.Request[dockwellv1.DisableTotpRequest]) (*connect.Response[dockwellv1.DisableTotpResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.DisableTOTP(ctx, p, req.Msg.GetProof()); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.DisableTotpResponse{}), nil
}

// RegenerateRecoveryCodes replaces the recovery codes.
func (h *Handler) RegenerateRecoveryCodes(ctx context.Context, req *connect.Request[dockwellv1.RegenerateRecoveryCodesRequest]) (*connect.Response[dockwellv1.RegenerateRecoveryCodesResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := h.auth.RegenerateRecoveryCodes(ctx, p, req.Msg.GetProof())
	if err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.RegenerateRecoveryCodesResponse{RecoveryCodes: codes}), nil
}

// UnlockCodeSignIn lifts a lock on code sign-in.
func (h *Handler) UnlockCodeSignIn(ctx context.Context, _ *connect.Request[dockwellv1.UnlockCodeSignInRequest]) (*connect.Response[dockwellv1.UnlockCodeSignInResponse], error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := h.auth.UnlockCodes(ctx, p); err != nil {
		return nil, h.rpcError(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.UnlockCodeSignInResponse{}), nil
}

// withCookie sets the new session's cookie on res.
func withCookie[T any](res *connect.Response[T], site auth.Site, s auth.SignedIn) (*connect.Response[T], error) {
	cookie, err := s.Cookie(site)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	res.Header().Add("Set-Cookie", cookie)
	return res, nil
}

// ReasonKey is the error metadata key that names why a call failed, such as
// "code_rejected", so clients can explain it in their own words and
// language. The message says the same in English. AuthService's errors
// carry one, and so does every call refused for want of a session.
const ReasonKey = "Dockwell-Error"

// Reasons for refusing a call on any service of the API listener.
const (
	// ReasonUnauthenticated: the call needs a session and came with none.
	ReasonUnauthenticated = "unauthenticated"
	// ReasonSessionEnded: the call came with a session cookie, but the
	// session ended (signed out, revoked, idle, too old, or made on another
	// address), or a stream's session ended while it was open.
	ReasonSessionEnded = "session_ended"
	// ReasonOrigin: a browser sent the call from another origin, or a write
	// with a session cookie didn't say it came from the panel.
	ReasonOrigin = "origin"
	// ReasonMisdirected: the call was for a host the panel doesn't answer on.
	ReasonMisdirected = "misdirected"
	// ReasonTwoSessions: a request on localhost carried the session cookie twice,
	// as only a page on another origin under localhost could make it (ADR 0061).
	ReasonTwoSessions = "two_sessions"
	// ReasonUnavailable: the session or API token couldn't be checked just
	// now.
	ReasonUnavailable = "unavailable"
	// ReasonTokenRejected: the call came with an API token that is unknown,
	// revoked or expired, or a stream's token stopped working while it was
	// open.
	ReasonTokenRejected = "token_rejected"
	// ReasonTokenScope: the call came with a read-only API token, and makes
	// changes.
	ReasonTokenScope = "token_scope"
	// ReasonTokenLogs: the call reads logs, and came with an API token made
	// without the grant to.
	ReasonTokenLogs = "token_logs"
	// ReasonNeedsSession: the call came with an API token, and no token may
	// make it: it is destructive, or manages sign-in or tokens.
	ReasonNeedsSession = "needs_session"
	// ReasonNeedsRole: the call needs a role the caller doesn't hold, or for
	// an API token, its maker doesn't (ADR 0049).
	ReasonNeedsRole = "needs_role"
	// ReasonTokenPlaces: the call is the install's own, and the API token is
	// narrowed to projects, so it reaches none of it (ADR 0071).
	ReasonTokenPlaces = "token_places"
	// ReasonNeedsStepUp: the call needs a fresh passkey assertion for it,
	// from FinishStepUp, and its proof is missing, used, expired, or for
	// something else.
	ReasonNeedsStepUp = "needs_step_up"
	// ReasonNeedsFreshSignIn refuses adding a passkey that no passkey for
	// this address can confirm, in a session not signed in just now. Sign
	// in again, then add it.
	ReasonNeedsFreshSignIn = "needs_fresh_sign_in"
	// ReasonAgentOutdated: the server's agent is older than the control plane,
	// and doesn't know what the call asks of it. Run the install script on the
	// server again to update it.
	ReasonAgentOutdated = "agent_outdated"
)

// ReasonError is a Connect error that names its reason under ReasonKey.
func ReasonError(code connect.Code, err error, reason string) *connect.Error {
	cerr := connect.NewError(code, err)
	cerr.Meta().Set(ReasonKey, reason)
	return cerr
}

// StepUpRefused is how the API answers an action that neither a step-up's proof
// nor the session's cover confirmed (ADR 0075): needs_step_up, or needs_session
// for a call with an API token. Anything else, such as a store that can't be
// read, refuses it for now, with no detail.
func StepUpRefused(err error) *connect.Error {
	switch {
	case errors.Is(err, auth.ErrNeedsSession):
		return ReasonError(connect.CodePermissionDenied, auth.ErrNeedsSession, ReasonNeedsSession)
	case errors.Is(err, auth.ErrNeedsStepUp):
		return ReasonError(connect.CodePermissionDenied, auth.ErrNeedsStepUp, ReasonNeedsStepUp)
	}
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr
	}
	return connect.NewError(connect.CodeUnavailable, errors.New("can't check what confirms this just now, so nothing happened. Try again"))
}

// Invalid is an invalid argument, for the caller to fix: the reason
// "invalid", with a message that says how.
func Invalid(err error) *connect.Error {
	return ReasonError(connect.CodeInvalidArgument, err, "invalid")
}

// codes maps the auth package's errors to API codes and reasons. Their
// messages are written for people; anything else is logged and reported as
// internal.
var codes = []struct {
	err    error
	code   connect.Code
	reason string
}{
	{auth.ErrUnauthenticated, connect.CodeUnauthenticated, ReasonUnauthenticated},
	{auth.ErrPasskeyRejected, connect.CodeUnauthenticated, "passkey_rejected"},
	{auth.ErrPasskeyCopied, connect.CodeUnauthenticated, "passkey_copied"},
	{auth.ErrCodeRejected, connect.CodeUnauthenticated, "code_rejected"},
	{auth.ErrCodeReused, connect.CodeUnauthenticated, "code_reused"},
	{auth.ErrCodesLocked, connect.CodePermissionDenied, "codes_locked"},
	{auth.ErrClaimLinkRejected, connect.CodePermissionDenied, "claim_link_rejected"},
	{auth.ErrSignInLinkRejected, connect.CodePermissionDenied, "sign_in_link_rejected"},
	{auth.ErrClaimed, connect.CodeFailedPrecondition, "claimed"},
	{auth.ErrInviteRejected, connect.CodePermissionDenied, "invite_rejected"},
	{auth.ErrInviteNeedsDomain, connect.CodeFailedPrecondition, "needs_domain"},
	{auth.ErrInviteOwner, connect.CodeInvalidArgument, "invalid"},
	{auth.ErrOwnerOnly, connect.CodePermissionDenied, ReasonNeedsRole},
	{auth.ErrAdminOnly, connect.CodePermissionDenied, ReasonNeedsRole},
	{auth.ErrProtectionsUnconfirmed, connect.CodeFailedPrecondition, "protections_unconfirmed"},
	{auth.ErrCeremonyExpired, connect.CodeFailedPrecondition, "ceremony_expired"},
	{auth.ErrLastWayIn, connect.CodeFailedPrecondition, "last_way_in"},
	{auth.ErrNeedsHostname, connect.CodeFailedPrecondition, "needs_hostname"},
	{auth.ErrNoTOTP, connect.CodeFailedPrecondition, "no_totp"},
	{auth.ErrNoPendingTOTP, connect.CodeFailedPrecondition, "no_pending_totp"},
	{auth.ErrTOTPSetupEnded, connect.CodeFailedPrecondition, "totp_setup_ended"},
	{auth.ErrTOTPMismatch, connect.CodeInvalidArgument, "totp_mismatch"},
	{auth.ErrPasskeyExists, connect.CodeAlreadyExists, "passkey_exists"},
	{auth.ErrTooManyRequests, connect.CodeResourceExhausted, "too_many_requests"},
	{auth.ErrNoProviderHere, connect.CodeFailedPrecondition, "no_provider_here"},
	{auth.ErrProviderNotOffered, connect.CodeFailedPrecondition, "provider_not_offered"},
	{auth.ErrProviderNotLinked, connect.CodeUnauthenticated, "provider_not_linked"},
	{auth.ErrProviderLinkedElse, connect.CodeAlreadyExists, "provider_linked_else"},
	{auth.ErrProviderLinkedTwice, connect.CodeAlreadyExists, "provider_linked_twice"},
	{auth.ErrProviderBusy, connect.CodeResourceExhausted, "provider_busy"},
	{auth.ErrNeedsSession, connect.CodePermissionDenied, ReasonNeedsSession},
	{auth.ErrNeedsStepUp, connect.CodePermissionDenied, ReasonNeedsStepUp},
	{auth.ErrNoPasskeyHere, connect.CodeFailedPrecondition, "no_passkey_here"},
	{auth.ErrNeedsFreshSignIn, connect.CodeFailedPrecondition, ReasonNeedsFreshSignIn},
	{auth.ErrBelowFloor, connect.CodeFailedPrecondition, "below_floor"},
	{auth.ErrHookExists, connect.CodeAlreadyExists, "hook_exists"},
	{auth.ErrNoHook, connect.CodeNotFound, "no_hook"},
	{auth.ErrHookNotYours, connect.CodePermissionDenied, "hook_not_yours"},
	{auth.ErrHookThroughApp, connect.CodeFailedPrecondition, "hook_through_app"},
	{auth.ErrHookAdminOnly, connect.CodePermissionDenied, ReasonNeedsRole},
	{auth.ErrDeployRepoAdminOnly, connect.CodePermissionDenied, ReasonNeedsRole},
	{auth.ErrDeployRepoNotDeveloper, connect.CodePermissionDenied, ReasonNeedsRole},
}

func (h *Handler) rpcError(ctx context.Context, err error) error {
	return AuthError(ctx, h.logger, err)
}

// AuthError is an error of the auth package as the API answers it, with its
// reason, for other services that call it, as MemberService does to invite.
func AuthError(ctx context.Context, logger *slog.Logger, err error) error {
	// What a provider, or reaching it, said: the caller may read it (ADR 0095).
	if said := (*auth.ProviderError)(nil); errors.As(err, &said) {
		cerr := connect.NewError(connect.CodeUnavailable, said)
		cerr.Meta().Set(ReasonKey, "provider_failed")
		return cerr
	}
	var slow *auth.SlowDown
	if errors.As(err, &slow) {
		cerr := connect.NewError(connect.CodeResourceExhausted, slow)
		cerr.Meta().Set(ReasonKey, "slow_down")
		cerr.Meta().Set("Retry-After", strconv.Itoa(int(slow.RetryAfter().Seconds())))
		return cerr
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			cerr := connect.NewError(c.code, c.err)
			cerr.Meta().Set(ReasonKey, c.reason)
			return cerr
		}
	}
	// Wrapped with details for the reader: report only the details.
	for _, c := range []struct {
		err    error
		code   connect.Code
		reason string
	}{
		{auth.ErrInvalid, connect.CodeInvalidArgument, "invalid"},
		{auth.ErrNotFound, connect.CodeNotFound, "not_found"},
		{auth.ErrMemberExists, connect.CodeAlreadyExists, "member_exists"},
		{auth.ErrEmailInvited, connect.CodeAlreadyExists, "email_invited"},
		{auth.ErrEmailLookalike, connect.CodeAlreadyExists, "email_lookalike"},
		{auth.ErrNameTaken, connect.CodeAlreadyExists, "name_taken"},
		{auth.ErrOnYourself, connect.CodeFailedPrecondition, "on_yourself"},
		{auth.ErrTheOwner, connect.CodeFailedPrecondition, "the_owner"},
		{auth.ErrLastGrant, connect.CodeFailedPrecondition, "last_grant"},
		{auth.ErrInviteElsewhere, connect.CodeFailedPrecondition, "invite_elsewhere"},
	} {
		if errors.Is(err, c.err) {
			cerr := connect.NewError(c.code, errors.New(strings.TrimPrefix(err.Error(), c.err.Error()+": ")))
			cerr.Meta().Set(ReasonKey, c.reason)
			return cerr
		}
	}
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	logger.ErrorContext(ctx, "auth call failed", slog.Any("error", err))
	return connect.NewError(connect.CodeInternal, errors.New("internal error"))
}

// UserProto is a user for the API, as AuthService gives one.
func UserProto(u store.User) *dockwellv1.User { return userProto(u) }

func userProto(u store.User) *dockwellv1.User {
	return &dockwellv1.User{
		Id:         u.ID,
		Name:       u.Name,
		Email:      u.Email,
		Role:       RoleProto(u.Role),
		CreateTime: timestamppb.New(u.CreatedAt),
		TimeZone:   u.TimeZone,
	}
}

// RoleProto is a role as the API names it.
func RoleProto(role string) dockwellv1.Role {
	switch role {
	case store.RoleOwner:
		return dockwellv1.Role_ROLE_OWNER
	case store.RoleAdmin:
		return dockwellv1.Role_ROLE_ADMIN
	case store.RoleDeveloper:
		return dockwellv1.Role_ROLE_DEVELOPER
	case store.RoleViewer:
		return dockwellv1.Role_ROLE_VIEWER
	}
	return dockwellv1.Role_ROLE_UNSPECIFIED
}

func methodProto(m string) dockwellv1.SignInMethod {
	switch m {
	case auth.MethodClaim:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_CLAIM
	case auth.MethodPasskey:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_PASSKEY
	case auth.MethodAuthenticator:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_AUTHENTICATOR_CODE
	case auth.MethodRecoveryCode:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_RECOVERY_CODE
	case auth.MethodLink:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_LINK
	case auth.MethodInvite:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_INVITE
	case auth.MethodProvider:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_PROVIDER
	default:
		return dockwellv1.SignInMethod_SIGN_IN_METHOD_UNSPECIFIED
	}
}

func passkeyProto(pk *auth.Passkey) *dockwellv1.Passkey {
	out := &dockwellv1.Passkey{
		Id:            pk.ID,
		Name:          pk.Name,
		RpId:          pk.RPID,
		CreateTime:    timestamppb.New(pk.CreatedAt),
		Synced:        pk.Synced(),
		SuspectedCopy: pk.CloneWarningAt != nil,
	}
	if pk.LastUsedAt != nil {
		out.LastUsedTime = timestamppb.New(*pk.LastUsedAt)
	}
	return out
}

// recoverFor is the command that prints a one-time sign-in link for u: the
// control server's as it runs, which signs in as the owner, with --user and u's
// email for anyone else (#801).
func (h *Handler) recoverFor(u store.User) string {
	command := h.recoverCommand
	if command == "" {
		command = "dockwell recover"
	}
	if u.Role == store.RoleOwner {
		return command
	}
	return command + " --user " + shellWord(u.Email)
}

// shellWord quotes s for a POSIX shell when it needs it, as an email may.
func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+:@") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
