// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type releaseProof struct {
	provider, zoneID string
	verified         bool
	// confirmedAt is when public DNS last pointed at provider, for a proof
	// Dockwell can't verify now.
	confirmedAt *time.Time
}

// ReleaseCertificateProvider selects the DNS-01 pin to review with the release.
// With no fresh match it preserves the existing pin or managed provider.
func (p *Publisher) ReleaseCertificateProvider(ctx context.Context, project, domain string, pub *resourcev1.RoutePublish) (provider, zoneID string, err error) {
	move, err := p.readReleaseMove(ctx, domain)
	if err != nil {
		return "", "", err
	}
	proof, err := p.proofForRelease(ctx, project, domain, pub, move)
	return proof.provider, proof.zoneID, err
}

func (p *Publisher) readReleaseMove(ctx context.Context, domain string) (store.DNSProviderMove, error) {
	var move store.DNSProviderMove
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		move, err = tx.DNSProviderMoveOf(ctx, domain)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
	return move, err
}

func (p *Publisher) proofForRelease(ctx context.Context, project, domain string, pub *resourcev1.RoutePublish, move store.DNSProviderMove) (releaseProof, error) {
	current := cmp.Or(pub.GetCertificateDnsProvider(), pub.GetProvider())
	other := move.ToProvider
	if !store.IsActiveDNSMovePhase(move.Phase) {
		move = store.DNSProviderMove{}
		other = pub.GetMove().GetProvider()
	} else if current == move.ToProvider {
		other = move.FromProvider
	}
	pinned := func(provider string) string {
		switch provider {
		case pub.GetCertificateDnsProvider():
			return pub.GetCertificateDnsZoneId()
		case move.FromProvider:
			return move.FromZoneID
		case move.ToProvider:
			return move.ToZoneID
		}
		return ""
	}
	// Without a reading now, renewal stays where public DNS was last confirmed:
	// the destination once delegation moved there, the current provider when
	// no reading ever confirmed either side (Q3).
	fallback := releaseProof{provider: current, zoneID: pinned(current)}
	if at := move.DelegationConfirmedAt; at != nil {
		switch move.ConfirmedState {
		case delegationStateDestination:
			fallback = releaseProof{provider: move.ToProvider, zoneID: move.ToZoneID, confirmedAt: at}
		case delegationStateSource:
			fallback = releaseProof{provider: move.FromProvider, zoneID: move.FromZoneID, confirmedAt: at}
		}
	}
	checks := map[string]dnsproviders.DelegationResult{}
	var matching []releaseProof
	for _, provider := range []string{current, other} {
		if provider == "" || p.Providers == nil {
			continue
		}
		saved, err := p.Providers.Named(ctx, provider)
		if err != nil || !dnsprovider.Serves(saved.Spec, project) || certificate.ZoneOf(saved.Spec.GetZones(), domain) == "" {
			if provider == fallback.provider {
				fallback = releaseProof{}
			}
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
		t, err := p.targetFrom(checkCtx, saved, domain)
		if err != nil {
			cancel()
			continue
		}
		zoneID, verified := p.verifyCertificateTarget(checkCtx, t, pinned(provider), checks)
		cancel()
		// The fallback renews in the zone the connection holds now, which the
		// release reviews, not one the move row remembers (check 7).
		if provider == fallback.provider && zoneID != "" {
			fallback.zoneID = zoneID
		}
		if verified {
			matching = append(matching, releaseProof{provider: provider, zoneID: zoneID, verified: true})
		}
	}
	if len(matching) == 1 {
		return matching[0], nil
	}
	if fallback.provider != "" && fallback.zoneID == "" && p.Routes != nil {
		mc, err := p.loadMoveContext(ctx, domain)
		if err != nil {
			return releaseProof{}, err
		}
		if i := slices.IndexFunc(mc.written, func(r store.CloudflareRecord) bool {
			return r.Provider == fallback.provider && r.ZoneID != "" && strings.EqualFold(r.Name, domain)
		}); i >= 0 {
			fallback.zoneID = mc.written[i].ZoneID
		}
	}
	if fallback.provider != "" && fallback.zoneID != "" {
		return fallback, nil
	}
	return releaseProof{}, fmt.Errorf("can't keep a fleet certificate provider for %s. Restore its current DNS connection and zone in Integrations, or publish through the provider that answers for the domain before releasing DNS management", domain)
}

// Read the connection's current zone before relying on the nameservers. A cached
// zone listing can still name a zone that the token lost after review.
func (p *Publisher) verifyCertificateTarget(ctx context.Context, t *target, pinned string, checks map[string]dnsproviders.DelegationResult) (zoneID string, verified bool) {
	if t.guarded != nil {
		return "", false
	}
	zones, err := t.dns.Zones(ctx)
	if err != nil {
		return t.zone.ID, false
	}
	i := slices.IndexFunc(zones, func(z dnsproviders.Zone) bool { return z.Name == t.zone.Name })
	if i < 0 || zones[i].ReadOnly || (pinned != "" && zones[i].ID != pinned) {
		return t.zone.ID, false
	}
	zone := zones[i]
	if p.Delegation == nil {
		return zone.ID, false
	}
	answer, ok := checks[zone.Name]
	if !ok {
		var err error
		answer, err = p.Delegation.Delegation(ctx, zone.Name)
		if err != nil {
			return zone.ID, false
		}
		checks[zone.Name] = answer
	}
	_, verified = dnsproviders.MatchDelegatedProvider(answer, []dnsproviders.ProviderZoneCandidate{{Nameservers: zone.Nameservers}})
	return zone.ID, verified
}

// PrepareDNSRelease runs with the release revision's transaction. Planning a
// release must not create operational state for a plan that can be abandoned.
func (p *Publisher) PrepareDNSRelease(ctx context.Context, tx *store.Tx, changeID string, r revision.PublishRoute) error {
	domain := strings.ToLower(r.Before.GetDomain())
	row, err := tx.DNSProviderMoveOf(ctx, domain)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if store.IsActiveDNSMovePhase(row.Phase) || r.Before.GetPublish().GetMove() == nil {
		return nil
	}
	return tx.PutDNSProviderMove(ctx, unrecordedReleaseMove(domain, changeID, r, p))
}

func unrecordedReleaseMove(domain, changeID string, r revision.PublishRoute, p *Publisher) store.DNSProviderMove {
	pub := r.Before.GetPublish()
	now := p.now()
	return store.DNSProviderMove{
		Domain: domain, RouteID: r.ID, Phase: store.DNSMovePlanned, StartChangeID: changeID,
		FromProvider: pub.GetProvider(), FromWay: int32(pub.GetWay()),
		ToProvider: pub.GetMove().GetProvider(), ToWay: int32(pub.GetMove().GetWay()),
		FromTakeovers: takeoverIDs(pub.GetTakesOver()), ToTakeovers: takeoverIDs(pub.GetMove().GetTakesOver()),
		StartedAt: now, UpdatedAt: now, BatchID: pub.GetMove().GetBatchId(),
	}
}

func (p *Publisher) releaseStep(ctx context.Context, r revision.PublishRoute, move store.DNSProviderMove) (resource.ProviderStep, error) {
	ps := resource.ProviderStep{Action: resource.ProviderReleaseDNS, Name: move.Domain, Pending: move.StartChangeID}
	var rows []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		rows, err = tx.CloudflareRecordsOf(ctx, r.ID)
		return err
	}); err != nil {
		return ps, err
	}
	var released []string
	for i := range rows {
		row := &rows[i]
		if row.State == store.CloudflareWithdrawn || row.State == store.CloudflareGone {
			continue
		}
		words := fmt.Sprintf("%s %s %s (%s)", row.Name, row.Type, row.Content, row.Provider)
		if row.MoveImportTTL > 0 {
			words += fmt.Sprintf(" [original TTL %d s]", row.MoveImportTTL)
		}
		released = append(released, words)
	}
	slices.Sort(released)
	ps.Was = strings.Join(released, ", ")
	ps.Routing = "Existing DNS records stay in place, including addresses of unhealthy or removed servers. Remove outdated addresses at the providers"
	// Only a fleet certificate renews by DNS-01 through a pinned provider; a
	// domain served from one server renews on its server (part b).
	if r.After.GetTls() != "" || r.ResumingDNSMove || r.After.GetFleet() == nil {
		return ps, nil
	}
	project := r.Project
	if project == "" && p.ProjectOf != nil {
		var err error
		project, err = p.ProjectOf(ctx, r.Environment)
		if err != nil {
			return ps, err
		}
	}
	proof, err := p.proofForRelease(ctx, project, move.Domain, r.Before.GetPublish(), move)
	if err != nil {
		return ps, err
	}
	pub := r.After.GetPublish()
	if pub.GetCertificateDnsProvider() != proof.provider || pub.GetCertificateDnsZoneId() != proof.zoneID {
		return ps, errors.New("the DNS provider that can renew the fleet HTTPS certificate changed. Open Traffic path and review a new release plan")
	}
	ps.Provider, ps.ZoneID = proof.provider, proof.zoneID
	if proof.verified {
		ps.Routing += ". Dockwell renews the fleet HTTPS certificate through " + proof.provider
		return ps, nil
	}
	ps.CertificateUnverified = true
	if proof.confirmedAt != nil {
		ps.DelegationConfirmedAt = proof.confirmedAt.UTC().Format(time.RFC3339)
	}
	if p.FleetCertificateExpiry != nil {
		expires, err := p.FleetCertificateExpiry(ctx, move.Domain)
		if err != nil {
			return ps, err
		}
		if !expires.IsZero() {
			ps.To = expires.UTC().Format(time.RFC3339)
		}
	}
	if ps.DelegationConfirmedAt != "" {
		ps.Routing += ". Dockwell can't read public DNS now. It last pointed at " + ps.Provider + " at " + ps.DelegationConfirmedAt + ", so the fleet HTTPS certificate renews there"
	} else {
		ps.Routing += ". Dockwell could not verify renewal through " + ps.Provider
	}
	if ps.To == "" {
		ps.Routing += ". There's no current fleet HTTPS certificate on record"
	} else {
		ps.Routing += ". HTTPS stops at " + ps.To + " if it can't renew"
	}
	if ps.DelegationConfirmedAt != "" {
		ps.Routing += ". If public DNS moved, renew through its provider from Traffic path"
	} else {
		ps.Routing += ". Check the DNS connection in Integrations and restore " + ps.Provider + "'s nameservers at your registrar for renewal"
	}
	return ps, nil
}

