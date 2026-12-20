// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// ListDnsProviders returns the DNS providers an admin connected, never a token. The
// authorization layer trims what's below an admin sees (authapi's trim).
//
//nolint:revive // the generated DomainServiceHandler names it
func (h *Handler) ListDnsProviders(ctx context.Context, req *connect.Request[dockwellv1.ListDnsProvidersRequest]) (*connect.Response[dockwellv1.ListDnsProvidersResponse], error) {
	out := &dockwellv1.ListDnsProvidersResponse{}
	if h.DNS == nil {
		return connect.NewResponse(out), nil
	}
	shown, err := h.DNS.Shown(ctx)
	if err != nil {
		return nil, err
	}
	out.DnsWorkHeld, err = h.DNS.Held(ctx)
	if err != nil {
		return nil, err
	}
	admin, projects := callerProjects(ctx)
	// Narrowed to a project's providers, the list says which serve a project the
	// caller may read, and no other's (ADR 0104).
	project := req.Msg.GetProjectId()
	if project != "" && !admin && projects != nil && !projects[project] {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("you hold no role in that project, so its DNS providers aren't yours to list"))
	}
	for i := range shown {
		p := &shown[i]
		if project != "" && !p.EveryProject && !slices.Contains(p.Projects, project) {
			continue
		}
		out.Providers = append(out.Providers, h.providerInfo(ctx, p, admin))
	}
	if domain := strings.ToLower(strings.TrimSpace(req.Msg.GetDomain())); domain != "" && h.Cloudflare != nil {
		if picked, ok := h.Cloudflare.ResolveProviderByDelegation(ctx, project, domain, false); ok {
			out.DelegatedProvider = picked
		}
	}
	return connect.NewResponse(out), nil
}

// providerInfo says what a provider is, and for an admin what Dockwell keeps at it.
func (h *Handler) providerInfo(ctx context.Context, p *dnsproviders.Info, admin bool) *dockwellv1.DnsProviderInfo {
	info := &dockwellv1.DnsProviderInfo{Id: p.ID, Name: p.Name, Revision: int64(p.Revision), Provider: p.Provider, Zones: p.Zones, TunnelApiTokenSet: p.TunnelTokenSet, Projects: p.Projects, EveryProject: p.EveryProject, StrictZones: p.StrictZones, UseCloudProject: p.UseCloudProject}
	// What a provider keeps is an admin's alone, as the trim below an admin drops it,
	// so nothing is read at Cloudflare for anyone else (the review's M5).
	if admin {
		info.Rfc2136Server = p.Server
		info.Rfc2136KeyName = p.KeyName
		info.Rfc2136Algorithm = p.Algorithm
		info.AllowPrivate = p.AllowPrivate
		info.MakesTokensReason = p.MakesTokensReason
		info.AwsPrincipal = p.AWSPrincipal
	}
	if h.Cloudflare == nil || !admin {
		return info
	}
	// A list that can't say what's kept still lists the provider.
	if kept, err := h.Cloudflare.Kept(ctx, p.Name, admin); err == nil {
		info.Kept = kept
	} else {
		h.logger.WarnContext(ctx, "couldn't list the records a DNS provider keeps", slog.String("provider", p.Name), slog.String("error", err.Error()))
	}
	if records, readAt, err := h.Cloudflare.Managed(ctx, p.Name); err == nil {
		info.ManagedRecords = records
		if readAt != nil {
			info.ReadAt = timestamppb.New(*readAt)
		}
	} else {
		h.logger.WarnContext(ctx, "couldn't count the records Dockwell keeps at a DNS provider", slog.String("provider", p.Name), slog.String("error", err.Error()))
	}
	return info
}

