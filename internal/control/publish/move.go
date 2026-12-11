// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// ProviderStep.Mode values for live fleet domain DNS provider moves (ADR 0138).
const (
	// moveWriteLive writes a destination fleet record immediately at the
	// destination provider during Start when the source provider already holds a
	// live published receipt for that server and family.
	moveWriteLive = "dns_move_write_live"
	// moveWriteHeld saves a destination fleet record as held (withdrawn) during
	// Start when the source provider's receipt for that server and family is not
	// currently live.
	moveWriteHeld = "dns_move_write_held"
	// moveCancelDelete removes a destination record during Cancel after
	// re-checking fresh public delegation so records are never deleted once
	// delegation points at the destination.
	moveCancelDelete = "dns_move_cancel_delete"
	// moveFinishDelete removes an old-provider record during Finish after
	// re-running full live delegation and authoritative-nameserver verification.
	moveFinishDelete = "dns_move_finish_delete"
	// moveFinishRelease lets go of an old-provider receipt without calling the
	// old provider (used with release_previous when the old provider is
	// unreachable, or for taken-on hand-made records), after re-running full
	// live verification.
	moveFinishRelease = "dns_move_finish_release"
)

const (
	moveWatchEvery   = 30 * time.Second
	moveReadThrottle = 5 * time.Second
)

// MoveView is the evaluated status of a fleet domain's active DNS provider move
// returned to DomainService for TrafficPath rendering (ADR 0138).
type MoveView struct {
	Move           store.DNSProviderMove
	CanCancel      bool
	CanFinish      bool
	FromUnreadable bool
}

// MoveStartInfo summarizes the source and destination zones when planning a
// move start (for plan notes and validation).
type MoveStartInfo struct {
	FromProvider        string
	FromProviderKind    string
	FromZone            string
	ToProvider          string
	ToProviderKind      string
	ToZone              string
	ToWay               resourcev1.RouteWay
	ExpectedNameservers []string
}

type moveEval struct {
	phase          string
	expectedNS     []string
	observedNS     []string
	split          bool
	fromUnreadable bool
	detail         string
	fromZoneID     string
	fromZone       string
	fromKind       string
	toZoneID       string
	toZone         string
	toKind         string
}

type expectedAddr struct {
	server string
	typ    string
	addr   netip.Addr
}

// CheckMoveStart validates that a fleet domain can start a live move from
// fromProvider to toProvider and returns the resolved zone/nameserver summary.
func (p *Publisher) CheckMoveStart(ctx context.Context, project, domain, fromProvider, toProvider string, toWay resourcev1.RouteWay) (*MoveStartInfo, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	src, err := p.resolveProviderTarget(ctx, project, domain, fromProvider, nil)
	if err != nil {
		return nil, err
	}
	dst, err := p.resolveProviderTarget(ctx, project, domain, toProvider, nil)
	if err != nil {
		return nil, err
	}
	if err := validateMoveDestination(domain, src, dst, toWay); err != nil {
		return nil, err
	}
	return &MoveStartInfo{
		FromProvider:        src.provider,
		FromProviderKind:    src.providerKind,
		FromZone:            src.zone.Name,
		ToProvider:          dst.provider,
		ToProviderKind:      dst.providerKind,
		ToZone:              dst.zone.Name,
		ToWay:               toWay,
		ExpectedNameservers: dnsproviders.NormalizeNameservers(dst.zone.Nameservers),
	}, nil
}

func (p *Publisher) resolveProviderTarget(ctx context.Context, project, name, provider string, serving map[string]*resourcev1.DnsProvider) (*target, error) {
	saved, err := p.Providers.Named(ctx, provider)
	if err != nil {
		return nil, Unreadable{fmt.Errorf("%s names the DNS provider %s, which isn't connected", name, provider)}
	}
	spec := saved.Spec
	if edited, ok := serving[provider]; ok && edited != nil {
		spec = edited
	}
	if project != "" && !dnsprovider.Serves(spec, project) {
		return nil, outsideProject(provider, name)
	}
	saved.Spec = spec
	return p.targetFrom(ctx, saved, name)
}