func (p *Publisher) removedMoveRoute(ctx context.Context, changeID string, r revision.PublishRoute) {
	_ = p.DB.Update(ctx, func(tx *store.Tx) error {
		// What the route handed to the operator goes with it: nothing points
		// at the operator's records any more.
		if err := tx.DeleteReleasedDNSRecordsOf(ctx, r.ID); err != nil {
			return err
		}
		move, err := tx.DNSProviderMoveOf(ctx, r.Before.GetDomain())
		if errors.Is(err, store.ErrNotFound) || err == nil && (move.RouteID != r.ID || !store.IsActiveDNSMovePhase(move.Phase)) {
			return nil
		}
		if err != nil {
			return err
		}
		now := p.now()
		move.Phase, move.EndChangeID, move.UpdatedAt = store.DNSMoveCancelled, changeID, now
		if err := tx.PutDNSProviderMove(ctx, move); err != nil {
			return err
		}
		return reconcileBatchPhase(ctx, tx, move.BatchID, changeID, store.DNSMoveBatchCancelled, now)
	})
	p.wakeMoves(false)
}

// rememberReleasedAddress remembers an address left published for the
// operator. One the keeper had withdrawn isn't at the provider, so a later plan
// doesn't say it may stay published.
func rememberReleasedAddress(ctx context.Context, tx *store.Tx, row store.CloudflareRecord) error {
	if row.Type != "A" && row.Type != "AAAA" || row.State == store.CloudflareGone || row.State == store.CloudflareWithdrawn ||
		row.State == store.CloudflareWithdrawing || strings.HasPrefix(row.ID, "held:") {
		return nil
	}
	return tx.PutReleasedDNSRecord(ctx, row.RouteID, store.ReleasedDNSRecord{
		Provider: row.Provider, ZoneID: row.ZoneID, Name: row.Name, Type: row.Type, Address: row.Content,
		ServerID: row.ServerID, Proxied: row.Proxied, OriginalTTL: row.MoveImportTTL,
		RecordID: row.ID, Comment: row.Comment, TakenOn: row.TakenOnAt != nil,
	})
}