// SyncDnsProvider reads now what Dockwell keeps at a provider, as the drift timer
// does, and gives the provider as the read left it (#820).
//
//nolint:revive // the generated DomainServiceHandler names it
func (h *Handler) SyncDnsProvider(ctx context.Context, req *connect.Request[dockwellv1.SyncDnsProviderRequest]) (*connect.Response[dockwellv1.SyncDnsProviderResponse], error) {
	if h.DNS == nil || h.Cloudflare == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this control plane keeps no DNS providers"))
	}
	shown, err := h.DNS.Shown(ctx)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(shown, func(p dnsproviders.Info) bool { return p.ID == req.Msg.GetId() })
	if i < 0 {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("there's no DNS provider with that ID. Read the list again"))
	}
	p := &shown[i]
	if err := h.Cloudflare.Sync(ctx, p.Name); err != nil {
		if slow, ok := errors.AsType[*publish.SlowDownError](err); ok {
			return nil, connect.NewError(connect.CodeResourceExhausted, slow)
		}
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("couldn't read what Dockwell keeps at %s: %w. Sync again in a minute, or check the token in Settings, under Integrations", p.Name, err))
	}
	admin, _ := callerProjects(ctx)
	return connect.NewResponse(&dockwellv1.SyncDnsProviderResponse{Provider: h.providerInfo(ctx, p, admin)}), nil
}

// CheckDnsProvider checks a token from the control plane, as typed or as a saved
// provider has it. Only the resulting scope is saved for a guarded connection.
//
//nolint:revive // the generated DomainServiceHandler names it
func (h *Handler) CheckDnsProvider(ctx context.Context, req *connect.Request[dockwellv1.CheckDnsProviderRequest]) (*connect.Response[dockwellv1.CheckDnsProviderResponse], error) {
	if h.DNS == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("this control plane keeps no DNS providers"))
	}
	m := req.Msg
	provider, token, zones, useCloudProject := m.GetProvider(), m.GetApiToken(), m.GetZones(), m.GetUseCloudProject()
	var saved dnsproviders.Saved
	if name := m.GetName(); name != "" {
		var err error
		saved, err = h.DNS.Named(ctx, name)
		if err != nil {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		if provider == "" {
			provider = saved.Spec.GetProvider()
		}
		if token == "" && !useCloudProject {
			if provider != saved.Spec.GetProvider() {
				return nil, authapi.Invalid(errors.New("the check moves the provider to another provider's API, so it needs a token for that one"))
			}
			if saved.Spec.GetUseCloudProject() {
				useCloudProject = true
			} else {
				token = saved.Spec.GetApiToken()
			}
		}
	}
	if dnsprovider.IsGuarded(provider) || m.GetRfc2136() != nil || m.GetRoute53() != nil {
		return h.checkGuarded(ctx, m, saved, provider)
	}
	if provider == "" {
		provider = dnsprovider.Cloudflare
	}
	tunnelToken := m.GetTunnelApiToken()
	clearTunnelToken := m.GetClearTunnelApiToken()
	if clearTunnelToken && tunnelToken != "" {
		return nil, authapi.Invalid(errors.New("this check gives a tunnels token and clears it too. Leave out tunnel_api_token, or clear_tunnel_api_token"))
	}
	if provider != dnsprovider.Cloudflare && (tunnelToken != "" || clearTunnelToken) {
		return nil, authapi.Invalid(errors.New("tunnels are only available on Cloudflare. Leave out tunnel_api_token"))
	}
	if strings.ContainsAny(tunnelToken, " \t\r\n") {
		return nil, authapi.Invalid(errors.New("the tunnels' API token has a space or a line break in it. Paste the token alone"))
	}
	if provider == dnsprovider.Cloudflare && dnsprovider.IsGlobalKey(tunnelToken) {
		return nil, authapi.Invalid(dnsprovider.ErrGlobalKey)
	}
	usingSaved := false
	if useCloudProject {
		if token != "" {
			return nil, authapi.Invalid(errors.New("leave the API token blank when using the connected cloud project token"))
		}
		var err error
		token, err = h.DNS.CloudToken(ctx, provider)
		if err != nil {
			return nil, authapi.Invalid(err)
		}
		usingSaved = saved.ID != "" && saved.Spec.GetUseCloudProject()
	} else {
		if token == "" {
			return nil, authapi.Invalid(errors.New("a check needs the provider's API token, or a saved provider's name"))
		}
		usingSaved = saved.ID != "" && token == saved.Spec.GetApiToken()
	}
	usingSavedTunnel := false
	if tunnelToken == "" && !clearTunnelToken && saved.ID != "" && saved.Spec.GetProvider() == provider && provider == dnsprovider.Cloudflare {
		if second := saved.Spec.GetTunnelApiToken(); second != "" {
			tunnelToken = second
			usingSavedTunnel = true
		}
	}
	clean := make([]string, 0, len(zones))
	for _, z := range zones {
		zone := dnsprovider.Zone(z)
		if zone == "" {
			return nil, authapi.Invalid(errors.New("\"" + z + "\" isn't a zone. Write the domain the provider holds, such as example.com"))
		}
		clean = append(clean, zone)
	}
	if len(clean) > 50 {
		return nil, authapi.Invalid(errors.New("a check writes in up to 50 zones at once"))
	}
	api, err := h.DNS.APIFor(provider, token)
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	r := h.DNS.CheckConnection(ctx, api, clean)
	// H9 + C9: Drain any previously queued probe cleanups for this pinned
	// connection and zones now that we have a live API handle, and queue any
	// new probe cleanup failures for automatic retry. Only pin to the saved
	// connection name when the saved main token is being checked.
	connName := ""
	if usingSaved {
		connName = saved.Name
	}
	h.DNS.DrainProbeCleanups(ctx, connName, provider, api, r.Found)
	h.DNS.QueueProbeCleanups(connName, provider, r.PendingCleanups)
	// A saved provider's token, used again, is on Activity: who, which, and where it
	// wrote. A newly typed main token checked alongside a saved tunnel token is
	// recorded as that, distinct from re-checking the saved provider.
	if usingSaved || usingSavedTunnel {
		if err := h.recordCheck(ctx, saved, clean, r, !usingSaved); err != nil {
			return nil, err
		}
	}
	out := &dockwellv1.CheckDnsProviderResponse{State: stateOf(r.State), Reaches: r.Reaches, Detail: r.Detail}
	for _, z := range r.Zones {
		out.Zones = append(out.Zones, &dockwellv1.DnsZoneCheck{Zone: z.Zone, Writes: z.Writes, Detail: z.Detail})
	}
	if checker, ok := api.(dnsproviders.CapabilityChecker); ok && (r.State == dnsproviders.Writes || r.State == dnsproviders.Reaches || r.State == dnsproviders.CantWrite) {
		var tunnels dnsproviders.CapabilityChecker
		if tunnelToken != "" {
			if t, err := h.DNS.APIFor(provider, tunnelToken); err == nil {
				tunnels, _ = t.(dnsproviders.CapabilityChecker)
			}
		}
		capabilities(ctx, api, checker, tunnels, r, out)
	}
	return connect.NewResponse(out), nil
}

