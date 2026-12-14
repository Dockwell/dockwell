// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// ZoneCertificate is one committed shared DNS-01 certificate resource
// ("certificate") decoded from the store for zone-batch membership, switch
// holds, and Finish updates (ADR 0138, section 8, part d2).
type ZoneCertificate struct {
	ID       string
	Scope    string
	Name     string
	Revision int
	Spec     *resourcev1.DnsCertificate
}

// LoadZoneCertificates reads and decodes every committed shared certificate
// resource inside tx. unreadable is true if listing, opening, or unmarshaling
// any certificate row fails so callers fail closed.
func LoadZoneCertificates(ctx context.Context, tx *store.Tx) (certs []ZoneCertificate, unreadable bool) {
	if tx == nil {
		return nil, true
	}
	stored, err := tx.ListKind(ctx, string(certificate.Kind))
	if err != nil {
		return nil, true
	}
	out := make([]ZoneCertificate, 0, len(stored))
	for i := range stored {
		r := &stored[i]
		if len(r.Spec) == 0 {
			continue
		}
		plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			unreadable = true
			continue
		}
		spec := &resourcev1.DnsCertificate{}
		if proto.Unmarshal(plain, spec) != nil {
			unreadable = true
			continue
		}
		out = append(out, ZoneCertificate{
			ID:       r.ID,
			Scope:    r.Scope,
			Name:     r.Name,
			Revision: r.Revision,
			Spec:     spec,
		})
	}
	slices.SortFunc(out, func(a, b ZoneCertificate) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, unreadable
}

// ZoneCertificateHoldQuery identifies the source zone being moved when
// classifying shared wildcard certificate resources by zone ID (ADR 0138,
// section 8, part d2).
type ZoneCertificateHoldQuery struct {
	Zone             string
	FromProvider     string
	FromProviderKind string
	FromZoneID       string
	ToProvider       string
	FromZones        []string
	ProviderZones    map[string][]string
	ProviderKinds    map[string]string
	AnchorRouteIDs   []string
	// ZoneIDOf resolves a provider connection's live zone ID for zone when
	// checking a different connection of the same provider kind.
	ZoneIDOf func(ctx context.Context, provider, zone string) (string, error)
}

// ZoneCertificateHoldResult classifies shared certificate resources matching
// a moving zone's source zone ID.
type ZoneCertificateHoldResult struct {
	// Moving are single-zone certificates whose domains all prove in the moving
	// source zone and move with a zone batch (or hold a standalone move).
	Moving []ZoneCertificate
	// BlockedMultiZone are certificates proving names in the moving source zone
	// that also name domains outside that zone and must be split first.
	BlockedMultiZone []ZoneCertificate
	// Unreadable is true when certificate storage or a same-kind provider's
	// zone ID could not be verified, so callers fail closed and hold.
	Unreadable bool
}

// HasHold reports whether any shared certificate (or unreadable verification)
// requires holding nameservers on a standalone move.
func (r ZoneCertificateHoldResult) HasHold() bool {
	return len(r.Moving) > 0 || len(r.BlockedMultiZone) > 0 || r.Unreadable
}

// HasBlocker reports whether a multi-zone certificate or unreadable state
// blocks starting or switching a zone batch.
func (r ZoneCertificateHoldResult) HasBlocker() bool {
	return len(r.BlockedMultiZone) > 0 || r.Unreadable
}