func validateMoveDestination(domain string, src, dst *target, toWay resourcev1.RouteWay) error {
	if dst.zone.ReadOnly {
		return fmt.Errorf("%s is a secondary zone at %s, so Dockwell can't write records there. Switch it to primary at %s or pick another zone", dst.zone.Name, dst.displayName, dst.displayName)
	}
	if toWay == resourcev1.RouteWay_ROUTE_WAY_PROXY && dst.proxy == nil {
		return fmt.Errorf("%s doesn't proxy traffic. Publish %s with the server's own HTTPS instead", dst.displayName, domain)
	}
	if dst.proxy != nil && pastCertificate(dst.zone.Name, domain) && toWay != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS {
		return fmt.Errorf("%s is past Cloudflare's free certificate, which covers one level below %s. Use direct HTTPS or pick a name one level down", domain, dst.zone.Name)
	}
	if src.providerKind == dst.providerKind && src.zone.ID != "" && src.zone.ID == dst.zone.ID {
		return fmt.Errorf("%s and %s both point to the same zone %s at %s, so no DNS provider move is needed", src.provider, dst.provider, dst.zone.Name, dst.displayName)
	}
	srcNS := dnsproviders.NormalizeNameservers(src.zone.Nameservers)
	dstNS := dnsproviders.NormalizeNameservers(dst.zone.Nameservers)
	if len(dstNS) == 0 {
		return fmt.Errorf("couldn't read %s's assigned nameservers for %s at %s, so Dockwell can't verify public delegation for a move", dst.provider, dst.zone.Name, dst.displayName)
	}
	if dnsproviders.SameNameserverSet(srcNS, dstNS) {
		return &revision.LiveProviderMoveError{
			Domain:       domain,
			FromProvider: src.provider,
			FromKind:     src.providerKind,
			ToProvider:   dst.provider,
			ToKind:       dst.providerKind,
			Message: fmt.Sprintf(
				"%s's zones at %s and %s share the same assigned nameservers (%s), so public DNS delegation cannot tell them apart. Dockwell refuses moving live records between scopes with identical nameservers",
				domain, src.provider, dst.provider, strings.Join(dstNS, ", "),
			),
		}
	}
	return nil
}

