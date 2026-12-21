// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

func (h *Handler) checkGuarded(ctx context.Context, m *dockwellv1.CheckDnsProviderRequest, s dnsproviders.Saved, kind string) (*connect.Response[dockwellv1.CheckDnsProviderResponse], error) {
	spec := &resourcev1.DnsProvider{Provider: kind, Route53: proto.CloneOf(m.GetRoute53()), Zones: m.GetZones(), Rfc2136: proto.CloneOf(m.GetRfc2136()), ApiToken: m.GetApiToken(), UseCloudProject: m.GetUseCloudProject(), TunnelApiToken: m.GetTunnelApiToken()}
	typed := spec.GetRoute53().GetSecretAccessKey() != "" || spec.GetRfc2136().GetSecret() != "" || spec.GetApiToken() != ""
	if s.Spec != nil {
		if len(spec.Zones) == 0 && (kind != dnsprovider.Route53 || !typed) {
			spec.Zones = s.Spec.GetZones()
		}
		if spec.Rfc2136 == nil {
			spec.Rfc2136 = proto.CloneOf(s.Spec.GetRfc2136())
			if spec.Rfc2136 != nil {
				spec.Rfc2136.Secret = ""
			}
		}
	}
	t := dnsprovider.Type{}
	if kind == dnsprovider.Route53 && len(spec.Zones) == 0 {
		// A key alone lists public zones. With IDs the check obtains names via
		// GetHostedZone, so restricted keys never need ListHostedZones.
		if err := dnsprovider.ValidateRoute53(spec); err != nil {
			return nil, authapi.Invalid(err)
		}
		if err := t.CheckNew(spec); err != nil {
			return nil, authapi.Invalid(err)
		}
	} else if kind != dnsprovider.RFC2136 && len(spec.Zones) == 0 {
		return h.findGuardedZones(ctx, spec, s)
	} else if err := t.Validate(spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	if s.Spec != nil {
		if _, err := t.Keep(s.Spec, spec); err != nil {
			return nil, authapi.Invalid(err)
		}
	} else if err := t.CheckNew(spec); err != nil {
		return nil, authapi.Invalid(err)
	}
	s.Spec = spec
	zones, result := h.DNS.CheckGuarded(ctx, s)
	state := dnsproviders.Reaches
	out := &dockwellv1.CheckDnsProviderResponse{}
	for _, z := range zones {
		out.Reaches = append(out.Reaches, z.Name)
		check := &dockwellv1.DnsZoneCheck{Zone: z.Name, MinimumTtl: uint32(min(2147483647, max(0, z.MinTTL)))}
		if kind == dnsprovider.Route53 {
			check.Detail = z.ID
		}
		out.Zones = append(out.Zones, check)
	}
	for _, c := range result.Checks {
		v := dockwellv1.DnsScopeCheck_STATE_UNKNOWN
		switch c.State {
		case dnsproviders.Has:
			v = dockwellv1.DnsScopeCheck_STATE_HAS
		case dnsproviders.Lacks:
			v = dockwellv1.DnsScopeCheck_STATE_LACKS
		case dnsproviders.Unknown:
		}
		if c.Type == dnsproviders.TokenScopeType {
			// A token that can make tokens is warned of, as a Cloudflare one is.
			if c.Operation != dnsproviders.TokenScopeManage {
				continue
			}
			out.MakesTokens = c.State == dnsproviders.Has
			out.MainTokenMakesTokens = out.MakesTokens
			continue
		}
		out.Scope = append(out.Scope, &dockwellv1.DnsScopeCheck{Zone: c.Zone, Type: c.Type, Operation: c.Operation, NameScope: c.NameScope, State: v})
	}
	if result.Err != nil {
		state = dnsproviders.Unreachable
		if errors.Is(result.Err, dnsproviders.ErrBadToken) {
			state = dnsproviders.Refused
		}
		out.Detail = result.Err.Error()
		if errors.Is(result.Err, dnsproviders.ErrZonesUnlisted) && kind == dnsprovider.Route53 {
			state = dnsproviders.Reaches
			out.Detail = "This key can't list hosted zones. Enter the hosted zone IDs."
		}
	}
	out.State = stateOf(state)
	if s.ID != "" {
		if err := h.recordCheck(ctx, s, spec.Zones, dnsproviders.Result{State: state}, typed); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(out), nil
}

// findGuardedZones lists the zones a deSEC or DigitalOcean token reaches,
// before any are picked, writing nothing. Where deSEC won't list them for a
// restricted token, it says so, and the sheet takes the domains' names.
func (h *Handler) findGuardedZones(ctx context.Context, spec *resourcev1.DnsProvider, s dnsproviders.Saved) (*connect.Response[dockwellv1.CheckDnsProviderResponse], error) {
	if spec.GetApiToken() == "" {
		if s.Spec == nil {
			return nil, authapi.Invalid(fmt.Errorf("enter the %s API token", dnsprovider.DisplayName(spec.GetProvider())))
		}
		spec.ApiToken = s.Spec.GetApiToken()
	}
	if strings.ContainsAny(spec.GetApiToken(), " \t\r\n") {
		return nil, authapi.Invalid(errors.New("the API token has a space or a line break in it. Paste the token alone"))
	}
	s.Spec = spec
	out := &dockwellv1.CheckDnsProviderResponse{State: stateOf(dnsproviders.Reaches)}
	names, err := h.DNS.FindGuardedZones(ctx, s)
	switch {
	case errors.Is(err, dnsproviders.ErrZonesUnlisted):
		out.Detail = err.Error()
	case errors.Is(err, dnsproviders.ErrBadToken):
		out.State, out.Detail = stateOf(dnsproviders.Refused), err.Error()
	case err != nil:
		out.State, out.Detail = stateOf(dnsproviders.Unreachable), err.Error()
	default:
		out.Reaches = names
	}
	return connect.NewResponse(out), nil
}

// ResumeDnsWork consumes an installation administrator's one-use passkey proof
// and resumes provider work after a restore: DNS changes, and server deletions
// at cloud providers. Its name stays, as clients call it (#1296).
//
//nolint:revive // the generated DomainServiceHandler names it
func (h *Handler) ResumeDnsWork(ctx context.Context, req *connect.Request[dockwellv1.ResumeDnsWorkRequest]) (*connect.Response[dockwellv1.ResumeDnsWorkResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || !callerIsInstallAdmin(ctx) || h.Auth == nil || h.DNS == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only an install admin can resume provider work"))
	}
	client, _ := authapi.ClientFrom(ctx)
	const target = "restore"
	if err := h.Auth.UseStepUp(ctx, client, p, req.Msg.GetProof(), auth.StepUpResumeDNSWork, target); err != nil {
		needed := authapi.ReasonError(connect.CodePermissionDenied, auth.ErrNeedsStepUp, authapi.ReasonNeedsStepUp)
		if detail, e := connect.NewErrorDetail(&dockwellv1.StepUpNeeded{Action: dockwellv1.StepUpAction_STEP_UP_ACTION_RESUME_DNS_WORK, Target: target}); e == nil {
			needed.AddDetail(detail)
		}
		return nil, needed
	}
	saved, err := h.DNS.All(ctx)
	if err != nil {
		return nil, err
	}
	event := store.Event{ID: id.New(id.Event), At: time.Now(), Actor: p.Actor(), Action: dnsproviders.ActionResume, Surface: client.Surface(p)}
	return h.resumeAfterRestore(ctx, saved, event)
}

func (h *Handler) resumeAfterRestore(ctx context.Context, saved []dnsproviders.Saved, event store.Event) (*connect.Response[dockwellv1.ResumeDnsWorkResponse], error) {
	var rows []store.CloudflareRecord
	if err := h.db.View(ctx, func(tx *store.Tx) error { var e error; rows, e = tx.CloudflareRecordsAll(ctx); return e }); err != nil {
		return nil, err
	}
	desecZones := 0
	for _, s := range saved {
		if s.Spec.GetProvider() == dnsprovider.DeSEC {
			desecZones += len(s.Spec.GetZones())
		}
	}
	// Every budget window first, no lower than what the control plane running
	// from the older copy could have spent since its snapshot, so even the
	// reads below count against it. Once per hold.
	if err := h.db.Update(ctx, func(tx *store.Tx) error {
		held, err := tx.DNSWorkHeld(ctx)
		if err != nil || !held {
			return err
		}
		return tx.BudgetDNSResume(ctx, func(since time.Time) error {
			return dnsproviders.ResumeBudgets(ctx, tx, since, time.Now(), desecZones)
		})
	}); err != nil {
		return nil, err
	}
	unreadable := h.checkRestoredZones(ctx, saved, rows)
	err := h.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.ResumeDNSWork(ctx); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, event)
	})
	if err != nil {
		return nil, err
	}
	if h.Certificates != nil {
		h.Certificates.Wake()
	}
	return connect.NewResponse(&dockwellv1.ResumeDnsWorkResponse{UnreadableZones: unreadable}), nil
}

// A restored primary may still be offline. A failed preflight is advisory:
// all writes must still acquire leases and read their own sets.
func (h *Handler) checkRestoredZones(ctx context.Context, saved []dnsproviders.Saved, rows []store.CloudflareRecord) []string {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var unreadable []string
	for _, s := range saved {
		if !dnsprovider.IsGuarded(s.Spec.GetProvider()) {
			continue
		}
		for i, zone := range s.Spec.GetZones() {
			one := s
			one.Spec = proto.CloneOf(s.Spec)
			one.Spec.Zones = []string{zone}
			if k := one.Spec.Route53; k != nil {
				if i >= len(k.HostedZoneIds) {
					unreadable = append(unreadable, zone)
					continue
				}
				k.HostedZoneIds = []string{k.HostedZoneIds[i]}
			}
			var receipts []store.CloudflareRecord
			for i := range rows {
				if rows[i].Provider == s.Name && rows[i].Zone == zone {
					receipts = append(receipts, rows[i])
				}
			}
			if err := h.DNS.VerifyReceipts(ctx, one, receipts, false); err != nil {
				unreadable = append(unreadable, zone)
			}
		}
	}
	slices.Sort(unreadable)
	return slices.Compact(unreadable)
}