// ClassifyZoneCertificates is the single shared classifier determining which
// shared wildcard certificate resources belong to a zone's source zone by zone
// ID, mirroring ClassifyZoneRoutes in zonehold.go (ADR 0138, section 8, part d2).
func ClassifyZoneCertificates(
	ctx context.Context,
	reader ZoneRecordReader,
	q ZoneCertificateHoldQuery,
	certs []ZoneCertificate,
) ZoneCertificateHoldResult {
	var res ZoneCertificateHoldResult
	zone := strings.ToLower(strings.TrimSpace(q.Zone))
	if zone == "" {
		return res
	}
	fromZoneID := strings.TrimSpace(q.FromZoneID)
	fromKind := strings.TrimSpace(q.FromProviderKind)
	if fromKind == "" && q.ProviderKinds != nil {
		fromKind = strings.TrimSpace(q.ProviderKinds[q.FromProvider])
	}

	resolvedFrom := false
	resolveFromZoneID := func() {
		if resolvedFrom || fromZoneID != "" {
			return
		}
		resolvedFrom = true
		if reader != nil {
			for _, rid := range q.AnchorRouteIDs {
				if rid == "" {
					continue
				}
				recs, err := reader.CloudflareRecordsOf(ctx, rid)
				if err != nil {
					res.Unreadable = true
					return
				}
				for i := range recs {
					if recs[i].Provider == q.FromProvider && recs[i].ZoneID != "" &&
						(recs[i].Zone == "" || strings.EqualFold(recs[i].Zone, zone)) {
						fromZoneID = recs[i].ZoneID
						if fromKind == "" {
							fromKind = recs[i].ProviderKind
						}
						return
					}
				}
			}
		}
		if fromZoneID == "" && q.ZoneIDOf != nil && q.FromProvider != "" {
			if zid, err := q.ZoneIDOf(ctx, q.FromProvider, zone); err == nil && zid != "" {
				fromZoneID = zid
			}
		}
	}

	type cachedZone struct {
		id  string
		err bool
	}
	otherZones := map[string]cachedZone{}
	resolveOtherZoneID := func(provider string) (string, bool) {
		if c, ok := otherZones[provider]; ok {
			return c.id, !c.err && c.id != ""
		}
		if q.ZoneIDOf == nil {
			otherZones[provider] = cachedZone{err: true}
			return "", false
		}
		zid, err := q.ZoneIDOf(ctx, provider, zone)
		if err != nil || strings.TrimSpace(zid) == "" {
			otherZones[provider] = cachedZone{err: true}
			return "", false
		}
		zid = strings.TrimSpace(zid)
		otherZones[provider] = cachedZone{id: zid}
		return zid, true
	}

	for i := range certs {
		c := certs[i]
		if c.Spec == nil || len(c.Spec.GetDomains()) == 0 {
			continue
		}
		certProv := strings.TrimSpace(c.Spec.GetDnsProvider())
		if certProv == "" {
			continue
		}
		if q.ToProvider != "" && certProv == q.ToProvider {
			continue
		}
		pZones := q.ProviderZones[certProv]
		if len(pZones) == 0 && certProv == q.FromProvider {
			pZones = q.FromZones
		}
		inZone := 0
		outsideZone := 0
		for _, n := range c.Spec.GetDomains() {
			host := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(n)), "*.")
			if host == "" {
				continue
			}
			switch {
			case len(pZones) > 0:
				if strings.EqualFold(certificate.ZoneOf(pZones, n), zone) {
					inZone++
				} else {
					outsideZone++
				}
			case dnsprovider.Covers(zone, host):
				inZone++
			default:
				outsideZone++
			}
		}
		if inZone == 0 {
			continue
		}
		if certProv != q.FromProvider {
			resolveFromZoneID()
			if fromKind != "" {
				if otherKind := strings.TrimSpace(q.ProviderKinds[certProv]); otherKind != "" && otherKind != fromKind {
					continue
				}
			}
			otherID, ok := resolveOtherZoneID(certProv)
			if fromZoneID == "" || !ok {
				res.Unreadable = true
				continue
			}
			if otherID != fromZoneID {
				continue
			}
		}
		if outsideZone > 0 {
			res.BlockedMultiZone = append(res.BlockedMultiZone, c)
		} else {
			res.Moving = append(res.Moving, c)
		}
	}
	byName := func(a, b ZoneCertificate) int {
		return strings.Compare(a.Name, b.Name)
	}
	slices.SortFunc(res.Moving, byName)
	slices.SortFunc(res.BlockedMultiZone, byName)
	return res
}

// ZoneIDOf returns the live zone ID of provider for zone using the publisher's
// short-lived zone cache (ADR 0138, section 8, part d2).
func (p *Publisher) ZoneIDOf(ctx context.Context, provider, zone string) (string, error) {
	if p == nil || p.Providers == nil || strings.TrimSpace(provider) == "" || strings.TrimSpace(zone) == "" {
		return "", errors.New("DNS provider zone lookup is unavailable")
	}
	tctx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
	defer cancel()
	t, err := p.target(tctx, provider, zone)
	if err != nil {
		return "", err
	}
	return t.zone.ID, nil
}