// capabilities adds what a provider token can do for publishing, each right on its
// own, and for proxy-capable providers each asked zone's SSL mode and account
// (ADR 0104, section 6; ADR 0136). tunnels is a second token for tunnels alone,
// which answers for them on Cloudflare.
func capabilities(ctx context.Context, api dnsproviders.API, checker, tunnels dnsproviders.CapabilityChecker, r dnsproviders.Result, out *dockwellv1.CheckDnsProviderResponse) {
	accountOf := map[string]string{}
	for _, z := range r.Found {
		accountOf[z.Name] = z.Account
	}
	caps := checker.CheckCapabilitiesForZones(ctx, r.Found, r.State == dnsproviders.Writes)
	out.TokenUrl = caps.FixURL
	out.MainTokenMakesTokens = caps.MakesTokens
	tunnelFixURL := caps.FixURL
	tunnelLacks := "The token lacks Cloudflare Tunnel edit"
	tunnelUnknown := "Can't check this token's rights"
	if tunnels != nil {
		second := tunnels.CheckCapabilitiesForZones(ctx, r.Found, false)
		out.TunnelTokenUrl = cmp.Or(second.FixURL, caps.FixURL)
		out.TunnelTokenVerified = second.Verified
		out.TunnelTokenMakesTokens = second.MakesTokens
		caps.MakesTokens = caps.MakesTokens || second.MakesTokens
		tunnelFixURL = out.TunnelTokenUrl
		switch {
		case !second.Verified && second.Refused:
			caps.Tunnels, caps.TunnelCount = dnsproviders.Lacks, 0
			tunnelLacks = "The tunnels' token is wrong or revoked, so Dockwell can't publish through tunnels. Paste a valid token with Cloudflare Tunnel edit, or leave it blank"
		case !second.Verified:
			caps.Tunnels, caps.TunnelCount = dnsproviders.Unknown, 0
			tunnelUnknown = "Couldn't verify the tunnels' token at Cloudflare, so its rights aren't known. Check again in a moment"
		default:
			caps.Tunnels, caps.TunnelCount = second.Tunnels, second.TunnelCount
			tunnelLacks = "The tunnels' token lacks Cloudflare Tunnel edit, so Dockwell can't publish through tunnels. Add Cloudflare Tunnel edit to it, or leave it blank"
			if second.Account != "" {
				tunnelUnknown = "The tunnels' token verified, but lacks Account API Tokens read, so its tunnel edit right can't be checked"
			} else {
				tunnelUnknown = "The tunnels' token verified, but lacks User API Tokens read, so its tunnel edit right can't be checked"
			}
		}
	}
	// M6: Only treat a write failure as missing token permissions when the API
	// actually refused write rights (403 forbidden), never for maintenance,
	// quota limits, locks, conflicts, or change protection.
	if !caps.SupportsOwnRights && r.State == dnsproviders.CantWrite && r.DeniedWrite && caps.DNS == dnsproviders.Unknown {
		caps.DNS = dnsproviders.Lacks
	}
	out.Tunnels, out.MakesTokens = int32(min(caps.TunnelCount, 1<<30)), caps.MakesTokens //nolint:gosec // bounded
	add := func(c dockwellv1.Capability, h dnsproviders.Have, lacks, unknown, fixURL string) {
		pc := &dockwellv1.ProviderCapability{Capability: c, State: haveOf(h)}
		switch h {
		case dnsproviders.Lacks:
			pc.Detail, pc.FixUrl = lacks, fixURL
		case dnsproviders.Unknown:
			pc.Detail, pc.FixUrl = unknown, fixURL
		case dnsproviders.Has:
		}
		out.Capabilities = append(out.Capabilities, pc)
	}
	if caps.SupportsOwnRights {
		ownLacks := "The token lacks User API Tokens read, so its other rights can't be checked"
		if caps.Account != "" {
			ownLacks = "The token lacks Account API Tokens read, so its other rights can't be checked"
		}
		add(dockwellv1.Capability_CAPABILITY_OWN_RIGHTS, caps.OwnRights, ownLacks, "Can't check this token's rights", caps.FixURL)
	}
	add(dockwellv1.Capability_CAPABILITY_DNS, caps.DNS, cmp.Or(caps.DNSDetail, "The token lacks DNS edit"), "Can't check this token's rights", caps.FixURL)
	if caps.SupportsTunnels {
		add(dockwellv1.Capability_CAPABILITY_TUNNELS, caps.Tunnels, tunnelLacks, tunnelUnknown, tunnelFixURL)
	}
	if caps.SupportsZoneSettings {
		add(dockwellv1.Capability_CAPABILITY_ZONE_SETTINGS, caps.ZoneSettings, "The token lacks Zone Settings read", "Can't check this token's rights", caps.FixURL)
	}
	proxy, _ := api.(dnsproviders.ProxyAPI)
	for _, zc := range out.Zones {
		zc.AccountId = accountOf[zc.GetZone()]
		if proxy == nil || caps.ZoneSettings == dnsproviders.Lacks {
			continue
		}
		for _, z := range r.Found {
			if z.Name == zc.GetZone() {
				if mode, _, err := proxy.SSLMode(ctx, z); err == nil {
					zc.SslMode = mode
				}
			}
		}
	}
}