func (p *Publisher) releasedAddresses(ctx context.Context, routeID string) ([]store.ReleasedDNSRecord, error) {
	var records []store.ReleasedDNSRecord
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		records, err = tx.ReleasedDNSRecordsOf(ctx, routeID)
		return err
	})
	return records, err
}

func addressDepartureSteps(r revision.PublishRoute, records []store.ReleasedDNSRecord) []resource.Step {
	var out []resource.Step
	for i := range records {
		record := &records[i]
		departing := record.ServerID != "" && slices.Contains(r.PreviousServers, record.ServerID) && !slices.Contains(r.Servers, record.ServerID)
		if !departing && record.ServerID == "" && r.Before.GetFleet() == nil && len(r.PreviousServers) == 1 && !slices.Contains(r.Servers, r.PreviousServers[0]) {
			departing = true
		}
		if !departing {
			continue
		}
		ps := resource.ProviderStep{
			Action: resource.ProviderDNSAddressStays, Provider: record.Provider, Target: record.ZoneID, Name: record.Name,
			Was:     record.Type + " " + record.Address,
			Routing: fmt.Sprintf("%s %s may still be published for %s at %s. Remove the record at %s to stop sending traffic to the departing server", record.Type, record.Address, record.Name, record.Provider, record.Provider),
		}
		out = append(out, step(r, resource.ActionNone, ps))
	}
	return out
}