func (p *Publisher) checkNoActiveCloudEntry(ctx context.Context, domain string) error {
	var hasEntry bool
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
		if err != nil {
			return err
		}
		for i := range entries {
			if strings.EqualFold(entries[i].Name, domain) && entries[i].State != "retired" {
				hasEntry = true
				break
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if hasEntry {
		return fmt.Errorf("%s uses a cloud entry, so Dockwell can't move its DNS provider while the cloud entry is active. Remove the cloud entry first, move the DNS provider, then add the cloud entry again", domain)
	}
	return nil
}

// checkCancelSafe checks fresh public delegation before removing destination
// records during Cancel. It returns an actionable error if public delegation
// already points at the destination or is split across public resolvers.
func (p *Publisher) checkCancelSafe(ctx context.Context, domain, toZone, fromDisplay, toDisplay string, expectedNS []string) error {
	if p.Delegation == nil || len(expectedNS) == 0 {
		return nil
	}
	delRes, err := p.Delegation.Delegation(ctx, toZone)
	if err != nil {
		return err
	}
	if delRes.State == dnsproviders.DelegationAgreed && dnsproviders.NameserversMatch(delRes.Nameservers, expectedNS) {
		return fmt.Errorf("public DNS for %s already delegates to %s (%s), so cancelling the move and removing records there would leave %s with no answer. Point %s's nameservers back to %s at your registrar first, or finish the move instead",
			toZone, toDisplay, strings.Join(delRes.Nameservers, ", "), domain, toZone, fromDisplay)
	}
	if delRes.State == dnsproviders.DelegationSplit {
		return fmt.Errorf("public resolvers disagree on %s's nameservers while delegation updates, so cancelling now could leave visitors with no answer. Wait for delegation to settle back on %s, or wait for %s to verify and finish the move",
			toZone, fromDisplay, toDisplay)
	}
	return nil
}

// evaluateMoveState inspects live receipts, fresh public NS delegation, and
// direct authoritative answers from every assigned destination nameserver.
// It never mutates the store or DNS providers.
func (p *Publisher) evaluateMoveState(
	ctx context.Context,
	domain string,
	servers []string,
	fromProvider string,
	toProvider string,
	toWay resourcev1.RouteWay,
	written []store.CloudflareRecord,
	serving map[string]*resourcev1.DnsProvider,
	forceFromCheck bool,
) (moveEval, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	var res moveEval

	// Resolve destination provider and its assigned nameservers.
	toTarget, err := p.resolveProviderTarget(ctx, "", domain, toProvider, serving)
	if err != nil {
		return res, err
	}
	res.toZoneID = toTarget.zone.ID
	res.toZone = toTarget.zone.Name
	res.toKind = toTarget.providerKind
	res.expectedNS = dnsproviders.NormalizeNameservers(toTarget.zone.Nameservers)

	// Partition receipts into source and destination scopes.
	var fromRows, toRows []store.CloudflareRecord
	for i := range written {
		w := written[i]
		if w.Type != "A" && w.Type != "AAAA" {
			continue
		}
		if sameRecordScope(w, toTarget) {
			toRows = append(toRows, w)
		} else if w.Provider == fromProvider || fromProvider == "" {
			fromRows = append(fromRows, w)
		}
	}

	// Check whether the old (source) provider is unreadable.
	for i := range fromRows {
		if fromRows[i].State == store.CloudflareUnreadable {
			res.fromUnreadable = true
		}
		if res.fromZoneID == "" {
			res.fromZoneID = fromRows[i].ZoneID
		}
		if res.fromZone == "" {
			res.fromZone = fromRows[i].Zone
		}
		if res.fromKind == "" {
			res.fromKind = recordKindOf(fromRows[i])
		}
	}
	if fromProvider != "" {
		if forceFromCheck {
			p.cache.forgetUnder("zones:" + fromProvider + ":")
		}
		fromTarget, ferr := p.resolveProviderTarget(ctx, "", domain, fromProvider, serving)
		if ferr != nil {
			var unread Unreadable
			if errors.As(ferr, &unread) {
				res.fromUnreadable = true
			}
			if res.fromKind == "" {
				res.fromKind = p.providerKindOf(ctx, fromProvider)
			}
		} else {
			res.fromZoneID = fromTarget.zone.ID
			res.fromZone = fromTarget.zone.Name
			res.fromKind = fromTarget.providerKind
		}
	}

	// Determine expected live serving server addresses across both families.
	expected, err := p.expectedServingAddresses(ctx, domain, servers, fromRows, toRows)
	if err != nil {
		return res, err
	}
	if len(expected) == 0 {
		res.phase = store.DNSMovePlanned
		res.detail = "Waiting for at least one ingress server to serve " + domain
		return res, nil
	}

	// Verify destination committed receipts cover every serving server and family.
	wantProxied := toWay == resourcev1.RouteWay_ROUTE_WAY_PROXY
	for _, exp := range expected {
		idx := slices.IndexFunc(toRows, func(w store.CloudflareRecord) bool {
			return w.Type == exp.typ && sameCanonicalValue(exp.typ, w.Content, exp.addr.String()) && w.Proxied == wantProxied
		})
		if idx < 0 {
			res.phase = store.DNSMovePlanned
			res.detail = fmt.Sprintf("Waiting for %s %s record (%s) at %s", domain, exp.typ, exp.addr, toTarget.displayName)
			return res, nil
		}
		if toRows[idx].State != store.CloudflarePublished {
			res.phase = store.DNSMovePlanned
			res.detail = fmt.Sprintf("%s %s record (%s) at %s is %s", domain, exp.typ, exp.addr, toTarget.displayName, toRows[idx].State)
			return res, nil
		}
	}

	// Both providers hold live records for serving servers; check public delegation fresh.
	if len(res.expectedNS) == 0 {
		res.phase = store.DNSMoveDualPublished
		res.detail = fmt.Sprintf("Could not determine assigned nameservers for %s at %s", toTarget.zone.Name, toTarget.displayName)
		return res, nil
	}
	if p.Delegation == nil {
		res.phase = store.DNSMoveDualPublished
		res.detail = "Public DNS delegation checks are unavailable on this control plane"
		return res, nil
	}
	delRes, delErr := p.Delegation.Delegation(ctx, toTarget.zone.Name)
	if delErr != nil {
		res.phase = store.DNSMoveDualPublished
		res.detail = fmt.Sprintf("Could not read public NS delegation for %s (%v). Check again in a moment", toTarget.zone.Name, delErr)
		return res, nil
	}
	switch delRes.State {
	case dnsproviders.DelegationUnavailable:
		res.phase = store.DNSMoveDualPublished
		res.detail = fmt.Sprintf("Could not read public NS delegation for %s. Update the zone's nameservers at your registrar and check again", toTarget.zone.Name)
		return res, nil
	case dnsproviders.DelegationSplit:
		res.phase = store.DNSMoveDualPublished
		res.split = true
		res.detail = fmt.Sprintf("Public resolvers disagree on %s's nameservers while delegation updates", toTarget.zone.Name)
		return res, nil
	case dnsproviders.DelegationAgreed:
		res.observedNS = dnsproviders.NormalizeNameservers(delRes.Nameservers)
		if !dnsproviders.NameserversMatch(res.observedNS, res.expectedNS) {
			res.phase = store.DNSMoveDualPublished
			res.detail = ""
			return res, nil
		}
	}

	// Public delegation agrees on the destination provider. Now directly query
	// every assigned destination nameserver (RD=0, AA=1) for every serving
	// server and address family.
	var wantA, wantAAAA []netip.Addr
	for _, exp := range expected {
		if exp.typ == "AAAA" {
			if !slices.Contains(wantAAAA, exp.addr) {
				wantAAAA = append(wantAAAA, exp.addr)
			}
		} else {
			if !slices.Contains(wantA, exp.addr) {
				wantA = append(wantA, exp.addr)
			}
		}
	}
	for _, ns := range res.expectedNS {
		if len(wantA) > 0 {
			ans, aerr := p.Delegation.AuthoritativeLookup(ctx, ns, domain, "A")
			if msg := checkAuthoritativeAnswer(ns, domain, "A", wantA, wantProxied, ans, aerr); msg != "" {
				res.phase = store.DNSMoveDelegated
				res.detail = msg
				return res, nil
			}
		}
		if len(wantAAAA) > 0 {
			ans, aerr := p.Delegation.AuthoritativeLookup(ctx, ns, domain, "AAAA")
			if msg := checkAuthoritativeAnswer(ns, domain, "AAAA", wantAAAA, wantProxied, ans, aerr); msg != "" {
				res.phase = store.DNSMoveDelegated
				res.detail = msg
				return res, nil
			}
		}
	}

	res.phase = store.DNSMoveVerified
	res.detail = ""
	return res, nil
}

func checkAuthoritativeAnswer(ns, domain, qtype string, want []netip.Addr, proxied bool, ans dnsproviders.AuthoritativeAnswer, err error) string {
	if err != nil {
		return fmt.Sprintf("%s could not be queried for %s %s (%v)", ns, domain, qtype, err)
	}
	if ans.RCode != 0 {
		return fmt.Sprintf("%s answered with DNS error %d for %s %s", ns, ans.RCode, domain, qtype)
	}
	if !ans.Authoritative {
		return fmt.Sprintf("%s did not answer authoritatively for %s %s", ns, domain, qtype)
	}
	var parsed []netip.Addr
	for _, raw := range ans.Addresses {
		if a, perr := netip.ParseAddr(strings.TrimSpace(raw)); perr == nil {
			parsed = append(parsed, a.Unmap())
		}
	}
	if proxied {
		if len(parsed) == 0 {
			return fmt.Sprintf("%s returned no %s records for %s yet", ns, qtype, domain)
		}
		return ""
	}
	got := make(map[netip.Addr]bool, len(parsed))
	for _, a := range parsed {
		got[a] = true
	}
	for _, w := range want {
		if !got[w.Unmap()] {
			return fmt.Sprintf("%s does not answer with %s %s for %s yet", ns, qtype, w, domain)
		}
	}
	return ""
}

func (p *Publisher) expectedServingAddresses(
	ctx context.Context,
	domain string,
	servers []string,
	fromRows, toRows []store.CloudflareRecord,
) ([]expectedAddr, error) {
	hasPublished := func(srv, typ string, addr netip.Addr) bool {
		match := func(rows []store.CloudflareRecord) bool {
			return slices.ContainsFunc(rows, func(w store.CloudflareRecord) bool {
				if w.Type != typ || w.State != store.CloudflarePublished {
					return false
				}
				if w.ServerID != "" && srv != "" && w.ServerID == srv {
					return true
				}
				return sameCanonicalValue(typ, w.Content, addr.String())
			})
		}
		return match(fromRows) || match(toRows)
	}
	var out []expectedAddr
	for _, srv := range servers {
		facts, err := p.Server(ctx, srv)
		if err != nil {
			return nil, err
		}
		seenFamily := map[string]bool{}
		for _, a := range facts.Public {
			a = a.Unmap()
			typ, fam := "A", 4
			if a.Is6() {
				typ, fam = "AAAA", 6
			}
			if seenFamily[typ] {
				continue
			}
			seenFamily[typ] = true
			serving := false
			if p.Serving != nil {
				healthy, known := p.Serving(srv, domain, fam)
				if known {
					serving = healthy
				} else {
					serving = hasPublished(srv, typ, a)
				}
			} else {
				serving = hasPublished(srv, typ, a)
			}
			if serving {
				out = append(out, expectedAddr{server: srv, typ: typ, addr: a})
			}
		}
	}
	return out, nil
}

// verifyMoveReady verifies right before planning or applying Finish that the
// move is verified (live delegation agrees on destination + live destination
// receipts cover every serving server + every assigned destination nameserver
// answers authoritatively).
func (p *Publisher) verifyMoveReady(
	ctx context.Context,
	domain string,
	servers []string,
	fromProvider string,
	toProvider string,
	toWay resourcev1.RouteWay,
	written []store.CloudflareRecord,
	serving map[string]*resourcev1.DnsProvider,
) error {
	eval, err := p.evaluateMoveState(ctx, domain, servers, fromProvider, toProvider, toWay, written, serving, false)
	if err != nil {
		return err
	}
	switch eval.phase {
	case store.DNSMoveVerified:
		return nil
	case store.DNSMovePlanned:
		msg := eval.detail
		if msg == "" {
			msg = fmt.Sprintf("%s does not have live records at %s for every serving server yet", domain, toProvider)
		}
		return fmt.Errorf("can't finish moving %s to %s yet: %s", domain, toProvider, msg)
	case store.DNSMoveDualPublished:
		if eval.split {
			return fmt.Errorf("can't finish moving %s to %s yet: public resolvers disagree on %s's nameservers while delegation updates. Check again once delegation settles", domain, toProvider, eval.toZone)
		}
		if len(eval.expectedNS) > 0 {
			return fmt.Errorf("can't finish moving %s to %s yet: public DNS delegation for %s does not point at %s (%s). Update your registrar's nameservers and check again",
				domain, toProvider, eval.toZone, dnsprovider.DisplayName(eval.toKind), strings.Join(eval.expectedNS, ", "))
		}
		return fmt.Errorf("can't finish moving %s to %s yet: %s", domain, toProvider, eval.detail)
	case store.DNSMoveDelegated:
		return fmt.Errorf("can't finish moving %s to %s yet: %s. Wait for authoritative answers to match and check again", domain, toProvider, eval.detail)
	default:
		return fmt.Errorf("can't finish moving %s to %s yet", domain, toProvider)
	}
}

// EvaluateMove reads the current fleet route and receipts for domain, runs a
// fresh delegation and authoritative-nameserver evaluation, and persists the
// updated move state into dns_provider_moves.
func (p *Publisher) EvaluateMove(ctx context.Context, domain string) (*store.DNSProviderMove, error) {
	return p.evaluateAndSaveMove(ctx, domain, false)
}

func (p *Publisher) evaluateAndSaveMove(ctx context.Context, domain string, forceFromCheck bool) (*store.DNSProviderMove, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	mc, err := p.loadMoveContext(ctx, domain)
	if err != nil {
		return nil, err
	}
	pub := mc.route.GetPublish()
	mv := pub.GetMove()
	if mc.route == nil || mv == nil {
		// Reconcile any stale active move row if the route was deleted or
		// already switched without a move.
		if mc.hasExisting && store.IsActiveDNSMovePhase(mc.existing.Phase) {
			now := p.now()
			if mc.route != nil && pub != nil && pub.GetProvider() == mc.existing.ToProvider {
				mc.existing.Phase = store.DNSMoveFinished
			} else {
				mc.existing.Phase = store.DNSMoveCancelled
			}
			mc.existing.UpdatedAt = now
			if err := p.DB.Update(ctx, func(tx *store.Tx) error {
				return tx.PutDNSProviderMove(ctx, mc.existing)
			}); err != nil {
				return nil, err
			}
			return &mc.existing, nil
		}
		if mc.hasExisting {
			return &mc.existing, nil
		}
		return nil, nil
	}

	eval, err := p.evaluateMoveState(ctx, domain, mc.servers, pub.GetProvider(), mv.GetProvider(), mv.GetWay(), mc.written, nil, forceFromCheck)
	if err != nil {
		// Destination itself became unreadable or errored: record detail without
		// falsely marking verified.
		now := p.now()
		row := mc.existing
		if !mc.hasExisting {
			row = store.DNSProviderMove{
				Domain:       domain,
				RouteID:      mc.routeID,
				FromProvider: pub.GetProvider(),
				ToProvider:   mv.GetProvider(),
				ToWay:        int32(mv.GetWay()),
				StartedAt:    now,
			}
		}
		row.Phase = store.DNSMovePlanned
		row.Detail = err.Error()
		row.CheckedAt = &now
		row.UpdatedAt = now
		_ = p.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutDNSProviderMove(ctx, row) })
		return &row, nil
	}

	now := p.now()
	row := mc.existing
	if !mc.hasExisting || row.ToProvider != mv.GetProvider() || row.FromProvider != pub.GetProvider() || !store.IsActiveDNSMovePhase(row.Phase) {
		row = store.DNSProviderMove{
			Domain:       domain,
			RouteID:      mc.routeID,
			FromProvider: pub.GetProvider(),
			ToProvider:   mv.GetProvider(),
			ToWay:        int32(mv.GetWay()),
			StartedAt:    now,
		}
	}
	row.RouteID = mc.routeID
	row.Phase = eval.phase
	row.FromProvider = pub.GetProvider()
	if eval.fromKind != "" {
		row.FromProviderKind = eval.fromKind
	}
	if eval.fromZoneID != "" {
		row.FromZoneID = eval.fromZoneID
	}
	if eval.fromZone != "" {
		row.FromZone = eval.fromZone
	}
	row.ToProvider = mv.GetProvider()
	row.ToProviderKind = eval.toKind
	row.ToZoneID = eval.toZoneID
	row.ToZone = eval.toZone
	row.ToWay = int32(mv.GetWay())
	row.ExpectedNameservers = eval.expectedNS
	row.ObservedNameservers = eval.observedNS
	row.DelegationSplit = eval.split
	row.FromUnreadable = eval.fromUnreadable
	row.Detail = eval.detail
	if eval.phase == store.DNSMoveDelegated || eval.phase == store.DNSMoveVerified {
		if row.DelegatedAt == nil {
			t := now
			row.DelegatedAt = &t
		}
	} else {
		row.DelegatedAt = nil
	}
	row.CheckedAt = &now
	row.UpdatedAt = now
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.PutDNSProviderMove(ctx, row)
	}); err != nil {
		return nil, err
	}
	return &row, nil
}

