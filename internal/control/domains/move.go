// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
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
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// PlanDnsProviderMove plans starting, cancelling or finishing a live domain's
// move from one DNS provider to another, whether it's served from every server
// or from one (ADR 0138, section 8, part b).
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
	// The route that publishes the domain: its fleet route, or its route at /
	// on the one server that serves it.
	var pubRoute *boundRoute
	for i := range b.routes {
		br := &b.routes[i]
		if br.spec.GetPublish() != nil && (pubRoute == nil || br.spec.GetFleet() != nil && pubRoute.spec.GetFleet() == nil) {
			pubRoute = br
		}
	}
	released := m.GetAction() == dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE ||
		m.GetAction() == dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF
	if pubRoute == nil || (pubRoute.spec.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT && !released) {
		return nil, authapi.Invalid(fmt.Errorf("%s isn't published through a connected DNS provider, so there are no managed records to move", domain))
	}
	curPub := pubRoute.spec.GetPublish()
	if curPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS && curPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_PROXY && curPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT {
		return nil, authapi.Invalid(fmt.Errorf("%s is published through a tunnel, so Dockwell can't move its DNS provider directly", domain))
	}

	from, to := curPub.GetProvider(), cmp.Or(curPub.GetMove().GetProvider(), strings.TrimSpace(m.GetDnsProvider()))
	_, kinds := h.allProviderZonesAndKinds(ctx)
	if err := publish.GuardedMoveRefusal(domain, kinds[from], kinds[to], released); err != nil {
		return nil, authapi.Invalid(err)
	}
	if m.GetBatchId() != "" {
		// Check the stored kinds before building a live view, which contacts both providers.
		var batch store.DNSMoveBatch
		err := h.db.View(ctx, func(tx *store.Tx) error { var e error; batch, e = tx.DNSMoveBatchOf(ctx, m.GetBatchId()); return e })
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		if batch.Phase == store.DNSMoveBatchActive {
			if err := publish.GuardedMoveRefusal(domain, cmp.Or(batch.FromProviderKind, kinds[batch.FromProvider]), cmp.Or(batch.ToProviderKind, kinds[batch.ToProvider]), released); err != nil {
				return nil, authapi.Invalid(err)
			}
		}
	}
	if m.GetZoneBatch() || m.GetBatchId() != "" || m.GetAction() == dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_JOIN_BATCH {
		return h.planDNSMoveBatch(ctx, m, b, pubRoute)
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
		fromLabel, toLabel := h.moveProviderLabels(ctx, curPub.GetProvider(), toProvider)
		var joinBatchID string
		fromZones := h.providerZones(ctx, curPub.GetProvider())
		if fromZone := longestCoveringZone(fromZones, domain); fromZone != "" {
			if activeBatch, berr := h.Cloudflare.ActiveBatchForZone(ctx, curPub.GetProvider(), fromZone); berr != nil {
				return nil, berr
			} else if activeBatch != nil {
				if activeBatch.ToProvider != toProvider {
					_, activeToLabel := h.moveProviderLabels(ctx, curPub.GetProvider(), activeBatch.ToProvider)
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s already has a zone move in progress to %s, so %s can't move to %s at the same time. Join, finish or cancel %s's move first", fromZone, activeToLabel, domain, toLabel, fromZone))
				}
				// Z8: refuse auto-joining a batch that is already cancelling, finishing or releasing.
				if bv, bverr := h.Cloudflare.BatchViewByID(ctx, activeBatch.ID); bverr != nil {
					return nil, bverr
				} else if bv != nil && isTerminatingBatchPhase(bv.Phase) {
					return nil, connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("%s's zone move is already %s, so %s can't join it", fromZone, terminatingBatchWords(bv.Phase), domain))
				}
				joinBatchID = activeBatch.ID
			}
		}
		next.Publish.Move = &resourcev1.RouteDnsMove{
			Provider:  toProvider,
			Way:       toWay,
			TakesOver: m.GetTakesOver(),
			BatchId:   joinBatchID,
		}
		next.Publish.ReleasePrevious = false
		next.Publish.ReleaseMove = false
		if info, err := h.Cloudflare.CheckMoveStart(ctx, b.projectID, domain, curPub.GetProvider(), toProvider, toWay); err == nil && info != nil {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_start",
				Ref:     ref,
				Names:   []string{domain, fromLabel, toLabel, info.ToZone},
				Message: fmt.Sprintf("Writes matching records for %s at %s while keeping %s live. Once destination records are live and DNSSEC checks pass, Traffic path will show %s's nameservers for %s to enter at your registrar", domain, toLabel, fromLabel, toLabel, info.ToZone),
			})
			if info.DNSSECActive {
				notes = append(notes, revision.Note{
					Reason:  "dns_move_dnssec",
					Ref:     ref,
					Names:   []string{domain, info.FromZone, fromLabel},
					Message: fmt.Sprintf("%s is signed with DNSSEC at %s. Remove the DS record at your registrar before turning off DNSSEC and changing nameservers", info.FromZone, fromLabel),
				})
			}
		}
		if summary == "" {
			summary = fmt.Sprintf("Start moving %s DNS from %s to %s", domain, fromLabel, toLabel)
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_CANCEL:
		mv := curPub.GetMove()
		retrying := mv == nil
		if retrying {
			view, err := h.Cloudflare.MoveStatus(ctx, domain, false, false)
			if err != nil {
				return nil, err
			}
			if view != nil && view.Move.Phase == store.DNSMoveCancelling {
				mv = &resourcev1.RouteDnsMove{Provider: view.Move.ToProvider}
			}
		}
		if mv == nil {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: domain, Cancel: true},
				Message: domain + " has no active DNS provider move to cancel",
			})
		}
		fromLabel, toLabel := h.moveProviderLabels(ctx, curPub.GetProvider(), mv.GetProvider())
		next.Publish.CancelDnsMove = retrying
		next.Publish.Move = nil
		next.Publish.ReleasePrevious = false
		next.Publish.ReleaseMove = m.GetReleaseWithoutDelete()
		if m.GetReleaseWithoutDelete() {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_cancel_release",
				Ref:     ref,
				Names:   []string{domain, fromLabel, toLabel},
				Message: fmt.Sprintf("Keeps %s serving through %s and lets go of the new records at %s without contacting %s", domain, fromLabel, toLabel, toLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Cancel moving %s DNS to %s and release new records", domain, toLabel)
			}
		} else {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_cancel",
				Ref:     ref,
				Names:   []string{domain, fromLabel, toLabel},
				Message: fmt.Sprintf("Removes Dockwell's records for %s at %s and keeps %s serving", domain, toLabel, fromLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Cancel moving %s DNS to %s", domain, toLabel)
			}
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_FINISH:
		mv := curPub.GetMove()
		retrying := mv == nil
		fromProvider := curPub.GetProvider()
		if retrying {
			view, err := h.Cloudflare.MoveStatus(ctx, domain, false, false)
			if err != nil {
				return nil, err
			}
			if view != nil && view.Move.Phase == store.DNSMoveFinishing {
				fromProvider = view.Move.FromProvider
				mv = &resourcev1.RouteDnsMove{Provider: curPub.GetProvider(), Way: curPub.GetWay(), TakesOver: curPub.GetTakesOver()}
			}
		}
		if mv == nil {
			return nil, h.Changes.Error(ctx, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: domain},
				Message: domain + " has no active DNS provider move to finish",
			})
		}
		toProvider := mv.GetProvider()
		fromLabel, toLabel := h.moveProviderLabels(ctx, fromProvider, toProvider)
		next.Publish = &resourcev1.RoutePublish{
			Provider:        toProvider,
			Way:             mv.GetWay(),
			TakesOver:       mv.GetTakesOver(),
			ReleasePrevious: m.GetReleaseWithoutDelete(),
			FinishDnsMove:   retrying,
		}
		if m.GetReleaseWithoutDelete() {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_finish_release",
				Ref:     ref,
				Names:   []string{domain, fromLabel, toLabel},
				Message: fmt.Sprintf("Switches %s to %s and lets go of the old records at %s without contacting %s", domain, toLabel, fromLabel, fromLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Finish moving %s DNS to %s and release old records", domain, toLabel)
			}
		} else {
			notes = append(notes, revision.Note{
				Reason:  "dns_move_finish",
				Ref:     ref,
				Names:   []string{domain, fromLabel, toLabel},
				Message: fmt.Sprintf("Switches %s to %s and removes Dockwell's old records at %s", domain, toLabel, fromLabel),
			})
			if summary == "" {
				summary = fmt.Sprintf("Finish moving %s DNS to %s", domain, toLabel)
			}
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_RELEASE:
		if !callerIsInstallAdmin(ctx) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("an install admin can release DNS management"))
		}
		next.Publish = &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true}
		// A fleet certificate renews by DNS-01, so its provider stays pinned. A
		// domain served from one server renews on its server (part b).
		if next.GetTls() == "" && next.GetFleet() != nil {
			provider, zone, err := h.Cloudflare.ReleaseCertificateProvider(ctx, b.projectID, domain, curPub)
			if err != nil {
				return nil, h.Changes.Error(ctx, err)
			}
			next.Publish.CertificateDnsProvider, next.Publish.CertificateDnsZoneId = provider, zone
		}
		if summary == "" {
			summary = "Release DNS management for " + domain
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_MOVE_CERTIFICATE_PROOF:
		if !callerIsInstallAdmin(ctx) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("an install admin can choose which DNS provider renews this domain's HTTPS certificate"))
		}
		pinned := curPub.GetCertificateDnsProvider()
		if curPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT || pinned == "" {
			return nil, authapi.Invalid(fmt.Errorf("%s renews its HTTPS certificate through the DNS provider that publishes it. Move its DNS provider from Traffic path instead", domain))
		}
		provider := strings.TrimSpace(m.GetDnsProvider())
		if provider == "" {
			return nil, authapi.Invalid(errors.New("pick the DNS provider to renew through"))
		}
		if provider == pinned {
			return nil, authapi.Invalid(fmt.Errorf("%s already renews its HTTPS certificate through %s", domain, provider))
		}
		zone, err := h.Cloudflare.CertificateProofZone(ctx, b.projectID, domain, provider)
		if err != nil {
			return nil, authapi.Invalid(err)
		}
		next.Publish.CertificateDnsProvider, next.Publish.CertificateDnsZoneId = provider, zone
		if summary == "" {
			_, label := h.moveProviderLabels(ctx, pinned, provider)
			summary = fmt.Sprintf("Renew HTTPS for %s through %s", domain, label)
		}

	case dockwellv1.DnsProviderMoveAction_DNS_PROVIDER_MOVE_ACTION_DISABLE_DNSSEC:
		if !callerIsInstallAdmin(ctx) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("an install admin can turn off DNSSEC for this zone"))
		}
		if curPub.GetMove() == nil {
			return nil, authapi.Invalid(errors.New("this domain has no active DNS move"))
		}
		next.Publish.DisableMoveDnssec = true
		if summary == "" {
			summary = fmt.Sprintf("Turn off DNSSEC before moving %s DNS", domain)
		}

	default:
		return nil, authapi.Invalid(errors.New("say whether to start, cancel, finish or release the DNS provider move, or which provider renews its certificate"))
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

