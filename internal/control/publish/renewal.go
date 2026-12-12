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
	// shares, so Dockwell can't tell which holds the live zone.
	Ambiguous bool
	// ExpiresAt is when the current certificate ends, zero for none.
	ExpiresAt time.Time
}

// delegatedMatch is the connected provider public DNS points at for domain;
// outside says it doesn't serve the project, and ambiguous that more than one
// connection matched, so provider is empty.
type delegatedMatch struct {
	provider, kind, zoneID string
	outside, ambiguous     bool
}

// delegatedProvider reads which connected provider public DNS points at for
// domain's zone, verified by both the parent referral and public resolvers.
// Two connections to one zone share its nameservers, as every Hetzner
// connection does, so the providers serving project are matched first, and the
// pinned one wins among several that match. Only when none serving the project
// matches are the others asked, and the match is marked outside (Q1). checked
// is false when delegation couldn't be read or agreed.
func (p *Publisher) delegatedProvider(ctx context.Context, project, domain, pinned string, fresh bool) (match delegatedMatch, checked bool) {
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
	var serving, outside []dnsproviders.ProviderZoneCandidate
	for _, m := range best {
		t, err := p.targetFrom(ctx, m.saved, zone)
		if err != nil {
			continue
		}
		c := dnsproviders.ProviderZoneCandidate{Provider: m.name, Kind: m.kind, Zone: t.zone.Name, ZoneID: t.zone.ID, Nameservers: t.zone.Nameservers}
		if dnsprovider.Serves(m.saved.Spec, project) {
			serving = append(serving, c)
		} else {
			outside = append(outside, c)
		}
	}
	found := func(c dnsproviders.ProviderZoneCandidate, out bool) delegatedMatch {
		return delegatedMatch{provider: c.Provider, kind: c.Kind, zoneID: c.ZoneID, outside: out}
	}
	switch in := matchingCandidates(delRes, serving); {
	case len(in) == 1:
		return found(in[0], false), true
	case len(in) > 1:
		if i := slices.IndexFunc(in, func(c dnsproviders.ProviderZoneCandidate) bool { return c.Provider == pinned }); i >= 0 {
			return found(in[i], false), true
		}
		return delegatedMatch{ambiguous: true}, true
	}
	switch out := matchingCandidates(delRes, outside); {
	case len(out) == 1:
		return found(out[0], true), true
	case len(out) > 1:
		return delegatedMatch{outside: true, ambiguous: true}, true
	}
	return delegatedMatch{}, true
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

// renewalCandidates are the connected providers a released fleet route may
// renew through without another review: the pinned one, one that names the
// route's project, and one where the route handed its records to the operator
// in the reviewed release (ADR 0138).
func (p *Publisher) renewalCandidates(ctx context.Context, routeID, project, domain, pinned string) ([]string, error) {
	all, err := p.Providers.All(ctx)
	if err != nil {
		return nil, err
	}
	var released []store.ReleasedDNSRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		released, err = tx.ReleasedDNSRecordsOf(ctx, routeID)
		return err
	}); err != nil {
		return nil, err
	}
	var out []string
	for _, saved := range all {
		spec := saved.Spec
		if !dnsprovider.Serves(spec, project) || certificate.ZoneOf(spec.GetZones(), domain) == "" {
			continue
		}
		if saved.Name == pinned || slices.Contains(spec.GetProjects(), project) ||
			slices.ContainsFunc(released, func(r store.ReleasedDNSRecord) bool {
				return r.Provider == saved.Name && strings.EqualFold(r.Name, domain)
			}) {
			out = append(out, saved.Name)
		}
	}
	slices.Sort(out)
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
	candidates, err := p.renewalCandidates(ctx, routeID, project, domain, pinned)
	if err != nil || len(candidates) == 0 {
		return "", ""
	}
	match, checked := p.delegatedProvider(ctx, project, domain, pinned, true)
	if !checked || match.outside || !slices.Contains(candidates, match.provider) {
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
	candidates, err := p.renewalCandidates(ctx, routeID, project, domain, pinned)
	if err != nil {
		return nil, err
	}
	match, checked := p.delegatedProvider(ctx, project, domain, pinned, fresh)
	out.Checked, out.Delegated, out.DelegatedKind, out.Outside, out.Ambiguous = checked, match.provider, match.kind, match.outside, match.ambiguous
	out.Follows = match.provider != "" && !match.outside && slices.Contains(candidates, match.provider)
	out.Unproven = !slices.Contains(candidates, pinned)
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