// MoveStatus returns the active DNS provider move view for domain (or nil if no
// move is active). When refresh is true, it re-evaluates delegation and
// authoritative answers if force is true or the last check is older than 5 s.
func (p *Publisher) MoveStatus(ctx context.Context, domain string, refresh, force bool) (*MoveView, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	var row store.DNSProviderMove
	found := false
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		m, err := tx.DNSProviderMoveOf(ctx, domain)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		row = m
		found = true
		return nil
	}); err != nil {
		return nil, err
	}
	if !found && !refresh {
		return nil, nil
	}
	if found && !store.IsActiveDNSMovePhase(row.Phase) && !refresh {
		return nil, nil
	}
	if refresh {
		needEval := force || !found || row.CheckedAt == nil || p.now().Sub(*row.CheckedAt) >= moveReadThrottle
		if !found {
			// Only evaluate if the route actually has an active move.
			mc, err := p.loadMoveContext(ctx, domain)
			if err != nil || mc.route.GetPublish().GetMove() == nil {
				return nil, err
			}
			needEval = true
		}
		if needEval {
			evaluated, err := p.evaluateAndSaveMove(ctx, domain, force)
			if err != nil {
				return nil, err
			}
			if evaluated == nil || !store.IsActiveDNSMovePhase(evaluated.Phase) {
				return nil, nil
			}
			row = *evaluated
			found = true
		}
	}
	if !found || !store.IsActiveDNSMovePhase(row.Phase) {
		return nil, nil
	}
	return &MoveView{
		Move:           row,
		CanCancel:      row.Phase == store.DNSMovePlanned || (row.Phase == store.DNSMoveDualPublished && !row.DelegationSplit),
		CanFinish:      row.Phase == store.DNSMoveVerified,
		FromUnreadable: row.FromUnreadable,
	}, nil
}

