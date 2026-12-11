// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// PlanDnsProviderMove plans starting, cancelling or finishing a live fleet
// domain's move from one DNS provider to another (ADR 0138).
//
//nolint:revive // the generated DomainServiceHandler names it
func (h *Handler) PlanDnsProviderMove(ctx context.Context, req *connect.Request[dockwellv1.PlanDnsProviderMoveRequest]) (*connect.Response[dockwellv1.PlanDnsProviderMoveResponse], error) {
	if h.Changes == nil || h.Fleet == nil || h.DNS == nil || h.Cloudflare == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane doesn't move fleet domains between DNS providers"))
	}
	m := req.Msg
	b, err := h.findDomain(ctx, m.GetDomain())
	if err != nil {
		return nil, err
	}
	if err := checkDomainRole(ctx, b, store.RoleDeveloper); err != nil {
		return nil, err
	}
	domain := strings.ToLower(strings.TrimSpace(m.GetDomain()))
	if !slices.ContainsFunc(b.routes, func(br boundRoute) bool { return br.spec.GetFleet() != nil }) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is served from one server, so Dockwell doesn't move its DNS provider yet. Serve %s from every server first", domain, domain))
	}
	var pubRoute *boundRoute
	for i := range b.routes {
		br := &b.routes[i]
		if br.spec.GetFleet() != nil && br.spec.GetPublish() != nil {
			pubRoute = br
			break
		}
	}
	if pubRoute == nil || pubRoute.spec.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
		return nil, authapi.Invalid(fmt.Errorf("%s isn't published through a connected DNS provider, so there are no managed records to move", domain))
	}
	curPub := pubRoute.spec.GetPublish()
	if curPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS && curPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_PROXY {
		return nil, authapi.Invalid(fmt.Errorf("%s is published through a tunnel, so Dockwell can't move its DNS provider directly", domain))
	}

	ref := resource.Ref{Kind: route.Kind, Scope: pubRoute.res.Scope, Name: pubRoute.res.Name}
	summary := strings.TrimSpace(m.GetSummary())
	next := proto.CloneOf(pubRoute.spec)
	var notes []revision.Note

	switch m.GetAction() {
	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_START:
		if curPub.GetMove() != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s already has a DNS provider move in progress to %s. Finish or cancel that move first", domain, curPub.GetMove().GetProvider()))
		}
		toProvider := strings.TrimSpace(m.GetDnsProvider())
		if toProvider == "" {
			return nil, authapi.Invalid(errors.New("pick the destination DNS provider to move to"))
		}
		if toProvider == curPub.GetProvider() {
			return nil, authapi.Invalid(fmt.Errorf("%s is already published through %s. Pick a different DNS provider", domain, toProvider))
		}
		saved, err := h.DNS.Named(ctx, toProvider)
		if err != nil {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s isn't connected", toProvider))
		}
		if !dnsprovider.Serves(saved.Spec, b.projectID) {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s doesn't serve this route's project", toProvider))
		}
		if !slices.ContainsFunc(saved.Spec.GetZones(), func(z string) bool { return dnsprovider.Covers(z, domain) }) {
			return nil, authapi.Invalid(fmt.Errorf("%s is in none of %s's zones", domain, toProvider))
		}
		toWay := m.GetWay()
		if toWay == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
			toWay = resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
			if curPub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && saved.Spec.GetProvider() == dnsprovider.Cloudflare {
				toWay = resourcev1.RouteWay_ROUTE_WAY_PROXY
			}
		}
		if toWay != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS && toWay != resourcev1.RouteWay_ROUTE_WAY_PROXY {
			return nil, authapi.Invalid(errors.New("a DNS provider move publishes the destination with the server's own HTTPS or Cloudflare's proxy"))
		}
		next.Publish.Move = &resourcev1.RouteDnsMove{
			Provider:  toProvider,
			Way:       toWay,
			TakesOver: m.GetTakesOver(),
		}
		next.Publish.ReleasePrevious = false
		if info, err := h.Cloudflare.CheckMoveStart(ctx, b.projectID, domain, curPub.GetProvider(), toProvider, toWay); err == nil && info != nil {
			nsList := strings.Join(info.ExpectedNameservers, ", ")
			notes = append(notes, revision.Note{
				Reason:  "dns_move_start",
				Ref:     ref,
				Names:   append([]string{domain, curPub.GetProvider(), toProvider, info.ToZone}, info.ExpectedNameservers...),
				Message: fmt.Sprintf("Writes matching records for %s at %s while keeping %s live. After this applies, update %s's nameservers at your registrar to %s and finish the move once verified", domain, toProvider, curPub.GetProvider(), info.ToZone, nsList),
			})
		}
		if summary == "" {
			summary = fmt.Sprintf("Start moving %s DNS from %s to %s", domain, curPub.GetProvider(), toProvider)
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL:
		mv := curPub.GetMove()
		if mv == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s has no active DNS provider move to cancel", domain))
		}
		next.Publish.Move = nil
		next.Publish.ReleasePrevious = false
		notes = append(notes, revision.Note{
			Reason:  "dns_move_cancel",
			Ref:     ref,
			Names:   []string{domain, curPub.GetProvider(), mv.GetProvider()},
			Message: fmt.Sprintf("Removes Dockwell's records for %s at %s and keeps %s serving", domain, mv.GetProvider(), curPub.GetProvider()),
		})
		if summary == "" {
			summary = fmt.Sprintf("Cancel moving %s DNS to %s", domain, mv.GetProvider())
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH:
		mv := curPub.GetMove()
		if mv == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s has no active DNS provider move to finish", domain))
		}
		fromProvider := curPub.GetProvider()
		toProvider := mv.GetProvider()
		next.Publish = &resourcev1.RoutePublish{
			Provider:        toProvider,
			Way:             mv.GetWay(),
			TakesOver:       mv.GetTakesOver(),
			ReleasePrevious: m.GetReleaseWithoutDelete(),
		}
		if m.GetReleaseWithoutDelete() {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_finish_release",
				Ref:     ref,
				Names:   []string{domain, fromProvider, toProvider},
				Message: fmt.Sprintf("Switches %s to %s and releases Dockwell's receipts at %s without contacting %s", domain, toProvider, fromProvider, fromProvider),
			})
			if summary == "" {
				summary = fmt.Sprintf("Finish moving %s DNS to %s and release old records", domain, toProvider)
			}
		} else {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_finish",
				Ref:     ref,
				Names:   []string{domain, fromProvider, toProvider},
				Message: fmt.Sprintf("Switches %s to %s and removes Dockwell's old records at %s", domain, toProvider, fromProvider),
			})
			if summary == "" {
				summary = fmt.Sprintf("Finish moving %s DNS to %s", domain, toProvider)
			}
		}

	default:
		return nil, authapi.Invalid(errors.New("say whether to start, cancel or finish the DNS provider move"))
	}

	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: pubRoute.res.Scope, Name: pubRoute.res.Name},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}},
		Servers:  pubRoute.placed,
	}
	c, err := h.Changes.Propose(ctx, summary, []*dockwellv1.Edit{edit}, nil, changes.Also{Notes: notes})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanDnsProviderMoveResponse{Change: c}), nil
}