func haveOf(h dnsproviders.Have) dockwellv1.CapabilityState {
	switch h {
	case dnsproviders.Has:
		return dockwellv1.CapabilityState_CAPABILITY_STATE_HAS
	case dnsproviders.Lacks:
		return dockwellv1.CapabilityState_CAPABILITY_STATE_LACKS
	case dnsproviders.Unknown:
	}
	return dockwellv1.CapabilityState_CAPABILITY_STATE_UNKNOWN
}

func stateOf(s dnsproviders.State) dockwellv1.DnsProviderState {
	switch s {
	case dnsproviders.Writes:
		return dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_WRITES
	case dnsproviders.Refused:
		return dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_REFUSED
	case dnsproviders.CantWrite:
		return dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_CANT_WRITE
	case dnsproviders.Unreachable:
		return dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_UNREACHABLE
	case dnsproviders.Reaches:
		return dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_REACHES
	}
	return dockwellv1.DnsProviderState_DNS_PROVIDER_STATE_UNSPECIFIED
}

// checked is what Activity keeps of a check of a saved provider: never its token.
type checked struct {
	Zones          []string `json:"zones,omitempty"`
	State          string   `json:"state"`
	MainTokenTyped bool     `json:"main_token_typed,omitempty"`
}

// recordCheck puts a check of a saved provider on Activity. When mainTokenTyped
// is true, only the saved tunnel token was used alongside a newly typed main
// token, so it is recorded under ActionCheckTyped instead of ActionCheck.
func (h *Handler) recordCheck(ctx context.Context, saved dnsproviders.Saved, zones []string, r dnsproviders.Result, mainTokenTyped bool) error {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return nil
	}
	client, _ := authapi.ClientFrom(ctx)
	detail, err := json.Marshal(checked{Zones: zones, State: stateOf(r.State).String(), MainTokenTyped: mainTokenTyped})
	if err != nil {
		return err
	}
	action := dnsproviders.ActionCheck
	if mainTokenTyped {
		action = dnsproviders.ActionCheckTyped
	}
	return h.db.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error {
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: time.Now(), Actor: p.Actor(), Action: action,
			Subject: saved.ID, Target: saved.ID, Detail: string(detail), Surface: client.Surface(p),
		})
	})
}