func moveProviderLabel(kind, name string, disambiguate bool) string {
	display := dnsprovider.DisplayName(kind)
	if display == "" {
		return name
	}
	if disambiguate && name != "" {
		return fmt.Sprintf("%s (%s)", display, name)
	}
	return display
}

func (h *Handler) moveProviderLabels(ctx context.Context, fromProv, toProv string) (fromLabel, toLabel string) {
	kinds := h.providerKinds(ctx)
	fromKind := kinds[fromProv]
	toKind := kinds[toProv]
	sameKind := fromKind != "" && fromKind == toKind && fromProv != toProv
	return moveProviderLabel(fromKind, fromProv, sameKind), moveProviderLabel(toKind, toProv, sameKind)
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
	case store.DNSMoveCancelling:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_CANCELLING
	case store.DNSMoveReleasing:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_RELEASING
	case store.DNSMoveFinishing:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_FINISHING
	case store.DNSMoveFinished:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_FINISHED
	case store.DNSMoveCancelled:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_CANCELLED
	default:
		return dockwellv1.DnsMovePhase_DNS_MOVE_PHASE_UNSPECIFIED
	}
}

func trafficDNSMoveProto(v *publish.MoveView, destEntry *dockwellv1.TrafficEntry, servers map[string]*dockwellv1.Server) *dockwellv1.TrafficDnsMove {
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
		ObservedNameservers: slices.Clone(m.ObservedNameservers),
		DelegationSplit:     m.DelegationSplit,
		Detail:              m.Detail,
		CanCancel:           v.CanCancel,
		CanFinish:           v.CanFinish,
		FromUnreadable:      v.FromUnreadable,
		ToUnreadable:        v.ToUnreadable,
		DnssecActive:        v.DNSSECActive,
		CanDisableDnssec:    v.DetailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE,
		DetailCode:          v.DetailCode,
		DetailNameserver:    m.DetailNameserver,
		DetailRecordType:    m.DetailRecordType,
		DetailAddress:       m.DetailAddress,
		DetailProvider:      m.DetailProvider,
		CancelBlockedCode:   v.CancelBlockedCode,
	}
	for _, g := range m.Gaps {
		gap := &dockwellv1.TrafficDnsMoveGap{
			Provider: g.Provider, Code: publish.DetailCodeFromString(g.Code),
			Nameserver: g.Nameserver, RecordType: g.RecordType, Address: g.Address, ServerId: g.ServerID, Full: g.Full,
		}
		switch g.Side {
		case store.DNSMoveSource:
			gap.Side, gap.ProviderKind = dockwellv1.TrafficDnsMoveGap_SIDE_SOURCE, m.FromProviderKind
		case store.DNSMoveDestination:
			gap.Side, gap.ProviderKind = dockwellv1.TrafficDnsMoveGap_SIDE_DESTINATION, m.ToProviderKind
		case store.DNSMoveOther:
			gap.Side = dockwellv1.TrafficDnsMoveGap_SIDE_OTHER
		}
		if srv := servers[g.ServerID]; srv != nil {
			gap.ServerName = srv.GetName()
		}
		out.Gaps = append(out.Gaps, gap)
	}
	// The nameservers to set: once the destination holds every record, and
	// whenever the registrar needs those exact nameservers set (A5, N8).
	if m.Phase == store.DNSMoveDualPublished && !v.DNSSECActive && !v.ToUnreadable && showsExpectedNameservers(v.DetailCode) {
		out.ExpectedNameservers = slices.Clone(m.ExpectedNameservers)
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
	if v.FinishReadyAt != nil {
		out.FinishReadyAt = timestamppb.New(*v.FinishReadyAt)
	}
	if v.CancelReadyAt != nil {
		out.CancelReadyAt = timestamppb.New(*v.CancelReadyAt)
	}
	if v.DNSSECReadyAt != nil {
		out.DnssecReadyAt = timestamppb.New(*v.DNSSECReadyAt)
	}
	return out
}