type moveContext struct {
	routeID     string
	route       *resourcev1.Route
	servers     []string
	written     []store.CloudflareRecord
	existing    store.DNSProviderMove
	hasExisting bool
}

func (p *Publisher) loadMoveContext(ctx context.Context, domain string) (moveContext, error) {
	var mc moveContext
	if p.Routes != nil {
		routes, rerr := p.Routes(ctx)
		if rerr != nil {
			return mc, rerr
		}
		for id, spec := range routes {
			if spec == nil || !strings.EqualFold(spec.GetDomain(), domain) || spec.GetFleet() == nil {
				continue
			}
			if spec.GetPublish().GetMove() != nil || mc.route == nil {
				mc.routeID, mc.route = id, spec
			}
		}
	}
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		m, merr := tx.DNSProviderMoveOf(ctx, domain)
		if merr == nil {
			mc.existing, mc.hasExisting = m, true
		} else if !errors.Is(merr, store.ErrNotFound) {
			return merr
		}
		if mc.routeID == "" && mc.hasExisting {
			mc.routeID = mc.existing.RouteID
		}
		if mc.routeID != "" {
			if res, rerr := tx.GetResourceByID(ctx, mc.routeID); rerr == nil && res.Spec != nil {
				placed, perr := tx.Placement(ctx, res.ID, res.Revision)
				if perr != nil {
					return perr
				}
				mc.servers = placed
			}
			recs, cerr := tx.CloudflareRecordsOf(ctx, mc.routeID)
			if cerr != nil {
				return cerr
			}
			mc.written = recs
		}
		return nil
	})
	return mc, err
}

