// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// CertificateRenewal is how a fleet domain whose DNS management was released
// renews its HTTPS certificate now (ADR 0138).
type CertificateRenewal struct {
	// Provider is the connection the route is pinned to renew through.
	Provider, ProviderKind string
	// Delegated is the connected provider public DNS points at, when Dockwell
	// could tell; empty otherwise.
	Delegated, DelegatedKind string
	// Checked says Dockwell could read public delegation just now.
	Checked bool
	// Follows says renewal goes through Delegated without a review.
	Follows bool
	// Unproven says the pinned provider can't prove the name for the route's
	// project now: it no longer serves the project or holds the zone.
	Unproven bool
	// Outside says public DNS points at Delegated, which is connected but
	// doesn't serve the route's project. With no Delegated, at more than one
	// such connection.
	Outside bool
	// Ambiguous says public DNS points at nameservers more than one connection
	// shares, holding different zones, so Dockwell can't tell which holds the
	// live one. Matches names them, and DelegatedKind is their kind when they
	// share one.
	Ambiguous bool
	Matches   []string
	// ExpiresAt is when the current certificate ends, zero for none.
	ExpiresAt time.Time
}

// delegatedMatch is the connected provider public DNS points at for domain.
// follows says renewal may go through it without another review, and outside
// that it doesn't serve the project. ambiguous says several connections
// holding different zones matched, so provider is empty and matches names them.
type delegatedMatch struct {
	provider, kind, zoneID      string
	matches                     []string
	follows, outside, ambiguous bool
}

// delegatedProvider reads which connected provider public DNS points at for
// domain's zone, verified by both the parent referral and public resolvers.
// Two connections to one zone share its nameservers, as every Hetzner
// connection does, so the connections are matched in turn (P1): first those
// renewal may follow (may), then the others serving project, then those
// outside it. The first group with a match answers, and pickDelegated chooses
// among several. checked is false when delegation couldn't be read or agreed.
func (p *Publisher) delegatedProvider(ctx context.Context, project, domain, pinned string, may renewalSet, fresh bool) (match delegatedMatch, checked bool) {
	if p.Delegation == nil || p.Providers == nil {
		return delegatedMatch{}, false
	}
	zone, best, err := p.bestProviders(ctx, "", strings.ToLower(strings.TrimSpace(domain)), "")
	if err != nil || len(best) == 0 {
		return delegatedMatch{}, false
	}
	delRes, err := p.cachedDelegation(ctx, zone, fresh)
	if err != nil || delRes.State != dnsproviders.DelegationAgreed || delRes.ParentState != dnsproviders.DelegationAgreed {
		return delegatedMatch{}, false
	}
	var followable, serving, outside []dnsproviders.ProviderZoneCandidate
	for _, m := range best {
		t, err := p.targetFrom(ctx, m.saved, zone)
		if err != nil {
			continue
		}
		c := dnsproviders.ProviderZoneCandidate{Provider: m.name, Kind: m.kind, Zone: t.zone.Name, ZoneID: t.zone.ID, Nameservers: t.zone.Nameservers}
		switch {
		case slices.Contains(may.names, m.name):
			followable = append(followable, c)
		case dnsprovider.Serves(m.saved.Spec, project):
			serving = append(serving, c)
		default:
			outside = append(outside, c)
		}
	}
	for i, group := range [][]dnsproviders.ProviderZoneCandidate{followable, serving, outside} {
		if in := matchingCandidates(delRes, group); len(in) > 0 {
			match = pickDelegated(in, pinned, may.holding)
			match.follows, match.outside = i == 0 && !match.ambiguous, i == 2
			return match, true
		}
	}
	return delegatedMatch{}, true
}

