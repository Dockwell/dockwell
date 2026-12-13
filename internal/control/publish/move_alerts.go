// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/store"
)

// What an active move waits on, a person or a failure, never a cache timer, for
// its built-in alert (ADR 0138, section 8).
const (
	// WaitingNameservers: every destination record is live, and the registrar
	// still delegates to the source.
	WaitingNameservers = "nameservers"
	// WaitingDNSSEC: signing or a DS record must go before the switch.
	WaitingDNSSEC = "dnssec"
	// WaitingDelegation: public DNS points at neither provider, mixes them, or
	// names no zone, or can't be read for long.
	WaitingDelegation = "delegation"
	// WaitingPropagation: public resolvers still serve the old delegation after
	// the registrar switched, or after it switched back. That is a cache wait
	// until the quiet period runs out, and a stall only after (A2).
	WaitingPropagation = "propagation"
	// WaitingDestination: the destination doesn't hold a live record for a
	// serving server, or can't be read.
	WaitingDestination = "destination"
	// WaitingServing: no server serves the domain.
	WaitingServing = "serving"
	// WaitingFinish: Finish can be planned.
	WaitingFinish = "finish"
	// WaitingFinishCleanup and WaitingCancelCleanup: Finish or Cancel committed
	// and its cleanup didn't complete.
	WaitingFinishCleanup = "finish_cleanup"
	WaitingCancelCleanup = "cancel_cleanup"
	// WaitingRelease: Release DNS management committed the route, and its
	// receipts are still Dockwell's.
	WaitingRelease = "release"
)

// cantTellFor is how long public DNS may go unread before that is the wait of a
// move that waited on nothing else (A1).
const cantTellFor = 10 * time.Minute

// moveWaitingOn is what a move waits on, as Traffic path shows it now, or ""
// while it waits on time alone. A destination nameserver that doesn't answer
// is the coverage alerts', so it waits on nothing here (A7).
func moveWaitingOn(v *MoveView) string {
	switch v.Move.Phase {
	case store.DNSMoveFinishing:
		return WaitingFinishCleanup
	case store.DNSMoveCancelling:
		return WaitingCancelCleanup
	case store.DNSMoveReleasing:
		return WaitingRelease
	case store.DNSMoveVerified:
		if v.CanFinish {
			return WaitingFinish
		}
		return ""
	case store.DNSMoveDelegated:
		if authCode(v.DetailCode) {
			return ""
		}
	}
	switch v.DetailCode {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED:
		if v.Move.Phase == store.DNSMoveDualPublished {
			return WaitingNameservers
		}
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE:
		return WaitingDNSSEC
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_WAITING_FOR_SERVING_SERVER:
		return WaitingServing
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_MISSING,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_HELD,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_ASSIGNED_NAMESERVERS,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PROXIED_RECORD_MISSING:
		return WaitingDestination
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING:
		return WaitingPropagation
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED:
		return WaitingDelegation
	default:
		// Cache waits (the quiet periods, the DS waits) wait on time alone.
	}
	return ""
}

// cantTell says code is a reading that can't tell where public DNS points or
// what the destination holds, rather than one that shows how the move stands.
func cantTell(code dockwellv1.DnsMoveDetailCode) bool {
	switch code {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE:
		return true
	default:
		return false
	}
}

// waitNext saves what a checked move waits on now. A reading that can't tell
// keeps the wait it interrupts, its start and its open alert alike: only an
// answer that shows how the move stands changes the wait (A1). A move that
// waited on nothing else waits on such a reading once it has lasted cantTellFor,
// from the last conclusive reading.
func waitNext(row *store.DNSProviderMove, v *MoveView, now time.Time) {
	waiting := moveWaitingOn(v)
	if !cantTell(v.DetailCode) {
		waitFrom(row, waiting, now)
		return
	}
	switch {
	case row.WaitingOn != "":
		waitFrom(row, row.WaitingOn, now)
	case v.DetailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE:
		waitFrom(row, WaitingDestination, now)
	case row.DelegationConfirmedAt != nil && now.Sub(*row.DelegationConfirmedAt) >= cantTellFor:
		waitFrom(row, WaitingDelegation, *row.DelegationConfirmedAt)
	default:
		waitFrom(row, "", now)
	}
}