// upsertMoveStart persists the initial dns_provider_moves row as soon as the
// first destination step of a Start move runs, so a crash mid-apply still
// guards both provider connections and surfaces the move.
func (p *Publisher) upsertMoveStart(ctx context.Context, changeID string, route revision.PublishRoute, dst *target) error {
	pub := route.After.GetPublish()
	mv := pub.GetMove()
	if pub == nil || mv == nil {
		return nil
	}
	domain := strings.ToLower(strings.TrimSpace(route.After.GetDomain()))
	now := p.now()
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		cur, err := tx.DNSProviderMoveOf(ctx, domain)
		if err == nil && store.IsActiveDNSMovePhase(cur.Phase) && cur.ToProvider == mv.GetProvider() && cur.FromProvider == pub.GetProvider() {
			return nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		fromKind := p.providerKindOf(ctx, pub.GetProvider())
		fromZoneID, fromZone := "", ""
		if recs, rerr := tx.CloudflareRecordsOf(ctx, route.ID); rerr == nil {
			for i := range recs {
				if recs[i].Provider == pub.GetProvider() {
					fromKind = recordKindOf(recs[i])
					fromZoneID = recs[i].ZoneID
					fromZone = recs[i].Zone
					break
				}
			}
		}
		return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
			Domain:              domain,
			RouteID:             route.ID,
			Phase:               store.DNSMovePlanned,
			FromProvider:        pub.GetProvider(),
			FromProviderKind:    fromKind,
			FromZoneID:          fromZoneID,
			FromZone:            fromZone,
			ToProvider:          mv.GetProvider(),
			ToProviderKind:      dst.providerKind,
			ToZoneID:            dst.zone.ID,
			ToZone:              dst.zone.Name,
			ToWay:               int32(mv.GetWay()),
			ExpectedNameservers: dnsproviders.NormalizeNameservers(dst.zone.Nameservers),
			StartChangeID:       changeID,
			StartedAt:           now,
			UpdatedAt:           now,
		})
	})
}

