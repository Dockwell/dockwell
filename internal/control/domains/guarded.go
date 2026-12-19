// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"slices"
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
	spec := &resourcev1.DnsProvider{Provider: kind, Zones: m.GetZones(), Rfc2136: proto.CloneOf(m.GetRfc2136()), ApiToken: m.GetApiToken(), UseCloudProject: m.GetUseCloudProject(), TunnelApiToken: m.GetTunnelApiToken()}
	typed := spec.GetRfc2136().GetSecret() != ""
	if s.Spec != nil {
		if len(spec.Zones) == 0 {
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
	if err := t.Validate(spec); err != nil {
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
		out.Zones = append(out.Zones, &dockwellv1.DnsZoneCheck{Zone: z.Name, MinimumTtl: uint32(min(2147483647, max(0, z.MinTTL)))})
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
		out.Scope = append(out.Scope, &dockwellv1.DnsScopeCheck{Zone: c.Zone, Type: c.Type, Operation: c.Operation, NameScope: c.NameScope, State: v})
	}
	if result.Err != nil {
		state = dnsproviders.Unreachable
		out.Detail = result.Err.Error()
	}
	out.State = stateOf(state)
	if s.ID != "" {
		if err := h.recordCheck(ctx, s, spec.Zones, dnsproviders.Result{State: state}, typed); err != nil {
			return nil, err
		}
	}
	return connect.NewResponse(out), nil
}

// ResumeDnsWork consumes an installation administrator's one-use passkey proof.
//
//nolint:revive // the generated DomainServiceHandler names it
func (h *Handler) ResumeDnsWork(ctx context.Context, req *connect.Request[dockwellv1.ResumeDnsWorkRequest]) (*connect.Response[dockwellv1.ResumeDnsWorkResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok || !callerIsInstallAdmin(ctx) || h.Auth == nil || h.DNS == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only an install admin can resume DNS work"))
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
		for _, zone := range s.Spec.GetZones() {
			one := s
			one.Spec = proto.CloneOf(s.Spec)
			one.Spec.Zones = []string{zone}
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