// batchRepresentativeMove picks the active batch member carrying the most
// recent delegation confirmation (or most recent check) so a freshly joined
// member with no check yet never hides confirmed delegation for the zone.
func batchRepresentativeMove(members []store.DNSProviderMove) (store.DNSProviderMove, bool) {
	var best store.DNSProviderMove
	found := false
	for i := range members {
		m := members[i]
		if !found {
			best, found = m, true
			continue
		}
		if m.DelegationConfirmedAt != nil && (best.DelegationConfirmedAt == nil || m.DelegationConfirmedAt.After(*best.DelegationConfirmedAt)) {
			best = m
			continue
		}
		if best.DelegationConfirmedAt == nil && m.CheckedAt != nil && (best.CheckedAt == nil || m.CheckedAt.After(*best.CheckedAt)) {
			best = m
		}
	}
	return best, found
}

// batchUsesDestinationRenewal reports whether the zone batch's latest saved
// delegation state points shared wildcard DNS-01 renewals at the destination.
func batchUsesDestinationRenewal(phase string, members []store.DNSProviderMove) bool {
	if phase == store.DNSMoveCancelling || phase == store.DNSMoveReleasing {
		return false
	}
	if phase == store.DNSMoveFinishing {
		return true
	}
	rep, ok := batchRepresentativeMove(members)
	if !ok {
		return false
	}
	return moveUsesDestinationRenewal(rep)
}