// pickDelegated chooses among the connections public DNS points at: the pinned
// one, else, when they hold one zone (several tokens on one account, or one
// account under two names), the one holding the route's released records, else
// the first by name. Any of those proves the name. Connections holding
// different zones behind shared nameservers are ambiguous.
func pickDelegated(in []dnsproviders.ProviderZoneCandidate, pinned string, holding []string) delegatedMatch {
	slices.SortFunc(in, func(a, b dnsproviders.ProviderZoneCandidate) int { return strings.Compare(a.Provider, b.Provider) })
	found := func(c *dnsproviders.ProviderZoneCandidate) delegatedMatch {
		return delegatedMatch{provider: c.Provider, kind: c.Kind, zoneID: c.ZoneID}
	}
	if i := slices.IndexFunc(in, func(c dnsproviders.ProviderZoneCandidate) bool { return c.Provider == pinned }); i >= 0 {
		return found(&in[i])
	}
	oneZone, oneKind := true, true
	for i := range in[1:] {
		c := &in[i+1]
		oneKind = oneKind && c.Kind == in[0].Kind
		oneZone = oneZone && oneKind && c.ZoneID == in[0].ZoneID
	}
	if oneZone {
		if i := slices.IndexFunc(in, func(c dnsproviders.ProviderZoneCandidate) bool { return slices.Contains(holding, c.Provider) }); i >= 0 {
			return found(&in[i])
		}
		return found(&in[0])
	}
	out := delegatedMatch{ambiguous: true}
	for i := range in {
		out.matches = append(out.matches, in[i].Provider)
	}
	if oneKind {
		out.kind = in[0].Kind
	}
	return out
}

// matchingCandidates are the candidates whose nameservers both the parent
// referral and the public resolvers point at.
func matchingCandidates(delegated dnsproviders.DelegationResult, candidates []dnsproviders.ProviderZoneCandidate) []dnsproviders.ProviderZoneCandidate {
	var out []dnsproviders.ProviderZoneCandidate
	for _, c := range candidates {
		if dnsproviders.NameserversMatch(delegated.Nameservers, c.Nameservers) && dnsproviders.NameserversMatch(delegated.ParentNameservers, c.Nameservers) {
			out = append(out, c)
		}
	}
	return out
}

// renewalSet is who a released fleet route may renew through without another
// review, by name: the pinned connection, one that names the route's project,
// and one where the route handed its records to the operator in the reviewed
// release (ADR 0138). holding names those last ones.
type renewalSet struct {
	names, holding []string
}

// renewalCandidates reads the route's renewalSet, among the connections that
// serve project and hold a zone for domain.
func (p *Publisher) renewalCandidates(ctx context.Context, routeID, project, domain, pinned string) (renewalSet, error) {
	all, err := p.Providers.All(ctx)
	if err != nil {
		return renewalSet{}, err
	}
	var released []store.ReleasedDNSRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		released, err = tx.ReleasedDNSRecordsOf(ctx, routeID)
		return err
	}); err != nil {
		return renewalSet{}, err
	}
	var out renewalSet
	for _, saved := range all {
		spec := saved.Spec
		if !dnsprovider.Serves(spec, project) || certificate.ZoneOf(spec.GetZones(), domain) == "" {
			continue
		}
		holds := slices.ContainsFunc(released, func(r store.ReleasedDNSRecord) bool {
			return r.Provider == saved.Name && strings.EqualFold(r.Name, domain)
		})
		if holds {
			out.holding = append(out.holding, saved.Name)
		}
		if holds || saved.Name == pinned || slices.Contains(spec.GetProjects(), project) {
			out.names = append(out.names, saved.Name)
		}
	}
	slices.Sort(out.names)
	slices.Sort(out.holding)
	return out, nil
}

func (p *Publisher) projectOfEnvironment(ctx context.Context, environment string) string {
	if p.ProjectOf == nil {
		return ""
	}
	project, err := p.ProjectOf(ctx, environment)
	if err != nil {
		return ""
	}
	return project
}

// MoveRenewal says which DNS provider proves single-domain DNS-01 renewals
// during an active DNS provider move, and why (ADR 0138, section 8, part d1).
type MoveRenewal struct {
	Provider     string
	ProviderKind string
	Reason       dockwellv1.TrafficDnsMoveRenewal_Reason
	HandedOff    bool
}

