// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"slices"
	"strings"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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

// FollowCertificateProof is the provider a released fleet route renews its
// certificate through at this renewal: the one public DNS points at, read
// fresh, when it is one the route may renew through. Empty keeps the pin
// (ADR 0138, Q4).
func (p *Publisher) FollowCertificateProof(ctx context.Context, routeID, environment, domain, pinned string) (provider, zoneID string) {
	project := p.projectOfEnvironment(ctx, environment)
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