func (p *Publisher) checkManualCertificatePin(ctx context.Context, r revision.PublishRoute, serving map[string]*resourcev1.DnsProvider) error {
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if r.After.GetFleet() == nil || certificate.RoutePublisher(r.After) != "" ||
		before.GetCertificateDnsProvider() == after.GetCertificateDnsProvider() && before.GetCertificateDnsZoneId() == after.GetCertificateDnsZoneId() && r.Before.GetDomain() == r.After.GetDomain() {
		return nil
	}
	provider, zoneID := after.GetCertificateDnsProvider(), after.GetCertificateDnsZoneId()
	// A pin nothing verified could go live as HTTPS is turned on later.
	if r.After.GetTls() != "" {
		if provider != "" {
			return fmt.Errorf("%s has HTTPS off, so no DNS provider renews a certificate for it. Leave its certificate provider empty", r.After.GetDomain())
		}
		return nil
	}
	if provider == "" && before.GetCertificateDnsProvider() == "" {
		return nil
	}
	if before.GetCertificateDnsProvider() == "" || !strings.EqualFold(r.Before.GetDomain(), r.After.GetDomain()) {
		return errors.New("a manual DNS certificate pin belongs to the fleet domain whose DNS management was released")
	}
	domain := r.After.GetDomain()
	if provider == "" {
		return fmt.Errorf("%s needs a DNS provider to renew its HTTPS certificate. Keep its certificate provider, or choose Renew through in Traffic path", domain)
	}
	t, err := p.resolveProviderTarget(ctx, r.Project, domain, provider, serving)
	if err != nil {
		return fmt.Errorf("%s can't prove %s for its project. Open Traffic path and choose Renew through for the provider its public DNS points at", provider, domain)
	}
	if _, verified := p.verifyCertificateTarget(ctx, t, zoneID, map[string]dnsproviders.DelegationResult{}); !verified {
		return fmt.Errorf("public DNS no longer points at %s for %s. Open Traffic path and review again", provider, domain)
	}
	return nil
}

func (p *Publisher) checkCertificateConnectionRemoval(ctx context.Context, provider string, inChange map[string]*resourcev1.Route) error {
	if p.Routes == nil {
		return nil
	}
	return p.DB.View(ctx, func(tx *store.Tx) error {
		routes, err := p.Routes(ctx, tx)
		if err != nil {
			return err
		}
		var dependents []string
		for id, r := range routes {
			if edited, ok := inChange[id]; ok {
				r = edited
			}
			if r.GetPublish().GetCertificateDnsProvider() == provider && certificate.RoutePublisher(r) == "" && r.GetTls() == "" {
				dependents = append(dependents, r.GetDomain())
			}
		}
		if len(dependents) == 0 {
			return nil
		}
		slices.Sort(dependents)
		return fmt.Errorf("%s renews the fleet HTTPS certificate for %s. Open Traffic path and choose Renew through the provider its public DNS points at, then remove this connection", provider, dependents[0])
	})
}