// showsExpectedNameservers says code is a dual-published state whose fix is to
// set the destination's nameservers at the registrar, so Traffic path and alert
// cards offer Copy nameservers (A5, N8).
func showsExpectedNameservers(code dockwellv1.DnsMoveDetailCode) bool {
	switch code {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN:
		return true
	default:
		return false
	}
}

func trafficRenewalProto(r *publish.CertificateRenewal) *dockwellv1.TrafficCertificateRenewal {
	out := &dockwellv1.TrafficCertificateRenewal{
		Proof:    dockwellv1.CertificateProof_CERTIFICATE_PROOF_DNS,
		Provider: r.Provider, ProviderKind: r.ProviderKind, DelegatedProvider: r.Delegated, DelegatedProviderKind: r.DelegatedKind,
		Checked: r.Checked, Follows: r.Follows, ProviderUnproven: r.Unproven, DelegatedOutside: r.Outside, DelegatedAmbiguous: r.Ambiguous,
		MatchingProviders: r.Matches,
	}
	if !r.ExpiresAt.IsZero() {
		out.ExpiresAt = timestamppb.New(r.ExpiresAt)
	}
	return out
}

// moveCertificateRenewal computes TrafficDnsMove.certificate_renewal when the
// moving domain's HTTPS certificate is a single-domain DNS-01 certificate
// (ADR 0138, part d1), or a shared wildcard certificate moving with the
// domain's active zone batch (ADR 0138, part d2).
func (h *Handler) moveCertificateRenewal(ctx context.Context, plan *trafficDomainPlan, view *publish.MoveView) (*dockwellv1.TrafficDnsMoveRenewal, error) {
	if h.Cloudflare == nil || view == nil || view.Move.Phase == store.DNSMoveReleasing {
		return nil, nil
	}
	var br *boundRoute
	for i := range plan.routes {
		r := &plan.routes[i]
		if r.res.ID == view.Move.RouteID {
			br = r
			break
		}
		if r.spec.GetPublish() != nil && (br == nil || r.spec.GetFleet() != nil && br.spec.GetFleet() == nil) {
			br = r
		}
	}
	if br == nil || br.spec.GetTls() == ingress.TLSOff {
		return nil, nil
	}
	var projectID string
	var shared []certificate.Shared
	sharedScope := map[string]string{}
	var singleNeedsDNS bool
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		env, err := tx.GetResourceByID(ctx, br.res.Scope)
		if err != nil {
			return err
		}
		projectID = env.Scope
		if br.spec.GetFleet() == nil {
			autos, err := revision.Proofs(ctx, tx)
			if err != nil {
				return err
			}
			singleNeedsDNS = cmp.Or(br.spec.GetProof(), autos[br.res.Scope+"/"+br.res.Name]) == route.ProofDNS
			if !singleNeedsDNS {
				return nil
			}
		}
		stored, err := tx.ListKind(ctx, string(certificate.Kind))
		if err != nil {
			return err
		}
		for i := range stored {
			r := &stored[i]
			if r.Spec == nil {
				continue
			}
			plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			spec, err := h.kinds.Decode(certificate.Kind, plain)
			if err != nil {
				return err
			}
			if c, ok := spec.(*resourcev1.DnsCertificate); ok {
				shared = append(shared, certificate.Shared{ID: r.ID, Name: r.Name, Spec: c})
				sharedScope[r.ID] = r.Scope
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if br.spec.GetFleet() == nil && !singleNeedsDNS {
		return nil, nil
	}
	if len(shared) > 0 && len(br.placed) > 0 {
		slices.SortFunc(shared, func(a, b certificate.Shared) int { return strings.Compare(a.Name, b.Name) })
		var controlServer string
		if h.Certificates != nil && h.Certificates.ControlServer != nil {
			controlServer = h.Certificates.ControlServer()
		}
		var panels []string
		if h.PanelDomains != nil {
			panels = h.PanelDomains()
		}
		allShared := true
		var servedCert certificate.Shared
		for _, server := range br.placed {
			c, ok := certificate.Serving(shared, plan.domain, projectID, server, controlServer, panels)
			if !ok {
				allShared = false
				break
			}
			if servedCert.ID == "" {
				servedCert = c
			}
		}
		if allShared {
			if view.Move.BatchID == "" || servedCert.Spec == nil {
				return nil, nil
			}
			bv, err := h.Cloudflare.BatchViewByID(ctx, view.Move.BatchID)
			if err != nil || bv == nil {
				return nil, err
			}
			zc := publish.ZoneCertificate{
				ID:    servedCert.ID,
				Scope: sharedScope[servedCert.ID],
				Name:  servedCert.Name,
				Spec:  servedCert.Spec,
			}
			inBatch := servedCert.Spec.GetDnsProvider() == bv.Batch.ToProvider
			if !inBatch {
				memberRouteIDs := make([]string, 0, len(bv.Members))
				for i := range bv.Members {
					if bv.Members[i].Move.RouteID != "" {
						memberRouteIDs = append(memberRouteIDs, bv.Members[i].Move.RouteID)
					}
				}
				pz, pk := h.allProviderZonesAndKinds(ctx)
				fromZoneID := bv.Batch.FromZoneID
				fromKind := bv.Batch.FromProviderKind
				if fromZoneID == "" {
					if err := h.db.View(ctx, func(tx *store.Tx) error {
						zid, rk, _ := publish.ResolveFromZoneID(ctx, tx, bv.Batch.Zone, bv.Batch.FromProvider, fromKind, memberRouteIDs)
						if zid != "" {
							fromZoneID = zid
						}
						if rk != "" && fromKind == "" {
							fromKind = rk
						}
						return nil
					}); err != nil {
						return nil, err
					}
				}
				hold := publish.ClassifyZoneCertificates(ctx, nil, publish.ZoneCertificateHoldQuery{
					Zone:             bv.Batch.Zone,
					FromProvider:     bv.Batch.FromProvider,
					FromProviderKind: fromKind,
					FromZoneID:       fromZoneID,
					ToProvider:       bv.Batch.ToProvider,
					FromZones:        pz[bv.Batch.FromProvider],
					ProviderZones:    pz,
					ProviderKinds:    pk,
					ZoneIDOf:         h.Cloudflare.ZoneIDOf,
				}, []publish.ZoneCertificate{zc})
				inBatch = len(hold.Moving) > 0
			}
			if !inBatch {
				return nil, nil
			}
			mr, err := h.Cloudflare.BatchCertificateRenewal(ctx, bv, zc)
			if err != nil || mr == nil {
				return nil, err
			}
			var matchingPatterns []string
			for _, n := range servedCert.Spec.GetDomains() {
				if certificate.Covers(strings.ToLower(n), strings.ToLower(plan.domain)) {
					matchingPatterns = append(matchingPatterns, n)
				}
			}
			return &dockwellv1.TrafficDnsMoveRenewal{
				Provider:           mr.Provider,
				ProviderKind:       mr.ProviderKind,
				Reason:             mr.Reason,
				HandedOff:          mr.HandedOff,
				CertificateName:    servedCert.Name,
				CertificateDomains: matchingPatterns,
			}, nil
		}
	}
	mr, err := h.Cloudflare.MoveRenewal(ctx, view, br.res.ID, projectID, plan.domain, br.spec)
	if err != nil || mr == nil {
		return nil, err
	}
	return &dockwellv1.TrafficDnsMoveRenewal{
		Provider:     mr.Provider,
		ProviderKind: mr.ProviderKind,
		Reason:       mr.Reason,
		HandedOff:    mr.HandedOff,
	}, nil
}