// activeMoveDestAuthorized reports whether the move's destination connection
// may prove domain for project, reusing revision.CertificateHeld (including
// released records) and certificate.RouteProof so planning and runtime agree
// (ADR 0138, #911, D8).
func (p *Publisher) activeMoveDestAuthorized(
	ctx context.Context,
	routeID, project, domain string,
	rt *resourcev1.Route,
) (dnsproviders.Saved, bool, error) {
	if p.Providers == nil || p.DB == nil || rt == nil || project == "" {
		return dnsproviders.Saved{}, false, nil
	}
	pub := rt.GetPublish()
	toProvider, toWay := pub.GetProvider(), pub.GetWay()
	if mv := pub.GetMove(); mv != nil {
		toProvider, toWay = mv.GetProvider(), mv.GetWay()
	}
	if toProvider == "" {
		return dnsproviders.Saved{}, false, nil
	}
	saved, err := p.Providers.Named(ctx, toProvider)
	if errors.Is(err, dnsproviders.ErrNoProvider) {
		return dnsproviders.Saved{}, false, nil
	}
	if err != nil {
		return dnsproviders.Saved{}, false, err
	}
	var held certificate.Held
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		held, err = revision.CertificateHeld(ctx, tx, routeID, rt)
		return err
	}); err != nil {
		return dnsproviders.Saved{}, false, err
	}
	destRoute := &resourcev1.Route{
		Domain:  domain,
		Publish: &resourcev1.RoutePublish{Provider: toProvider, Way: toWay},
	}
	proof, _, _ := certificate.RouteProof(
		map[string]*resourcev1.DnsProvider{toProvider: saved.Spec},
		destRoute,
		project,
		held,
	)
	if proof == "" {
		return dnsproviders.Saved{}, false, nil
	}
	return saved, true, nil
}

// followActiveMoveProof handles single-domain DNS-01 renewal handoff during an
// active DNS provider move (ADR 0138, section 8, part d1). handled is false
// only when the route is a released manual-DNS fleet route that should use
// slice 1's released-domain followable-set rules.
func (p *Publisher) followActiveMoveProof(ctx context.Context, routeID, project, domain string) (handled bool, provider, zoneID string) {
	if p.DB == nil {
		return false, "", ""
	}
	mc, err := p.loadMoveContext(ctx, domain)
	if err != nil {
		return false, "", ""
	}
	if mc.route != nil && mc.route.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT && mc.route.GetPublish().GetCertificateDnsProvider() != "" {
		return false, "", ""
	}
	if mc.route == nil || mc.routeID != routeID || mc.route.GetPublish().GetMove() == nil {
		return true, "", ""
	}
	if mc.hasExisting && (mc.existing.Phase == store.DNSMoveCancelling || mc.existing.Phase == store.DNSMoveReleasing) {
		return true, "", ""
	}
	if p.Providers == nil {
		return true, "", ""
	}
	toSaved, ok, err := p.activeMoveDestAuthorized(ctx, routeID, project, domain, mc.route)
	if err != nil || !ok {
		return true, "", ""
	}
	pub := mc.route.GetPublish()
	fromProvider, toProvider := pub.GetProvider(), pub.GetMove().GetProvider()

	var fromNS, toNS []string
	var fromZone, toZone, pinnedToZoneID string
	var lastConfirmedDest bool
	if mc.hasExisting && store.IsActiveDNSMovePhase(mc.existing.Phase) && mc.existing.FromProvider == fromProvider && mc.existing.ToProvider == toProvider {
		fromNS = dnsproviders.NormalizeNameservers(mc.existing.FromNameservers)
		toNS = dnsproviders.NormalizeNameservers(mc.existing.ExpectedNameservers)
		fromZone, toZone, pinnedToZoneID = mc.existing.FromZone, mc.existing.ToZone, mc.existing.ToZoneID
		lastConfirmedDest = mc.existing.ConfirmedState == delegationStateDestination
	}
	if len(toNS) == 0 || toZone == "" || pinnedToZoneID == "" {
		targetCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
		t, terr := p.targetFrom(targetCtx, toSaved, domain)
		cancel()
		if terr == nil {
			if pinnedToZoneID != "" && t.zone.ID != "" && t.zone.ID != pinnedToZoneID {
				return true, "", ""
			}
			if pinnedToZoneID == "" {
				pinnedToZoneID = t.zone.ID
			}
			if toZone == "" {
				toZone = t.zone.Name
			}
			if len(toNS) == 0 {
				toNS = dnsproviders.NormalizeNameservers(t.zone.Nameservers)
			}
		}
	}
	if len(fromNS) == 0 || fromZone == "" {
		if fromSaved, ferr := p.Providers.Named(ctx, fromProvider); ferr == nil {
			targetCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
			t, terr := p.targetFrom(targetCtx, fromSaved, domain)
			cancel()
			if terr == nil {
				if fromZone == "" {
					fromZone = t.zone.Name
				}
				if len(fromNS) == 0 {
					fromNS = dnsproviders.NormalizeNameservers(t.zone.Nameservers)
				}
			}
		}
	}
	fallback := func() (bool, string, string) {
		if lastConfirmedDest {
			return true, toProvider, pinnedToZoneID
		}
		return true, "", ""
	}
	if p.Delegation == nil {
		return fallback()
	}
	zone := cmp.Or(toZone, fromZone, certificate.ZoneOf(toSaved.Spec.GetZones(), domain))
	if zone == "" || len(fromNS) == 0 || len(toNS) == 0 || dnsproviders.NameserversMatch(toNS, fromNS) {
		return fallback()
	}
	checkCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
	defer cancel()
	delRes, err := p.Delegation.Delegation(checkCtx, zone)
	if err != nil {
		return fallback()
	}
	state, _, _ := classifyDelegation(delRes, fromNS, toNS)
	switch state {
	case delegationStateDestination:
		return true, toProvider, pinnedToZoneID
	case delegationStateSource:
		return true, "", ""
	default:
		// D3, D4: hand over only when parent and resolvers agree on a side;
		// while unsettled or unreadable, keep the last confirmed side.
		return fallback()
	}
}