// checkProviderCertificates refuses an edit of a DNS connection, as undo can make
// too, after which a fleet route it publishes or renews through has no provider
// to prove its HTTPS certificate. It asks certificate.RouteProof, as the
// certificate manager does, of the connection before and after (ADR 0138, R1).
func (p *Publisher) checkProviderCertificates(ctx context.Context, pp revision.PublishProvider, inChange map[string]*resourcev1.Route) error {
	before, after := pp.Before, pp.After
	if p.Routes == nil || p.Providers == nil || before == nil || after == nil ||
		before.GetEveryProject() == after.GetEveryProject() && slices.Equal(before.GetProjects(), after.GetProjects()) &&
			slices.Equal(before.GetZones(), after.GetZones()) {
		return nil
	}
	name := pp.Ref.Name
	saved, err := p.Providers.All(ctx)
	if err != nil {
		return err
	}
	was, will := map[string]*resourcev1.DnsProvider{}, map[string]*resourcev1.DnsProvider{}
	for _, s := range saved {
		was[s.Name], will[s.Name] = s.Spec, s.Spec
	}
	was[name], will[name] = before, after
	type certBatchCheck struct {
		batch        store.DNSMoveBatch
		fromZoneID   string
		fromKind     string
		allCanCancel bool
	}
	var pendingChecks []certBatchCheck
	var pendingCerts []ZoneCertificate
	err = p.DB.View(ctx, func(tx *store.Tx) error {
		routes, err := p.Routes(ctx, tx)
		if err != nil {
			return err
		}
		autos, err := revision.Proofs(ctx, tx)
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(routes))
		for id := range routes {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			rt := routes[id]
			if edited, ok := inChange[id]; ok {
				// A route whose publishing the same change edits is checked by its
				// own plan, with this edit and the records it writes (N5).
				if !proto.Equal(rt.GetPublish(), edited.GetPublish()) {
					continue
				}
				rt = edited
			}
			if rt.GetTls() != "" {
				continue
			}
			isProver := rt.GetFleet() != nil && certificate.RouteProver(rt) == name
			mv := rt.GetPublish().GetMove()
			isMoveDest := mv != nil && mv.GetProvider() == name
			if isMoveDest && rt.GetFleet() == nil {
				res, err := tx.GetResourceByID(ctx, id)
				if err != nil {
					return err
				}
				if cmp.Or(rt.GetProof(), autos[res.Scope+"/"+res.Name]) != route.ProofDNS {
					isMoveDest = false
				}
			}
			if !isProver && !isMoveDest {
				continue
			}
			project, err := projectOfRoute(ctx, tx, id)
			if err != nil {
				return err
			}
			held, err := revision.CertificateHeld(ctx, tx, id, rt)
			if err != nil {
				return err
			}
			if isProver {
				if now, _, _ := certificate.RouteProof(was, rt, project, held); now != "" {
					if then, _, _ := certificate.RouteProof(will, rt, project, held); then == "" {
						fix := "Keep " + rt.GetDomain() + "'s project and zone on " + name
						if certificate.RoutePublisher(rt) == "" {
							fix += ", or choose Renew through in Traffic path first"
						}
						return fmt.Errorf("%s renews the fleet HTTPS certificate for %s, and after this change it can't prove that name for its project, so the certificate stops renewing. %s", name, rt.GetDomain(), fix)
					}
				}
			}
			if isMoveDest {
				destRoute := &resourcev1.Route{
					Domain:  rt.GetDomain(),
					Publish: &resourcev1.RoutePublish{Provider: mv.GetProvider(), Way: mv.GetWay()},
				}
				if now, _, _ := certificate.RouteProof(was, destRoute, project, held); now != "" {
					if then, _, _ := certificate.RouteProof(will, destRoute, project, held); then == "" {
						fix := "Keep " + rt.GetDomain() + "'s project and zone on " + name
						if row, merr := tx.DNSProviderMoveOf(ctx, strings.ToLower(strings.TrimSpace(rt.GetDomain()))); merr == nil &&
							store.IsActiveDNSMovePhase(row.Phase) && row.ToProvider == name {
							if canCancel, _, _ := cancelStatus(p.now(), row.DelegationState, DetailCodeFromString(row.DetailCode), row.EverDelegated, row.SourceReturnedAt, cancelQuiet(row)); canCancel {
								fix += ", or cancel the move first"
							}
						}
						return fmt.Errorf("%s proves %s's HTTPS certificate once public DNS moves to it, and after this change it can't prove that name for its project, so the certificate stops renewing. %s", name, rt.GetDomain(), fix)
					}
				}
			}
		}
		// ADR 0138, section 8, part d2: collect active batches targeting name
		// inside the read transaction, then verify shared wildcard certificate
		// coverage outside the transaction so live ZoneIDOf calls never hold a
		// DB read transaction open (W5).
		var batchChecks []certBatchCheck
		var zoneCerts []ZoneCertificate
		if batches, berr := tx.DNSMoveBatchesActive(ctx); berr == nil && len(batches) > 0 {
			certs, unreadable := LoadZoneCertificates(ctx, tx)
			if !unreadable && len(certs) > 0 {
				zoneCerts = certs
				for i := range batches {
					b := batches[i]
					if b.ToProvider != name {
						continue
					}
					members, merr := tx.DNSProviderMovesActiveInBatch(ctx, b.ID)
					if merr != nil || len(members) == 0 {
						continue
					}
					var anchorIDs []string
					fromZoneID := b.FromZoneID
					fromKind := b.FromProviderKind
					allCanCancel := true
					terminating := false
					for j := range members {
						m := members[j]
						if m.Phase == store.DNSMoveCancelling || m.Phase == store.DNSMoveReleasing {
							terminating = true
							break
						}
						if m.RouteID != "" {
							anchorIDs = append(anchorIDs, m.RouteID)
						}
						if fromZoneID == "" && m.FromZoneID != "" {
							fromZoneID = m.FromZoneID
						}
						if fromKind == "" && m.FromProviderKind != "" {
							fromKind = m.FromProviderKind
						}
						if ok, _, _ := cancelStatus(p.now(), m.DelegationState, DetailCodeFromString(m.DetailCode), m.EverDelegated, m.SourceReturnedAt, cancelQuiet(m)); !ok {
							allCanCancel = false
						}
					}
					if terminating {
						continue
					}
					if fromZoneID == "" {
						if zid, rk, bad := ResolveFromZoneID(ctx, tx, b.Zone, b.FromProvider, fromKind, anchorIDs); !bad {
							fromZoneID = zid
							if rk != "" && fromKind == "" {
								fromKind = rk
							}
						}
					}
					batchChecks = append(batchChecks, certBatchCheck{
						batch:        b,
						fromZoneID:   fromZoneID,
						fromKind:     fromKind,
						allCanCancel: allCanCancel,
					})
				}
			}
		}
		if len(batchChecks) > 0 {
			pendingChecks = batchChecks
			pendingCerts = zoneCerts
		}
		return nil
	})
	if err != nil || len(pendingChecks) == 0 {
		return err
	}
	providerZones := map[string][]string{}
	providerKinds := map[string]string{}
	for _, s := range saved {
		providerZones[s.Name] = s.Spec.GetZones()
		providerKinds[s.Name] = s.Spec.GetProvider()
	}
	for i := range pendingChecks {
		chk := pendingChecks[i]
		b := chk.batch
		certHold := ClassifyZoneCertificates(ctx, nil, ZoneCertificateHoldQuery{
			Zone:             b.Zone,
			FromProvider:     b.FromProvider,
			FromProviderKind: chk.fromKind,
			FromZoneID:       chk.fromZoneID,
			ToProvider:       b.ToProvider,
			FromZones:        providerZones[b.FromProvider],
			ProviderZones:    providerZones,
			ProviderKinds:    providerKinds,
			ZoneIDOf:         p.ZoneIDOf,
		}, pendingCerts)
		for j := range certHold.Moving {
			c := certHold.Moving[j]
			if certificate.Outside(c.Spec.GetDomains(), before.GetZones()) == "" &&
				certificate.Outside(c.Spec.GetDomains(), after.GetZones()) != "" {
				fix := "Keep " + b.Zone + " on " + name
				if chk.allCanCancel {
					fix += ", or cancel " + b.Zone + "'s zone move first"
				}
				return fmt.Errorf("%s proves shared certificate %s once public DNS for %s moves to it, and after this change it no longer holds that zone, so the certificate stops renewing. %s", name, c.Name, b.Zone, fix)
			}
		}
	}
	return nil
}

// projectOfRoute is the project a route's environment is in.
func projectOfRoute(ctx context.Context, tx *store.Tx, routeID string) (string, error) {
	r, err := tx.GetResourceByID(ctx, routeID)
	if err != nil {
		return "", err
	}
	env, err := tx.GetResourceByID(ctx, r.Scope)
	if err != nil {
		return "", err
	}
	return env.Scope, nil
}