func dnsMovePhaseProto(phase string) dockwellv1.DnsMovePhase {
	switch phase {
	case store.DNSMovePlanned:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_PLANNED
	case store.DNSMoveDualPublished:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DUAL_PUBLISHED
	case store.DNSMoveDelegated:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_DELEGATED
	case store.DNSMoveVerified:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_VERIFIED
	case store.DNSMoveFinished:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_FINISHED
	case store.DNSMoveCancelled:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_CANCELLED
	default:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_UNSPECIFIED
	}
}

func trafficDNSMoveProto(v *publish.MoveView, destEntry *dockwellv1.TrafficEntry) *dockwellv1.TrafficDnsMove {
	if v == nil {
		return nil
	}
	m := v.Move
	out := &dockwellv1.TrafficDnsMove{
		Phase:               dnsMovePhaseProto(m.Phase),
		FromProvider:        m.FromProvider,
		FromProviderKind:    m.FromProviderKind,
		FromZone:            m.FromZone,
		ToProvider:          m.ToProvider,
		ToProviderKind:      m.ToProviderKind,
		ToZone:              m.ToZone,
		ToWay:               resourcev1.RouteWay(m.ToWay),
		DestinationEntry:    destEntry,
		ExpectedNameservers: slices.Clone(m.ExpectedNameservers),
		ObservedNameservers: slices.Clone(m.ObservedNameservers),
		DelegationSplit:     m.DelegationSplit,
		Detail:              m.Detail,
		CanCancel:           v.CanCancel,
		CanFinish:           v.CanFinish,
		FromUnreadable:      v.FromUnreadable,
	}
	if !m.StartedAt.IsZero() {
		out.StartedAt = timestamppb.New(m.StartedAt)
	}
	if m.DelegatedAt != nil {
		out.DelegatedAt = timestamppb.New(*m.DelegatedAt)
	}
	if m.CheckedAt != nil {
		out.CheckedAt = timestamppb.New(*m.CheckedAt)
	}
	return out
}