// MoveRenewal says which DNS provider renews a moving domain's single-domain
// DNS-01 HTTPS certificate from the move's evaluated view without running extra
// live DNS queries (ADR 0138, section 8, part d1).
func (p *Publisher) MoveRenewal(
	ctx context.Context,
	view *MoveView,
	routeID, project, domain string,
	rt *resourcev1.Route,
) (*MoveRenewal, error) {
	if view == nil || rt == nil || view.Move.Phase == store.DNSMoveReleasing {
		return nil, nil
	}
	m := view.Move
	_, destAuth, err := p.activeMoveDestAuthorized(ctx, routeID, project, domain, rt)
	if err != nil {
		return nil, err
	}
	src := func(reason dockwellv1.TrafficDnsMoveRenewal_Reason) *MoveRenewal {
		return &MoveRenewal{Provider: m.FromProvider, ProviderKind: m.FromProviderKind, Reason: reason}
	}
	dst := func(reason dockwellv1.TrafficDnsMoveRenewal_Reason) *MoveRenewal {
		return &MoveRenewal{Provider: m.ToProvider, ProviderKind: m.ToProviderKind, Reason: reason, HandedOff: true}
	}
	switch m.Phase {
	case store.DNSMoveFinishing:
		if !destAuth {
			return &MoveRenewal{Provider: m.ToProvider, ProviderKind: m.ToProviderKind, Reason: dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE}, nil
		}
		if m.ToUnreadable {
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE), nil
		}
		return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_SWITCHED), nil
	case store.DNSMoveCancelling:
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_CANCELLING), nil
	}
	if moveUsesDestinationRenewal(m) {
		if !destAuth {
			return &MoveRenewal{Provider: m.ToProvider, ProviderKind: m.ToProviderKind, Reason: dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE}, nil
		}
		if m.ToUnreadable {
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE), nil
		}
		switch m.DelegationState {
		case delegationStateDestination:
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION), nil
		case delegationStateReturning, delegationStateSplit, delegationStateMixed, delegationStateParentMismatch, delegationStateOther:
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED), nil
		default:
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE), nil
		}
	}
	switch m.DelegationState {
	case delegationStateSource:
		if m.EverDelegated {
			return src(dockwellv1.TrafficDnsMoveRenewal_REASON_RETURNED_TO_SOURCE), nil
		}
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE), nil
	case delegationStateSplit, delegationStateMixed, delegationStateParentMismatch, delegationStateOther, delegationStateReturning:
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED), nil
	case "":
		if m.CheckedAt == nil {
			return src(dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE), nil
		}
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE), nil
	default:
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE), nil
	}
}