// FollowSharedCertificateProof returns the destination provider and pinned zone
// ID a shared wildcard certificate resource should prove name through at this
// renewal when its source zone has an active non-terminating zone batch, read
// fresh from public DNS (ADR 0138, section 8, part d2). Empty keeps the
// certificate's saved dns_provider.
func (p *Publisher) FollowSharedCertificateProof(ctx context.Context, certID, name, pinned string) (provider, zoneID string) {
	if p == nil || p.DB == nil || p.Providers == nil {
		return "", ""
	}
	host := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(name)), "*.")
	if host == "" || certID == "" {
		return "", ""
	}

	var cert ZoneCertificate
	var batches []store.DNSMoveBatch
	membersByBatch := map[string][]store.DNSProviderMove{}
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, certID)
		if err != nil || len(r.Spec) == 0 {
			return err
		}
		plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		spec := &resourcev1.DnsCertificate{}
		if err := proto.Unmarshal(plain, spec); err != nil {
			return err
		}
		cert = ZoneCertificate{ID: r.ID, Scope: r.Scope, Name: r.Name, Revision: r.Revision, Spec: spec}
		active, err := tx.DNSMoveBatchesActive(ctx)
		if err != nil {
			return err
		}
		for i := range active {
			b := active[i]
			if !dnsprovider.Covers(b.Zone, host) {
				continue
			}
			ms, err := tx.DNSProviderMovesActiveInBatch(ctx, b.ID)
			if err != nil {
				return err
			}
			if len(ms) == 0 {
				continue
			}
			batches = append(batches, b)
			membersByBatch[b.ID] = ms
		}
		return nil
	}); err != nil || cert.Spec == nil || len(batches) == 0 {
		return "", ""
	}
	if pinned != "" && cert.Spec.GetDnsProvider() != pinned {
		// Honor the caller's snapshot of the certificate provider if it raced.
		clone := proto.CloneOf(cert.Spec)
		clone.DnsProvider = pinned
		cert.Spec = clone
	}

	providerZones := map[string][]string{}
	providerKinds := map[string]string{}
	if all, err := p.Providers.All(ctx); err == nil {
		for i := range all {
			providerZones[all[i].Name] = all[i].Spec.GetZones()
			providerKinds[all[i].Name] = all[i].Spec.GetProvider()
		}
	}

	// Pick the longest covering active zone batch whose source zone ID owns cert.
	slices.SortFunc(batches, func(a, b store.DNSMoveBatch) int {
		if d := cmp.Compare(len(b.Zone), len(a.Zone)); d != 0 {
			return d
		}
		return strings.Compare(a.ID, b.ID)
	})

	var matchedBatch store.DNSMoveBatch
	var matchedMembers []store.DNSProviderMove
	found := false
	for i := range batches {
		b := batches[i]
		ms := membersByBatch[b.ID]
		terminating := false
		var anchorIDs []string
		fromZoneID := b.FromZoneID
		for j := range ms {
			if ms[j].Phase == store.DNSMoveCancelling || ms[j].Phase == store.DNSMoveReleasing {
				terminating = true
				break
			}
			if ms[j].RouteID != "" {
				anchorIDs = append(anchorIDs, ms[j].RouteID)
			}
			if fromZoneID == "" && ms[j].FromZoneID != "" {
				fromZoneID = ms[j].FromZoneID
			}
		}
		if terminating {
			continue
		}
		var hold ZoneCertificateHoldResult
		_ = p.DB.View(ctx, func(tx *store.Tx) error {
			hold = ClassifyZoneCertificates(ctx, tx, ZoneCertificateHoldQuery{
				Zone:             b.Zone,
				FromProvider:     b.FromProvider,
				FromProviderKind: b.FromProviderKind,
				FromZoneID:       fromZoneID,
				ToProvider:       b.ToProvider,
				FromZones:        providerZones[b.FromProvider],
				ProviderZones:    providerZones,
				ProviderKinds:    providerKinds,
				AnchorRouteIDs:   anchorIDs,
				ZoneIDOf:         p.ZoneIDOf,
			}, []ZoneCertificate{cert})
			return nil
		})
		if len(hold.Moving) > 0 {
			matchedBatch, matchedMembers, found = b, ms, true
			break
		}
	}
	if !found {
		return "", ""
	}

	toSaved, err := p.Providers.Named(ctx, matchedBatch.ToProvider)
	if err != nil || certificate.Outside(cert.Spec.GetDomains(), toSaved.Spec.GetZones()) != "" {
		return "", ""
	}

	rep, hasRep := batchRepresentativeMove(matchedMembers)
	var fromNS, toNS []string
	var fromZone, toZone, pinnedToZoneID string
	var lastConfirmedDest bool
	fromZone, toZone, pinnedToZoneID = matchedBatch.Zone, cmp.Or(matchedBatch.ToZone, matchedBatch.Zone), matchedBatch.ToZoneID
	if hasRep {
		lastConfirmedDest = rep.ConfirmedState == delegationStateDestination
	}
	for i := range matchedMembers {
		m := &matchedMembers[i]
		if len(fromNS) == 0 && len(m.FromNameservers) > 0 {
			fromNS = dnsproviders.NormalizeNameservers(m.FromNameservers)
		}
		if len(toNS) == 0 && len(m.ExpectedNameservers) > 0 {
			toNS = dnsproviders.NormalizeNameservers(m.ExpectedNameservers)
		}
		if pinnedToZoneID == "" && m.ToZoneID != "" {
			pinnedToZoneID = m.ToZoneID
		}
		if fromZone == "" && m.FromZone != "" {
			fromZone = m.FromZone
		}
		if toZone == "" && m.ToZone != "" {
			toZone = m.ToZone
		}
	}

	if len(toNS) == 0 || toZone == "" || pinnedToZoneID == "" {
		targetCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
		t, terr := p.targetFrom(targetCtx, toSaved, host)
		cancel()
		if terr == nil {
			if pinnedToZoneID != "" && t.zone.ID != "" && t.zone.ID != pinnedToZoneID {
				return "", ""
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
		if fromSaved, ferr := p.Providers.Named(ctx, matchedBatch.FromProvider); ferr == nil {
			targetCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
			t, terr := p.targetFrom(targetCtx, fromSaved, host)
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

	fallback := func() (string, string) {
		if lastConfirmedDest {
			return matchedBatch.ToProvider, pinnedToZoneID
		}
		return "", ""
	}
	if p.Delegation == nil {
		return fallback()
	}
	zone := cmp.Or(toZone, fromZone, certificate.ZoneOf(toSaved.Spec.GetZones(), name))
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
		return matchedBatch.ToProvider, pinnedToZoneID
	case delegationStateSource:
		return "", ""
	default:
		// D3, D4: hand over only when parent and >=2/3 public resolvers agree;
		// while unsettled or unreadable, hold the last confirmed side.
		return fallback()
	}
}

// BatchCertificateRenewal computes which DNS provider renews a shared wildcard
// certificate moving with bv and why, strictly from saved batch state without
// running live DNS queries (ADR 0138, section 8, part d2).
func (p *Publisher) BatchCertificateRenewal(ctx context.Context, bv *BatchView, cert ZoneCertificate) (*MoveRenewal, error) {
	if p == nil || bv == nil || cert.Spec == nil || bv.Phase == store.DNSMoveReleasing {
		return nil, nil
	}
	toProvider := bv.Batch.ToProvider
	toKind := bv.Batch.ToProviderKind
	certSrc := cert.Spec.GetDnsProvider()
	certSrcKind := p.providerKindOf(ctx, certSrc)

	destAuth := false
	if p.Providers != nil && toProvider != "" {
		if toSaved, err := p.Providers.Named(ctx, toProvider); err == nil {
			destAuth = certificate.Outside(cert.Spec.GetDomains(), toSaved.Spec.GetZones()) == ""
		} else if !errors.Is(err, dnsproviders.ErrNoProvider) {
			return nil, err
		}
	}

	src := func(reason dockwellv1.TrafficDnsMoveRenewal_Reason) *MoveRenewal {
		return &MoveRenewal{Provider: certSrc, ProviderKind: certSrcKind, Reason: reason}
	}
	dst := func(reason dockwellv1.TrafficDnsMoveRenewal_Reason) *MoveRenewal {
		return &MoveRenewal{Provider: toProvider, ProviderKind: toKind, Reason: reason, HandedOff: true}
	}

	if certSrc == toProvider {
		if !destAuth {
			return &MoveRenewal{Provider: toProvider, ProviderKind: toKind, Reason: dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE}, nil
		}
		if bv.ToUnreadable {
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE), nil
		}
		return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_SWITCHED), nil
	}

	switch bv.Phase {
	case store.DNSMoveFinishing:
		if !destAuth {
			return &MoveRenewal{Provider: toProvider, ProviderKind: toKind, Reason: dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE}, nil
		}
		if bv.ToUnreadable {
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE), nil
		}
		return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_SWITCHED), nil
	case store.DNSMoveCancelling:
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_CANCELLING), nil
	}

	rows := make([]store.DNSProviderMove, 0, len(bv.Members))
	for i := range bv.Members {
		rows = append(rows, bv.Members[i].Move)
	}
	rep, hasRep := batchRepresentativeMove(rows)
	if batchUsesDestinationRenewal(bv.Phase, rows) {
		if !destAuth {
			return &MoveRenewal{Provider: toProvider, ProviderKind: toKind, Reason: dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE}, nil
		}
		if bv.ToUnreadable {
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DESTINATION_UNAVAILABLE), nil
		}
		switch rep.DelegationState {
		case delegationStateDestination:
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATED_TO_DESTINATION), nil
		case delegationStateReturning, delegationStateSplit, delegationStateMixed, delegationStateParentMismatch, delegationStateOther:
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED), nil
		default:
			return dst(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE), nil
		}
	}
	if !hasRep {
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE), nil
	}
	switch rep.DelegationState {
	case delegationStateSource:
		if rep.EverDelegated {
			return src(dockwellv1.TrafficDnsMoveRenewal_REASON_RETURNED_TO_SOURCE), nil
		}
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE), nil
	case delegationStateSplit, delegationStateMixed, delegationStateParentMismatch, delegationStateOther, delegationStateReturning:
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNSETTLED), nil
	case "":
		if rep.CheckedAt == nil {
			return src(dockwellv1.TrafficDnsMoveRenewal_REASON_ON_SOURCE), nil
		}
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE), nil
	default:
		return src(dockwellv1.TrafficDnsMoveRenewal_REASON_DELEGATION_UNAVAILABLE), nil
	}
}

// HoldReasonForOtherGapWithCerts extends HoldReasonForOtherGap with shared
// wildcard certificate holds so an other-side gap alert never prompts
// Copy nameservers when a wildcard certificate holds the switch (ADR 0138, d2).
func HoldReasonForOtherGapWithCerts(
	hold ZoneHoldResult,
	certHold ZoneCertificateHoldResult,
	zone, fromProvider string,
	isBatch bool,
) string {
	if hold.HasHold() {
		return HoldReasonForOtherGap(hold, zone, fromProvider, isBatch)
	}
	switch {
	case certHold.Unreadable:
		return "Nameservers are held because Dockwell couldn't verify every shared certificate in " + zone + ". Check the zone move before switching nameservers."
	case len(certHold.BlockedMultiZone) > 0:
		return "Nameservers are held because a shared certificate in " + zone + " also covers names outside " + zone + ". Split it into its own certificate before switching nameservers."
	case !isBatch && len(certHold.Moving) > 0:
		return "Nameservers are held because a shared wildcard certificate in " + zone + " is still on the old provider. Move the whole zone in Traffic path before switching nameservers."
	default:
		return ""
	}
}
