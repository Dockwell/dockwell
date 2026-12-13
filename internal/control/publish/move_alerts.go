// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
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
	// WaitingDelegation: public DNS can't be read, disagrees, or points at
	// neither provider.
	WaitingDelegation = "delegation"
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

// moveWaitingOn is what a move waits on, as Traffic path shows it now, or ""
// while it waits on time alone. The delegated phase, where the destination
// doesn't answer yet, is the coverage alert's, so it waits on nothing here.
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
		return ""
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
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED,
		dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING:
		return WaitingDelegation
	default:
		// Cache waits (the quiet periods, the DS waits) wait on time alone.
	}
	return ""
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
	if waiting == row.WaitingOn && (waiting == "") == (row.WaitingSince == nil) {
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
// destination and the quiet period has ended, and the destination once
// delegation reached it, until the cancel quiet period ends after a return.
// Each side's first failure is its gap (ADR 0138, section 8).
func (p *Publisher) moveGaps(ctx context.Context, domain string, ev *moveEval, mc *moveContext, fromProvider, toProvider string, fromWay, toWay resourcev1.RouteWay) []store.DNSMoveGap {
	if p.Delegation == nil {
		return nil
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
	if state == delegationStateOther {
		return nil
	}
	quietOver := func(since *time.Time, seconds int64) bool {
		return since != nil && now.Sub(*since) >= quietPeriodDuration(seconds)
	}
	askSource := state != delegationStateDestination || !quietOver(finishClock(row), row.QuietSeconds)
	askDestination := state == delegationStateDestination ||
		(row.EverDelegated && (state != delegationStateSource || !quietOver(row.SourceReturnedAt, row.CancelQuietSeconds)))
	if !askSource && !askDestination {
		return nil
	}
	expected := ev.expected
	if !ev.expectedRead {
		var err error
		if expected, err = p.expectedServingAddresses(ctx, domain, mc.servers, ev.fromRows, ev.toRows); err != nil {
			p.log().WarnContext(ctx, "can't read the servers a DNS move serves", slog.String("domain", domain), slog.String("error", err.Error()))
			return nil
		}
	}
	if len(expected) == 0 {
		return nil
	}
	var gaps []store.DNSMoveGap
	if askSource {
		if g, ok := p.sideGap(ctx, domain, store.DNSMoveSource, fromProvider, ev.fromNS, expected, fromWay == resourcev1.RouteWay_ROUTE_WAY_PROXY); ok {
			gaps = append(gaps, g)
		}
	}
	if askDestination {
		switch {
		case ev.delegationState == delegationStateDestination && ev.phase == store.DNSMoveVerified:
			// The phase check just heard every destination nameserver answer.
		case ev.delegationState == delegationStateDestination && ev.phase == store.DNSMoveDelegated && authCode(ev.detailCode):
			gaps = append(gaps, store.DNSMoveGap{
				Side: store.DNSMoveDestination, Provider: toProvider, Code: ev.detailCode.String(),
				Nameserver: ev.detailNameserver, RecordType: ev.detailRecordType, Address: ev.detailAddress,
				ServerID: serverOf(expected, ev.detailRecordType, ev.detailAddress),
			})
		default:
			if g, ok := p.sideGap(ctx, domain, store.DNSMoveDestination, toProvider, ev.expectedNS, expected, toWay == resourcev1.RouteWay_ROUTE_WAY_PROXY); ok {
				gaps = append(gaps, g)
			}
		}
	}
	return gaps
}

// sideGap asks each of a provider's nameservers for every expected address, and
// says the first that doesn't answer for one.
func (p *Publisher) sideGap(ctx context.Context, domain, side, provider string, nameservers []string, expected []expectedAddr, proxied bool) (store.DNSMoveGap, bool) {
	if len(nameservers) == 0 {
		return store.DNSMoveGap{}, false
	}
	want := map[string][]netip.Addr{}
	for _, exp := range expected {
		want[exp.typ] = append(want[exp.typ], exp.addr)
	}
	lookupCtx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
	defer cancel()
	for _, ns := range nameservers {
		for _, typ := range []string{"A", "AAAA"} {
			if len(want[typ]) == 0 {
				continue
			}
			ans, err := p.Delegation.AuthoritativeLookup(lookupCtx, ns, domain, typ)
			code, missing := p.checkAuthoritativeAnswer(ctx, ns, domain, typ, want[typ], proxied, ans, err)
			if code == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
				continue
			}
			return store.DNSMoveGap{
				Side: side, Provider: provider, Code: code.String(), Nameserver: ns, RecordType: typ, Address: missing,
				ServerID: serverOf(expected, typ, missing),
			}, true
		}
	}
	return store.DNSMoveGap{}, false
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