// ListCertificates says where each certificate by DNS stands, never its key. A
// server's own is named for its server.
func (h *Handler) ListCertificates(ctx context.Context, _ *connect.Request[dockwellv1.ListCertificatesRequest]) (*connect.Response[dockwellv1.ListCertificatesResponse], error) {
	out := &dockwellv1.ListCertificatesResponse{}
	if h.Certificates == nil {
		return connect.NewResponse(out), nil
	}
	list, err := h.Certificates.List(ctx)
	if err != nil {
		return nil, err
	}
	admin, mine := callerProjects(ctx)
	for i := range list {
		s := &list[i]
		// Below an admin, those that serve a project the caller reads alone; a role
		// on the whole install reads them all.
		if !admin && mine != nil && !slices.ContainsFunc(s.Projects, func(p string) bool { return mine[p] }) {
			continue
		}
		c := &dockwellv1.CertificateInfo{Id: s.Holder, Name: s.Name, Domains: s.Names, DnsProvider: s.Provider, Message: s.Message}
		if s.WeeklyWait != nil && !admin {
			c.Message = s.WeeklyWait.Message(false)
		}
		if h.servers != nil {
			if srv, err := h.servers.Get(s.Holder); err == nil && srv != nil {
				c.Name = srv.GetName()
			}
		}
		switch {
		case s.Issued:
			c.State = dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED
			c.ExpireTime = timestamppb.New(s.NotAfter)
		case s.Failed:
			c.State = dockwellv1.CertificateState_CERTIFICATE_STATE_FAILED
		default:
			c.State = dockwellv1.CertificateState_CERTIFICATE_STATE_PENDING
		}
		if !s.Next.IsZero() {
			c.NextTime = timestamppb.New(s.Next)
		}
		out.Certificates = append(out.Certificates, c)
	}
	return connect.NewResponse(out), nil
}

// callerProjects says whether the caller is an admin of the install, and otherwise
// which projects they hold a role in: nil for a role on the whole install.
func callerProjects(ctx context.Context) (admin bool, projects map[string]bool) {
	c, ok := place.CallerFrom(ctx)
	if !ok {
		return true, nil
	}
	if store.RoleRank(place.Holds(c.Grants, place.Install)) >= store.RoleRank(store.RoleAdmin) {
		return true, nil
	}
	projects = map[string]bool{}
	for _, g := range c.Grants {
		if g.ProjectID == store.Install {
			return false, nil
		}
		projects[g.ProjectID] = true
	}
	return false, projects
}