// StallClock is when a move's wait starts to count toward its stall alert:
// when it began, but for propagation, once the cache wait it is has run out.
func StallClock(row store.DNSProviderMove) time.Time {
	if row.WaitingSince == nil {
		return time.Time{}
	}
	since := *row.WaitingSince
	if row.WaitingOn != WaitingPropagation {
		return since
	}
	if row.DelegationState == delegationStateReturning {
		return since.Add(quietPeriodDuration(row.CancelQuietSeconds))
	}
	return since.Add(quietPeriodDuration(row.QuietSeconds))
}

// saveReleaseWait saves that a move whose route Release DNS management already
// switched to manual DNS waits on that release, keeping when it began, unless
// the release completed or the move changed meanwhile.
func (p *Publisher) saveReleaseWait(ctx context.Context, domain string, mc moveContext) (store.DNSProviderMove, error) {
	row := mc.existing
	err := p.DB.Update(ctx, func(tx *store.Tx) error {
		cur, err := tx.DNSProviderMoveOf(ctx, domain)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !store.IsActiveDNSMovePhase(cur.Phase) || cur.StartChangeID != mc.existing.StartChangeID {
			row = cur
			return nil
		}
		now := p.now()
		waitFrom(&cur, WaitingRelease, now)
		// Nobody asks the providers' nameservers about a domain left to its operator.
		cur.Gaps, cur.CheckedAt, cur.UpdatedAt = nil, &now, now
		row = cur
		return tx.PutDNSProviderMove(ctx, cur)
	})
	return row, err
}

// waitFrom saves what row waits on, keeping when it began while it waits on the
// same thing, so a restart doesn't restart the count.
func waitFrom(row *store.DNSProviderMove, waiting string, now time.Time) {
	// A start after now was saved by a clock that ran ahead: count from now (A6).
	if waiting == row.WaitingOn && (waiting == "") == (row.WaitingSince == nil) &&
		(row.WaitingSince == nil || !row.WaitingSince.After(now)) {
		return
	}
	row.WaitingOn, row.WaitingSince = waiting, nil
	if waiting != "" {
		row.WaitingSince = &now
	}
}

// moveGaps asks the authoritative nameservers of each provider public DNS may
// send visitors to now, for every serving server's address and family, the way
// a move verifies its destination: the source until delegation agrees on the
// destination and the quiet period has ended, the destination once public DNS
// named it, until the cancel quiet period ends after a return, and the
// nameservers the registrar names when they are neither provider's (A5). known
// is false when this check can't tell, as when public DNS can't be read from
// here or no nameserver of any side answered, so the gaps saved stay as they
// were (ADR 0138, section 8).
func (p *Publisher) moveGaps(ctx context.Context, domain string, ev *moveEval, mc *moveContext, fromProvider, toProvider string, fromWay, toWay resourcev1.RouteWay) (gaps []store.DNSMoveGap, known bool) {
	if p.Delegation == nil {
		return nil, true
	}
	if ev.delegationState == delegationStateUnavailable && ev.delegationDetail == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY {
		// No public resolver answered this control server: what it can't reach
		// says more of its own network than of the providers.
		return nil, false
	}
	now := p.now()
	// The row as this check leaves it says which side visitors may reach.
	row := mc.existing
	saveDelegation(&row, ev.moveDelegation)
	state := ev.delegationState
	if state != delegationStateSource && state != delegationStateDestination && state != delegationStateOther {
		// Split, mixed or unreadable: the last conclusive reading says where
		// most visitors go, and both may be asked once delegation moved.
		state = row.ConfirmedState
	}
	quietOver := func(since *time.Time, quiet time.Duration) bool {
		return since != nil && now.Sub(*since) >= quiet
	}
	askSource := state != delegationStateOther &&
		(state != delegationStateDestination || !quietOver(finishClock(row), quietPeriodDuration(row.QuietSeconds)))
	// Only a destination public DNS named may have had visitors, not one a
	// stretch without readings might have (A11).
	askDestination := state == delegationStateDestination ||
		(row.DestinationSeen && state != delegationStateOther &&
			(state != delegationStateSource || !quietOver(row.SourceReturnedAt, quietPeriodDuration(row.CancelQuietSeconds))))
	askOther := state == delegationStateOther && ev.delegationState == delegationStateOther
	if !askSource && !askDestination && !askOther {
		return nil, true
	}
	expected := ev.expected
	if !ev.expectedRead {
		var err error
		if expected, err = p.expectedServingAddresses(ctx, domain, mc.servers, ev.fromRows, ev.toRows); err != nil {
			p.log().WarnContext(ctx, "can't read the servers a DNS move serves", slog.String("domain", domain), slog.String("error", err.Error()))
			return nil, false
		}
	}
	if len(expected) == 0 {
		return nil, true
	}
	type ask struct {
		side, provider string
		nameservers    []string
		proxied        bool
	}
	var asks []ask
	if askSource {
		asks = append(asks, ask{store.DNSMoveSource, fromProvider, ev.fromNS, fromWay == resourcev1.RouteWay_ROUTE_WAY_PROXY})
	}
	// The phase check just heard every destination nameserver answer for every
	// address when it verified.
	if askDestination && (ev.delegationState != delegationStateDestination || ev.phase != store.DNSMoveVerified) {
		asks = append(asks, ask{store.DNSMoveDestination, toProvider, ev.expectedNS, toWay == resourcev1.RouteWay_ROUTE_WAY_PROXY})
	}
	if askOther {
		asks = append(asks, ask{store.DNSMoveOther, "", ev.observedNS, false})
	}
	for _, a := range asks {
		if g, ok := p.sideGap(ctx, domain, a.side, a.provider, a.nameservers, expected, a.proxied); ok {
			gaps = append(gaps, g)
		}
	}
	if ctx.Err() != nil {
		return nil, false
	}
	return gaps, true
}