// Committed implements revision.PublishCommitter: updates dns_provider_moves
// synchronously right after a route change commits so Start immediately
// advances to dual_published and Cancel/Finish mark the terminal phase even
// when zero DNS delete steps were needed.
func (p *Publisher) Committed(ctx context.Context, changeID string, routes []revision.PublishRoute) {
	for i := range routes {
		r := routes[i]
		beforeMove := r.Before.GetPublish().GetMove()
		afterMove := r.After.GetPublish().GetMove()
		switch {
		case afterMove != nil:
			domain := strings.ToLower(strings.TrimSpace(r.After.GetDomain()))
			if beforeMove == nil {
				if dst, err := p.target(ctx, afterMove.GetProvider(), domain); err == nil {
					_ = p.upsertMoveStart(ctx, changeID, r, dst)
				}
			}
			_, _ = p.evaluateAndSaveMove(ctx, domain, false)
			p.wakeMoves()
		case beforeMove != nil:
			domain := strings.ToLower(strings.TrimSpace(r.Before.GetDomain()))
			if domain == "" {
				domain = strings.ToLower(strings.TrimSpace(r.After.GetDomain()))
			}
			terminal := store.DNSMoveCancelled
			if r.After != nil && r.After.GetPublish() != nil && r.After.GetPublish().GetProvider() == beforeMove.GetProvider() {
				terminal = store.DNSMoveFinished
			}
			now := p.now()
			_ = p.DB.Update(ctx, func(tx *store.Tx) error {
				cur, err := tx.DNSProviderMoveOf(ctx, domain)
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				cur.Phase = terminal
				cur.EndChangeID = changeID
				cur.Detail = ""
				cur.UpdatedAt = now
				return tx.PutDNSProviderMove(ctx, cur)
			})
			p.wakeMoves()
		}
	}
}