// FollowCertificateProof is the provider a moving or released single-domain
// DNS-01 route renews its certificate through at this renewal, read fresh from
// public DNS. Empty keeps the route's provider or pin (ADR 0138, Q4 & part d1).
func (p *Publisher) FollowCertificateProof(ctx context.Context, routeID, environment, domain, pinned string) (provider, zoneID string) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	project := p.projectOfEnvironment(ctx, environment)
	if handled, prov, zID := p.followActiveMoveProof(ctx, routeID, project, domain); handled {
		return prov, zID
	}
	may, err := p.renewalCandidates(ctx, routeID, project, domain, pinned)
	if err != nil || len(may.names) == 0 {
		return "", ""
	}
	match, checked := p.delegatedProvider(ctx, project, domain, pinned, may, true)
	if !checked || !match.follows {
		return "", ""
	}
	return match.provider, match.zoneID
}

// RenewalOf says how a released fleet route renews its HTTPS certificate, from
// the same delegation check renewal makes, read from the short interactive
// cache unless fresh.
func (p *Publisher) RenewalOf(ctx context.Context, routeID, environment, domain string, pub *resourcev1.RoutePublish, fresh bool) (*CertificateRenewal, error) {
	pinned := pub.GetCertificateDnsProvider()
	out := &CertificateRenewal{Provider: pinned, ProviderKind: p.providerKindOf(ctx, pinned)}
	project := p.projectOfEnvironment(ctx, environment)
	may, err := p.renewalCandidates(ctx, routeID, project, domain, pinned)
	if err != nil {
		return nil, err
	}
	match, checked := p.delegatedProvider(ctx, project, domain, pinned, may, fresh)
	out.Checked, out.Delegated, out.DelegatedKind, out.Follows = checked, match.provider, match.kind, match.follows
	out.Outside, out.Ambiguous, out.Matches = match.outside, match.ambiguous, match.matches
	out.Unproven = !slices.Contains(may.names, pinned)
	if p.FleetCertificateExpiry != nil {
		if expires, err := p.FleetCertificateExpiry(ctx, domain); err == nil {
			out.ExpiresAt = expires
		}
	}
	return out, nil
}

// CertificateProofZone checks that provider can prove domain's certificate for
// project and returns the zone ID it holds the domain in.
func (p *Publisher) CertificateProofZone(ctx context.Context, project, domain, provider string) (string, error) {
	t, err := p.resolveProviderTarget(ctx, project, domain, provider, nil)
	if err != nil {
		return "", err
	}
	return t.zone.ID, nil
}

// certificateProofStep reviews moving a released fleet domain's certificate
// proof to another provider. It writes nothing at a provider. An install admin
// approves it with a passkey, as it lets that provider prove the name.
func (p *Publisher) certificateProofStep(ctx context.Context, r revision.PublishRoute) (resource.Step, bool) {
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if r.After.GetFleet() == nil || certificate.RoutePublisher(r.After) != "" || before.GetCertificateDnsProvider() == "" ||
		after.GetCertificateDnsProvider() == "" || before.GetCertificateDnsProvider() == after.GetCertificateDnsProvider() {
		return resource.Step{}, false
	}
	domain := r.After.GetDomain()
	ps := resource.ProviderStep{
		Provider: after.GetCertificateDnsProvider(), ProviderKind: p.providerKindOf(ctx, after.GetCertificateDnsProvider()),
		Action: resource.ProviderMoveCertificateProof, Name: domain, Target: domain, ZoneID: after.GetCertificateDnsZoneId(),
		Was: before.GetCertificateDnsProvider(), To: after.GetCertificateDnsProvider(),
	}
	return step(r, resource.ActionUpdate, ps, resource.Access{
		Kind: resource.AccessCertificateProof, Path: domain, Address: ps.Provider, Detail: ps.Was, Type: ps.ProviderKind,
	}), true
}