// sideGap asks each of a side's nameservers for every expected address, each
// lookup on its own timeout and all at once, so a slow path doesn't read as one
// that doesn't answer (A10). It says the side's first failure, if any. The gap
// is full when no nameserver answered with any of the addresses (A4).
func (p *Publisher) sideGap(ctx context.Context, domain, side, provider string, nameservers []string, expected []expectedAddr, proxied bool) (store.DNSMoveGap, bool) {
	if len(nameservers) == 0 {
		return store.DNSMoveGap{}, false
	}
	want := map[string][]netip.Addr{}
	for _, exp := range expected {
		want[exp.typ] = append(want[exp.typ], exp.addr)
	}
	type result struct {
		ns, typ, missing string
		code             dockwellv1.DnsMoveDetailCode
		some             bool
	}
	var asked []result
	for _, ns := range nameservers {
		for _, typ := range []string{"A", "AAAA"} {
			if len(want[typ]) > 0 {
				asked = append(asked, result{ns: ns, typ: typ})
			}
		}
	}
	var wg sync.WaitGroup
	for i := range asked {
		wg.Go(func() {
			r := &asked[i]
			lookupCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationQueryTimeout)
			defer cancel()
			ans, err := p.Delegation.AuthoritativeLookup(lookupCtx, r.ns, domain, r.typ)
			r.code, r.missing = p.checkAuthoritativeAnswer(ctx, r.ns, domain, r.typ, want[r.typ], proxied, ans, err)
			r.some = err == nil && ans.RCode == 0 && ans.Authoritative && answersWith(ans.Addresses, want[r.typ], proxied)
		})
	}
	wg.Wait()
	answered := slices.ContainsFunc(asked, func(r result) bool { return r.some })
	for i := range asked {
		r := &asked[i]
		if r.code == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
			continue
		}
		return store.DNSMoveGap{
			Side: side, Provider: provider, Code: r.code.String(), Nameserver: r.ns, RecordType: r.typ, Address: r.missing,
			ServerID: serverOf(expected, r.typ, r.missing), Full: !answered,
		}, true
	}
	return store.DNSMoveGap{}, false
}

// answersWith says an authoritative answer holds one of want, or, for a
// proxied side, any address.
func answersWith(addresses []string, want []netip.Addr, proxied bool) bool {
	for _, raw := range addresses {
		a, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		if proxied || slices.Contains(want, a.Unmap()) {
			return true
		}
	}
	return false
}

// authCode says code is an authoritative nameserver's failure to answer.
func authCode(code dockwellv1.DnsMoveDetailCode) bool {
	switch code {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_UNREACHABLE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_DNS_ERROR,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NOT_AUTHORITATIVE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS:
		return true
	default:
		return false
	}
}

// serverOf is the serving server whose address of typ is addr, if any.
func serverOf(expected []expectedAddr, typ, addr string) string {
	for _, exp := range expected {
		if exp.typ == typ && exp.addr.String() == addr {
			return exp.server
		}
	}
	return ""
}