func (p *Publisher) wakeMoves() {
	p.moveMu.Lock()
	ch := p.moveWake
	p.moveMu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// WatchMoves evaluates active DNS provider moves every 30 s until ctx is done.
// When no move is active, it makes zero DNS or provider API calls.
func (p *Publisher) WatchMoves(ctx context.Context, logger *slog.Logger) {
	p.moveMu.Lock()
	if p.moveWake == nil {
		p.moveWake = make(chan struct{}, 1)
	}
	wake := p.moveWake
	p.moveMu.Unlock()

	run := func() {
		var active []store.DNSProviderMove
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			active, err = tx.DNSProviderMovesActive(ctx)
			return err
		}); err != nil {
			if logger != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "can't list active DNS provider moves", slog.String("error", err.Error()))
			}
			return
		}
		for i := range active {
			if ctx.Err() != nil {
				return
			}
			if _, err := p.evaluateAndSaveMove(ctx, active[i].Domain, false); err != nil && logger != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "can't evaluate active DNS provider move", slog.String("domain", active[i].Domain), slog.String("error", err.Error()))
			}
		}
	}

	timer := time.NewTimer(moveWatchEvery)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			run()
			timer.Reset(moveWatchEvery)
		case <-wake:
			run()
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(moveWatchEvery)
		}
	}
}
