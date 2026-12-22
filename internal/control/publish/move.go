// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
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
	// moveCancelDelete removes a destination record after Cancel's preflight
	// confirms source delegation and expiration of any quiet wait.
	moveCancelDelete = "dns_move_cancel_delete"
	// moveCancelRelease lets go of a destination receipt during Cancel without
	// contacting the destination provider (used when the destination is
	// unreachable with release_move, or for taken-on records) after the Cancel
	// preflight.
	moveCancelRelease = "dns_move_cancel_release"
	// moveFinishDelete removes an old-provider record after Finish's preflight
	// confirms destination delegation, authoritative answers and cache expiry.
	moveFinishDelete = "dns_move_finish_delete"
	// moveFinishRelease lets go of an old-provider receipt without calling the
	// old provider (used with release_previous when the old provider is
	// unreachable, or for taken-on hand-made records), after the Finish preflight.
	moveFinishRelease = "dns_move_finish_release"
	// moveRemoveConflict deletes an extra admin-consented conflicting record at
	// the destination during Move Start after backing it up as pending.
	moveRemoveConflict = "dns_move_remove_conflict"
	moveDetachBackup   = "dns_move_detach_backup"
	moveReleaseRecord  = "dns_move_release_record"
	moveDropServer     = "dns_move_drop_server"
	moveTakeOn         = "dns_move_take_on"
	moveRetain         = "dns_move_retain"
	// moveReconnect takes back a record the route handed to the operator when
	// it publishes through that provider again (ADR 0138).
	moveReconnect = "dns_move_reconnect"
)

const (
	moveWatchEvery     = 30 * time.Second
	moveRefreshFloor   = 30 * time.Second
	moveForceThrottle  = 10 * time.Second
	defaultQuietPeriod = 48 * time.Hour
	moveObservationGap = 2 * time.Minute
)

// Delegation state values stored on dns_provider_moves.delegation_state.
const (
	delegationStateSource         = "source"
	delegationStateDestination    = "destination"
	delegationStateSplit          = "split"
	delegationStateMixed          = "mixed"
	delegationStateParentMismatch = "parent_mismatch"
	delegationStateReturning      = "returning"
	delegationStateOther          = "other"
	delegationStateUnavailable    = "unavailable"
)

type moveCall struct {
	done chan struct{}
	// began uses the monotonic clock to order probes and explicit requests,
	// independently of the wall clock used for DNS observations and waits.
	began time.Time
	row   *store.DNSProviderMove
	err   error
}

// MoveView is the evaluated status of a fleet domain's active DNS provider move
// returned to DomainService for TrafficPath rendering (ADR 0138).
type MoveView struct {
	Move              store.DNSProviderMove
	CanCancel         bool
	CanFinish         bool
	FromUnreadable    bool
	ToUnreadable      bool
	DNSSECActive      bool
	FinishReadyAt     *time.Time
	CancelReadyAt     *time.Time
	DNSSECReadyAt     *time.Time
	DetailCode        dockwellv1.DnsMoveDetailCode
	CancelBlockedCode dockwellv1.DnsMoveDetailCode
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
	DNSSECActive        bool
}

type moveEval struct {
	phase string
	moveDelegation
	fromNS           []string
	expectedNS       []string
	fromUnreadable   bool
	toUnreadable     bool
	dnssecActive     bool
	detailCode       dockwellv1.DnsMoveDetailCode
	delegationDetail dockwellv1.DnsMoveDetailCode
	detailNameserver string
	detailRecordType string
	detailAddress    string
	detailProvider   string
	fromZoneID       string
	fromZone         string
	fromKind         string
	toZoneID         string
	toZone           string
	toKind           string
	// fromRows and toRows are the route's address receipts at each side, and
	// expected the serving addresses, once read (ADR 0138, slice 2's gaps).
	fromRows, toRows []store.CloudflareRecord
	expected         []expectedAddr
	expectedRead     bool
}

type moveDelegation struct {
	observedAt         time.Time
	delegationState    string
	observedNS         []string
	split              bool
	reachedDestination bool
	sourceSeen         bool
	quietSeconds       int64
	cancelQuietSeconds int64
	ds                 dnsproviders.DelegationResult
	// signing says the source provider reports DNSSEC signing for the zone.
	signing bool
	// unsigned says every source nameserver served no DNSKEY at this reading.
	// Anything else, a key or a failed read, counts as signed (Q2).
	unsigned bool
}

type expectedAddr struct {
	server string
	typ    string
	addr   netip.Addr
}

func (p *Publisher) log() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

func quietPeriodDuration(quietSeconds int64) time.Duration {
	if quietSeconds <= 0 {
		return defaultQuietPeriod
	}
	return time.Duration(quietSeconds) * time.Second
}

func computeQuietSeconds(previous int64, parentTTL, retiringTTL uint32) int64 {
	if parentTTL == 0 || retiringTTL == 0 {
		previous = max(previous, int64(defaultQuietPeriod/time.Second))
	}
	return max(previous, int64(parentTTL), int64(retiringTTL))
}

func saveDelegation(row *store.DNSProviderMove, d moveDelegation) {
	saveDSObservation(row, d)
	now := d.observedAt
	conclusive := d.delegationState == delegationStateSource || d.delegationState == delegationStateDestination
	blind := conclusive && missedMoveObservation(*row, now)
	row.DelegationObservedAt = &now
	row.DelegationState = d.delegationState
	row.ObservedNameservers = d.observedNS
	row.DelegationSplit = d.split
	row.EverDelegated = row.EverDelegated || d.reachedDestination || blind
	row.DestinationSeen = row.DestinationSeen || d.reachedDestination
	row.QuietSeconds = max(row.QuietSeconds, d.quietSeconds)
	row.CancelQuietSeconds = max(row.CancelQuietSeconds, d.cancelQuietSeconds)
	if conclusive {
		row.DelegationConfirmedAt = &now
		row.ConfirmedState = d.delegationState
	}
	if blind {
		row.BlindEndedAt = &now
	}
	if d.sourceSeen {
		row.LastSourceSeenAt = &now
		if d.delegationState == delegationStateSource {
			row.DelegatedAt = nil
		}
	}
	if d.delegationState == delegationStateDestination && (row.DelegatedAt == nil ||
		(row.LastSourceSeenAt != nil && row.LastSourceSeenAt.After(*row.DelegatedAt))) {
		row.DelegatedAt = &now
	}
	if d.reachedDestination || blind {
		row.SourceReturnedAt = nil
	}
	if d.delegationState == delegationStateSource && row.EverDelegated && row.SourceReturnedAt == nil {
		row.SourceReturnedAt = &now
	}
}

// A recursive answer may carry only the remaining TTL. Remember whether
// the parent supplied a full positive TTL before using a shorter wait.
//
// The DS wait is skipped only for a zone the source never signed: every source
// nameserver served no DNSKEY, signing wasn't reported, and the parent showed no
// DS at every conclusive reading. A DS removed before the move started can still
// sit in a validating resolver's cache, and the move only makes that worse for a
// signed zone, so a key, reported signing, an unreadable DNSKEY or DS, or a
// blind stretch keeps the wait (ADR 0138, Q2).
func saveDSObservation(row *store.DNSProviderMove, d moveDelegation) {
	now, ds := d.observedAt, d.ds
	row.DSQuietSeconds = max(row.DSQuietSeconds, int64(ds.ParentTTL), int64(ds.DSTTL), int64(ds.ParentDSTTL))
	row.DSTTLSeconds = max(row.DSTTLSeconds, int64(ds.ParentDSTTL))
	uncertain := ds.DSUnchecked || ds.DSRecursiveUnchecked || ds.ParentState != dnsproviders.DelegationAgreed
	if uncertain && !row.DSNeedsWait {
		row.DSClearedAt = nil
	}
	row.DSNeedsWait = row.DSNeedsWait || ds.DSPresent || uncertain || d.signing || !d.unsigned
	if ds.DSPresent {
		row.DSClearedAt = nil
		row.DSConfirmedAt = &now
		return
	}
	if ds.DSUnchecked || ds.DSRecursiveUnchecked || ds.ParentState != dnsproviders.DelegationAgreed {
		return
	}

	last := row.StartedAt
	if row.DSConfirmedAt != nil {
		last = *row.DSConfirmedAt
	}
	blind := !last.IsZero() && now.Sub(last) > moveObservationGap
	row.DSNeedsWait = row.DSNeedsWait || blind
	if row.DSNeedsWait && (row.DSTTLSeconds == 0 || ds.ParentTTL == 0 || blind) {
		row.DSQuietSeconds = max(row.DSQuietSeconds, int64(defaultQuietPeriod/time.Second))
	}
	if row.DSClearedAt == nil || blind {
		row.DSClearedAt = &now
	}
	row.DSConfirmedAt = &now
}

func dnssecStatus(row store.DNSProviderMove, d moveDelegation, delegationCode dockwellv1.DnsMoveDetailCode) (dockwellv1.DnsMoveDetailCode, *time.Time) {
	switch d.delegationState {
	case delegationStateSource:
	case delegationStateDestination:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_DELEGATION_AT_DESTINATION, nil
	default:
		return delegationCode, nil
	}
	switch {
	case d.ds.DSPresent:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE, nil
	case d.ds.DSUnchecked || d.ds.DSRecursiveUnchecked || row.DSClearedAt == nil:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED, nil
	}
	if !row.DSNeedsWait {
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE, nil
	}
	until := row.DSClearedAt.Add(quietPeriodDuration(row.DSQuietSeconds))
	if d.observedAt.Before(until) {
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT, &until
	}
	return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE, nil
}

// Nameserver instructions have the same DS cache guard as turning signing off.
func nameserverDNSSECStatus(row store.DNSProviderMove, d moveDelegation, delegationCode dockwellv1.DnsMoveDetailCode, signing bool) dockwellv1.DnsMoveDetailCode {
	if delegationCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
		return delegationCode
	}
	saveDSObservation(&row, d)
	if !signing && !row.DSNeedsWait {
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	}
	code, _ := dnssecStatus(row, d, delegationCode)
	if signing {
		return code
	}
	switch code {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT
	default:
		return code
	}
}

func missedMoveObservation(row store.DNSProviderMove, now time.Time) bool {
	last := row.StartedAt
	if row.DelegationConfirmedAt != nil {
		last = *row.DelegationConfirmedAt
	}
	return !last.IsZero() && now.Sub(last) > moveObservationGap
}

func finishClock(row store.DNSProviderMove) *time.Time {
	latest := row.DelegatedAt
	for _, at := range []*time.Time{row.LastSourceSeenAt, row.BlindEndedAt} {
		if at != nil && (latest == nil || at.After(*latest)) {
			latest = at
		}
	}
	return latest
}

// saveMoveObservation records a safety check even when it refuses the plan or
// apply. A delegation excursion seen between background probes must still
// restart the relevant quiet period.
func (p *Publisher) saveMoveObservation(ctx context.Context, before store.DNSProviderMove, delegation moveDelegation) (store.DNSProviderMove, error) {
	var row store.DNSProviderMove
	err := p.DB.Update(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.DNSProviderMoveOf(ctx, before.Domain)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if !store.IsActiveDNSMovePhase(row.Phase) || row.RouteID != before.RouteID || row.StartChangeID != before.StartChangeID ||
			(row.DelegationObservedAt != nil && delegation.observedAt.Before(*row.DelegationObservedAt)) {
			return &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: before.Domain},
				Message: fmt.Sprintf("the DNS move for %s changed during the check. Open Traffic path and plan it again", before.Domain),
			}
		}
		saveDelegation(&row, delegation)
		row.UpdatedAt = p.now()
		return tx.PutDNSProviderMove(ctx, row)
	})
	return row, err
}

// DetailCodeToString encodes a DnsMoveDetailCode as its stable proto enum name
// for persistence in dns_provider_moves.detail_code.
func DetailCodeToString(c dockwellv1.DnsMoveDetailCode) string {
	if c == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
		return ""
	}
	return dockwellv1.DnsMoveDetailCode_name[int32(c)]
}

// DetailCodeFromString decodes a persisted detail_code string back to the
// protobuf enum value.
func DetailCodeFromString(s string) dockwellv1.DnsMoveDetailCode {
	if s == "" {
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	}
	if v, ok := dockwellv1.DnsMoveDetailCode_value[s]; ok {
		return dockwellv1.DnsMoveDetailCode(v)
	}
	return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
}

func hasAnyNS(observed, set []string) bool {
	for _, ns := range observed {
		if slices.Contains(set, ns) {
			return true
		}
	}
	return false
}

func matchesProviderOnly(observed, want, forbid []string) bool {
	if len(want) == 0 || len(observed) == 0 {
		return false
	}
	if hasAnyNS(observed, forbid) {
		return false
	}
	return dnsproviders.NameserversMatch(observed, want)
}

func unavailableReasonCode(reason string) dockwellv1.DnsMoveDetailCode {
	switch reason {
	case dnsproviders.DelegationReasonServFail:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL
	case dnsproviders.DelegationReasonNXDomain:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN
	case dnsproviders.DelegationReasonNoNS:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS
	case dnsproviders.DelegationReasonDisabled:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED
	default:
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
	}
}

// classifyDelegation evaluates both the 2-of-3 recursive NS result and the
// parent-zone referral (RD=0) against the source and destination nameserver
// sets (D2, D8, D10).
func classifyDelegation(delRes dnsproviders.DelegationResult, fromNS, toNS []string) (state string, split bool, detailCode dockwellv1.DnsMoveDetailCode) {
	switch delRes.State {
	case dnsproviders.DelegationUnavailable:
		// N3: when the registrar names nameservers that don't host the zone,
		// recursive resolvers answer SERVFAIL (or NXDOMAIN), while the parent
		// referral agrees on those nameservers. If they belong to neither
		// provider, classify the reading as other so visitors' outage pages
		// quickly and Copy nameservers shows.
		if (delRes.Reason == dnsproviders.DelegationReasonServFail || delRes.Reason == dnsproviders.DelegationReasonNXDomain) &&
			delRes.ParentState == dnsproviders.DelegationAgreed {
			if parentObs := dnsproviders.NormalizeNameservers(delRes.ParentNameservers); len(parentObs) > 0 &&
				!hasAnyNS(parentObs, fromNS) && !hasAnyNS(parentObs, toNS) {
				return delegationStateOther, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER
			}
		}
		return delegationStateUnavailable, false, unavailableReasonCode(delRes.Reason)
	case dnsproviders.DelegationSplit:
		if delRes.ParentState == dnsproviders.DelegationAgreed &&
			matchesProviderOnly(delRes.ParentNameservers, fromNS, toNS) && hasAnyNS(delRes.SeenNameservers, toNS) {
			return delegationStateReturning, true, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING
		}
		return delegationStateSplit, true, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT
	case dnsproviders.DelegationAgreed:
	default:
		return delegationStateUnavailable, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
	}

	obs := dnsproviders.NormalizeNameservers(delRes.Nameservers)
	parentObs := dnsproviders.NormalizeNameservers(delRes.ParentNameservers)

	recHasFrom := hasAnyNS(obs, fromNS)
	recHasTo := hasAnyNS(obs, toNS)
	recIsSource := matchesProviderOnly(obs, fromNS, toNS)
	recIsDest := matchesProviderOnly(obs, toNS, fromNS)

	switch delRes.ParentState {
	case dnsproviders.DelegationSplit:
		return delegationStateSplit, true, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT
	case dnsproviders.DelegationAgreed:
		if len(parentObs) == 0 {
			return delegationStateUnavailable, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE
		}
	default:
		// Parent referral could not be read: never treat child-side NS alone
		// as conclusive for either Finish or Cancel (D10).
		return delegationStateUnavailable, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE
	}

	parentHasFrom := hasAnyNS(parentObs, fromNS)
	parentHasTo := hasAnyNS(parentObs, toNS)
	parentIsSource := matchesProviderOnly(parentObs, fromNS, toNS)
	parentIsDest := matchesProviderOnly(parentObs, toNS, fromNS)

	switch {
	case recIsDest && parentIsDest:
		return delegationStateDestination, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	case recIsSource && parentIsSource:
		return delegationStateSource, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	case (recHasFrom && recHasTo) || (parentHasFrom && parentHasTo) || (recHasTo && !recIsDest) || (parentHasTo && !parentIsDest):
		return delegationStateMixed, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED
	case parentIsDest && !recIsDest:
		// Parent already refers to destination while recursive resolvers still
		// cache the old delegation: transition is actively in flight.
		return delegationStateSplit, true, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT
	case recIsDest && parentIsSource:
		return delegationStateReturning, true, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING
	case recIsDest && !parentIsDest:
		// Child apex NS RRset points at destination while parent referral still
		// points elsewhere (D10): refuse Finish and Cancel until registrar matches.
		return delegationStateParentMismatch, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH
	default:
		return delegationStateOther, false, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER
	}
}

func cancelStatus(now time.Time, delegationState string, detailCode dockwellv1.DnsMoveDetailCode, everDelegated bool, sourceReturnedAt *time.Time, quiet time.Duration) (allowed bool, readyAt *time.Time, blockedCode dockwellv1.DnsMoveDetailCode) {
	if delegationState != delegationStateSource {
		switch delegationState {
		case delegationStateDestination:
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_AT_DESTINATION
		case delegationStateSplit:
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT
		case delegationStateMixed:
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED
		case delegationStateParentMismatch:
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH
		case delegationStateReturning:
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING
		case delegationStateOther:
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER
		default:
			if detailCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
				return false, nil, detailCode
			}
			return false, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
		}
	}
	if !everDelegated {
		return true, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	}
	if sourceReturnedAt == nil {
		until := now.Add(quiet)
		return false, &until, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT
	}
	until := sourceReturnedAt.Add(quiet)
	if now.Before(until) {
		return false, &until, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT
	}
	return true, nil, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
}

// proxiedRecordTTL is the TTL of a proxied Cloudflare record, Cloudflare's
// automatic one. A resolver that asked a proxied provider just before its
// delegation expired keeps the proxy's addresses that long, and they stop
// answering for the domain once Finish or Cancel deletes its record there
// (ADR 0138, section 8, part b, B5).
const proxiedRecordTTL = 300 * time.Second

// finishQuiet is how long Finish waits after the clock finishClock gives: the
// quiet period, and a proxied source's record TTL on top.
func finishQuiet(row store.DNSProviderMove) time.Duration {
	quiet := quietPeriodDuration(row.QuietSeconds)
	if resourcev1.RouteWay(row.FromWay) == resourcev1.RouteWay_ROUTE_WAY_PROXY {
		quiet += proxiedRecordTTL
	}
	return quiet
}

// cancelQuiet is how long Cancel waits after delegation returns to the source:
// the reverse quiet period, and a proxied destination's record TTL on top (B5).
func cancelQuiet(row store.DNSProviderMove) time.Duration {
	quiet := quietPeriodDuration(row.CancelQuietSeconds)
	if resourcev1.RouteWay(row.ToWay) == resourcev1.RouteWay_ROUTE_WAY_PROXY {
		quiet += proxiedRecordTTL
	}
	return quiet
}

func finishStatus(now time.Time, phase string, delegatedAt *time.Time, quiet time.Duration, fromUnreadable bool) (canFinish bool, finishReadyAt *time.Time) {
	if phase != store.DNSMoveVerified && phase != store.DNSMoveFinishing {
		return false, nil
	}
	if fromUnreadable {
		// Release-without-delete leaves old records in place at the source, so
		// cached resolvers keep working immediately once verified (D1).
		return true, nil
	}
	if delegatedAt == nil {
		until := now.Add(quiet)
		return false, &until
	}
	until := delegatedAt.Add(quiet)
	if now.Before(until) {
		return false, &until
	}
	return true, nil
}

func (p *Publisher) moveViewFromRow(now time.Time, row store.DNSProviderMove) *MoveView {
	detailCode := DetailCodeFromString(row.DetailCode)
	if missedMoveObservation(row, now) && (row.DelegationState == delegationStateSource || row.DelegationState == delegationStateDestination) {
		row.DelegationState = delegationStateUnavailable
		detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
	}
	if row.Phase == store.DNSMoveDualPublished &&
		(detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED || detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE) &&
		(row.DSConfirmedAt == nil || now.Sub(*row.DSConfirmedAt) > moveObservationGap) {
		detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED
	}
	canCancel, cancelReadyAt, cancelBlocked := cancelStatus(
		now,
		row.DelegationState,
		detailCode,
		row.EverDelegated,
		row.SourceReturnedAt,
		cancelQuiet(row),
	)
	canFinish, finishReadyAt := finishStatus(now, row.Phase, finishClock(row), finishQuiet(row), row.FromUnreadable)
	if row.DelegationState != delegationStateDestination {
		canFinish, finishReadyAt = false, nil
	}
	switch row.Phase {
	case store.DNSMoveFinishing:
		if row.DelegationState != delegationStateDestination && detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
			detailCode = cancelBlocked
		}
		canCancel, cancelReadyAt, cancelBlocked = false, nil, 0
		if detailCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
			canFinish = false
		}
		if row.DelegationState == delegationStateSource {
			detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_AT_SOURCE
		}
	case store.DNSMoveCancelling:
		canFinish, finishReadyAt = false, nil
	case store.DNSMoveReleasing:
		canFinish, finishReadyAt = false, nil
		canCancel, cancelReadyAt, cancelBlocked = false, nil, 0
		detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	}
	if !canFinish && finishReadyAt != nil {
		detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_QUIET_WAIT
	}
	var dnssecReadyAt *time.Time
	if row.DSClearedAt != nil && (detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT ||
		detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT) {
		until := row.DSClearedAt.Add(quietPeriodDuration(row.DSQuietSeconds))
		dnssecReadyAt = &until
	}
	return &MoveView{
		DNSSECReadyAt:     dnssecReadyAt,
		Move:              row,
		CanCancel:         canCancel,
		CanFinish:         canFinish,
		FromUnreadable:    row.FromUnreadable,
		ToUnreadable:      row.ToUnreadable,
		DNSSECActive:      row.DNSSECActive,
		FinishReadyAt:     finishReadyAt,
		CancelReadyAt:     cancelReadyAt,
		DetailCode:        detailCode,
		CancelBlockedCode: cancelBlocked,
	}
}

// CheckMoveStart validates that a fleet domain can start a live move from
// fromProvider to toProvider and returns the resolved zone/nameserver summary,
// DNSSEC status (ADR 0138). The publishing steps describe each record taken on.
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
	if err := p.checkCloudEntryForMove(ctx, domain, src.provider, src.providerKind, dst.provider, dst.providerKind, toWay); err != nil {
		return nil, err
	}
	dnssecActive := false
	if p.Delegation != nil {
		if delRes, derr := p.Delegation.Delegation(ctx, src.zone.Name); derr == nil && delRes.DSPresent {
			dnssecActive = true
		}
	}
	if !dnssecActive {
		if dr, ok := src.dns.(dnsproviders.DNSSECReader); ok {
			if enabled, derr := dr.DNSSECEnabled(ctx, src.zone); derr == nil && enabled {
				dnssecActive = true
			}
		}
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
		DNSSECActive:        dnssecActive,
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
			IsFleet:      true,
			SubReason:    "same_nameservers",
			Message: fmt.Sprintf(
				"%s's zones at %s and %s share the same assigned nameservers (%s), so public DNS delegation cannot tell them apart. Dockwell refuses moving live records between scopes with identical nameservers",
				domain, src.provider, dst.provider, strings.Join(dstNS, ", "),
			),
		}
	}
	return nil
}

// checkCloudEntryForMove allows moving a fleet domain behind a stable ready
// Hetzner Cloud entry using direct DNS (OWN_HTTPS), while refusing moves while
// an entry create/remove is in transition or when a proxy destination is asked
// for (ADR 0138, section 8, part e).
func (p *Publisher) checkCloudEntryForMove(ctx context.Context, domain, fromProvider, fromKind, toProvider, toKind string, toWay resourcev1.RouteWay) error {
	var inTransition, needsCleanup, hasReady bool
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
		if err != nil {
			return err
		}
		for i := range entries {
			a := entries[i]
			if !strings.EqualFold(a.Name, domain) || store.HistoricalEntry(a.State) {
				continue
			}
			switch {
			case cloudEntryReady(ctx, tx, a):
				hasReady = true
			case a.State == "cleanup":
				needsCleanup = true
			default:
				inTransition = true
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if needsCleanup {
		return &revision.LiveProviderMoveError{
			Domain:       domain,
			FromProvider: fromProvider,
			FromKind:     fromKind,
			ToProvider:   toProvider,
			ToKind:       toKind,
			IsFleet:      true,
			SubReason:    "cloud_entry_cleanup",
			Message:      domain + " has a Hetzner Cloud entry that needs cleanup, so Dockwell can't move its DNS provider yet. Review its removal in Traffic path first",
		}
	}
	if inTransition {
		return &revision.LiveProviderMoveError{
			Domain:       domain,
			FromProvider: fromProvider,
			FromKind:     fromKind,
			ToProvider:   toProvider,
			ToKind:       toKind,
			IsFleet:      true,
			SubReason:    "cloud_entry",
			Message:      domain + " has a Hetzner Cloud entry change in progress, so Dockwell can't move its DNS provider yet. Wait for the Hetzner Cloud entry change to finish first",
		}
	}
	if hasReady && toWay == resourcev1.RouteWay_ROUTE_WAY_PROXY {
		return &revision.LiveProviderMoveError{
			Domain:       domain,
			FromProvider: fromProvider,
			FromKind:     fromKind,
			ToProvider:   toProvider,
			ToKind:       toKind,
			IsFleet:      true,
			SubReason:    "cloud_entry_proxy",
			Message:      domain + " uses a Hetzner Cloud entry, so Cloudflare's proxy would break its direct TCP pass-through. Move it with DNS-only records instead",
		}
	}
	return nil
}

func (p *Publisher) formatCancelRefusal(domain, zone, fromDisplay, toDisplay string, blockedCode dockwellv1.DnsMoveDetailCode, readyAt *time.Time) error {
	switch blockedCode {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_AT_DESTINATION:
		return fmt.Errorf("public DNS for %s already delegates to %s, so cancelling the move would leave %s with no answer. Point %s's nameservers back to %s at your registrar first",
			zone, toDisplay, domain, zone, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT:
		return fmt.Errorf("public resolvers disagree on %s's nameservers while delegation updates, so cancelling now could leave %s with no answer. Wait for delegation to settle back on %s, then cancel the move",
			zone, domain, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED:
		return fmt.Errorf("%s's delegation mixes nameservers from %s and %s, so cancelling now could leave %s with no answer. Keep only %s's nameservers at your registrar and wait for caches to clear before cancelling",
			zone, fromDisplay, toDisplay, domain, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH:
		return fmt.Errorf("public resolvers and the parent registry disagree on %s's nameservers, so cancelling now could leave %s with no answer. Restore %s's nameservers consistently at both your registrar and %s first",
			zone, domain, fromDisplay, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING:
		return fmt.Errorf("%s's registrar points back to %s, and public resolvers still cache %s's nameservers. Wait for those caches to expire before cancelling", zone, fromDisplay, toDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_OTHER:
		return fmt.Errorf("public DNS for %s points to nameservers outside %s, so Dockwell cannot confirm visitors reach %s before cancelling. Point %s back to %s first",
			zone, fromDisplay, fromDisplay, zone, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT:
		if readyAt != nil {
			rem := readyAt.Sub(p.now()).Round(time.Minute)
			if rem < time.Minute {
				rem = time.Minute
			}
			return fmt.Errorf("delegation for %s recently returned to %s, so resolvers may still cache %s's nameservers until %s (%s left). Wait for cached delegations to expire before cancelling",
				zone, fromDisplay, toDisplay, readyAt.UTC().Format(time.RFC3339), rem)
		}
		return fmt.Errorf("delegation for %s recently returned to %s, so resolvers may still cache %s's nameservers. Wait for cached delegations to expire before cancelling",
			zone, fromDisplay, toDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED:
		return fmt.Errorf("public DNS delegation checks are unavailable on this control plane, so Dockwell cannot confirm %s still delegates to %s before cancelling",
			zone, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL:
		return fmt.Errorf("public DNS resolvers returned SERVFAIL for %s, so Dockwell cannot confirm delegation stays on %s before cancelling. Check DNSSEC and nameserver settings at your registrar first",
			zone, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN:
		return fmt.Errorf("public DNS resolvers returned NXDOMAIN for %s, so Dockwell cannot confirm delegation stays on %s before cancelling",
			zone, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS:
		return fmt.Errorf("public DNS resolvers found no NS records for %s, so Dockwell cannot confirm delegation stays on %s before cancelling",
			zone, fromDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE:
		return fmt.Errorf("cannot read the parent registry referral for %s, so Dockwell cannot confirm delegation stays on %s before cancelling. Allow outbound DNS on port 53 and try again",
			zone, fromDisplay)
	default:
		return fmt.Errorf("cannot read public DNS delegation for %s, so Dockwell cannot confirm visitors still reach %s before cancelling. Allow outbound DNS on port 53 and check again",
			zone, fromDisplay)
	}
}

// verifyMoveBeforeCancel checks Cancel when planning and again during the
// preflight before apply commits the route revision.
// Cancel is allowed ONLY when fresh delegation cleanly agrees on the source
// provider (both 2-of-3 recursive and parent referral) and, if delegation ever
// may have reached the destination, the reverse quiet period has elapsed.
func (p *Publisher) verifyMoveBeforeCancel(ctx context.Context, rt revision.PublishRoute, serving map[string]*resourcev1.DnsProvider) error {
	beforePub := rt.Before.GetPublish()
	beforeMove := beforePub.GetMove()
	if beforePub == nil || beforeMove == nil {
		return nil
	}
	domain := strings.ToLower(strings.TrimSpace(cmp.Or(rt.After.GetDomain(), rt.Before.GetDomain())))

	var existing store.DNSProviderMove
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		existing, err = tx.DNSProviderMoveOf(ctx, domain)
		return err
	}); err != nil {
		return err
	}

	fromProv := beforePub.GetProvider()
	toProv := beforeMove.GetProvider()

	fromZone := existing.FromZone
	fromKind := existing.FromProviderKind
	fromNS := dnsproviders.NormalizeNameservers(existing.FromNameservers)
	if srcTarget, err := p.resolveProviderTarget(ctx, "", domain, fromProv, serving); err == nil {
		fromZone = srcTarget.zone.Name
		fromKind = srcTarget.providerKind
		if ns := dnsproviders.NormalizeNameservers(srcTarget.zone.Nameservers); len(ns) > 0 {
			fromNS = ns
		}
	}
	if fromKind == "" {
		fromKind = p.providerKindOf(ctx, fromProv)
	}

	toZone := existing.ToZone
	toKind := existing.ToProviderKind
	toNS := dnsproviders.NormalizeNameservers(existing.ExpectedNameservers)
	if len(toNS) == 0 || !rt.After.GetPublish().GetReleaseMove() {
		if dstTarget, err := p.resolveProviderTarget(ctx, "", domain, toProv, serving); err == nil {
			toZone = dstTarget.zone.Name
			toKind = dstTarget.providerKind
			if ns := dnsproviders.NormalizeNameservers(dstTarget.zone.Nameservers); len(ns) > 0 {
				toNS = ns
			}
		}
	}
	if toKind == "" {
		toKind = p.providerKindOf(ctx, toProv)
	}

	zone := cmp.Or(toZone, fromZone, domain)
	fromDisplay := dnsprovider.DisplayName(fromKind)
	toDisplay := dnsprovider.DisplayName(toKind)

	if len(fromNS) == 0 || len(toNS) == 0 {
		return &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_ASSIGNED_NAMESERVERS, Domain: domain, Zone: zone, From: fromDisplay, To: toDisplay, Cancel: true},
			Message: fmt.Sprintf("can't confirm both providers' nameservers for %s. Check the move in Traffic path before cancelling", domain),
		}
	}
	observation, _, detailCode := p.observeDelegation(ctx, zone, fromZone, fromNS, toNS, existing)
	row, err := p.saveMoveObservation(ctx, existing, observation)
	if err != nil {
		return err
	}
	allowed, readyAt, blockedCode := cancelStatus(p.now(), row.DelegationState, detailCode, row.EverDelegated, row.SourceReturnedAt, cancelQuiet(row))
	if !allowed {
		return &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{Code: blockedCode, Domain: domain, Zone: zone, From: fromDisplay, To: toDisplay, ReadyAt: readyAt, Cancel: true},
			Message: p.formatCancelRefusal(domain, zone, fromDisplay, toDisplay, blockedCode, readyAt).Error() + ". An install admin can choose Release DNS management in Traffic path.",
		}
	}
	return nil
}

// zone is the domain's zone as public delegation reads it, and sourceZone the
// source provider's zone, whose own nameservers are asked for its keys.
func (p *Publisher) observeDelegation(ctx context.Context, zone, sourceZone string, fromNS, toNS []string, existing store.DNSProviderMove) (moveDelegation, dnsproviders.DelegationResult, dockwellv1.DnsMoveDetailCode) {
	if p.Delegation == nil {
		return moveDelegation{delegationState: delegationStateUnavailable, observedAt: p.now()}, dnsproviders.DelegationResult{}, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED
	}
	result, err := p.Delegation.Delegation(ctx, zone)
	if err != nil {
		p.log().WarnContext(ctx, "public DNS delegation check failed", slog.String("zone", zone), slog.String("error", err.Error()))
		return moveDelegation{delegationState: delegationStateUnavailable, observedAt: p.now()}, result, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY
	}
	state, split, code := classifyDelegation(result, fromNS, toNS)
	observedNS := dnsproviders.NormalizeNameservers(result.Nameservers)
	if len(observedNS) == 0 && state == delegationStateOther {
		observedNS = dnsproviders.NormalizeNameservers(result.ParentNameservers)
	}
	observation := moveDelegation{
		observedAt:         p.now(),
		delegationState:    state,
		observedNS:         observedNS,
		split:              split,
		ds:                 result,
		reachedDestination: hasAnyNS(result.SeenNameservers, toNS) || hasAnyNS(result.Nameservers, toNS) || hasAnyNS(result.ParentNameservers, toNS),
		sourceSeen:         hasAnyNS(result.SeenNameservers, fromNS) || hasAnyNS(result.Nameservers, fromNS) || hasAnyNS(result.ParentNameservers, fromNS),
	}
	// Once the DS wait is needed it stays needed, so the keys are read only
	// until then, at the source's own nameservers.
	if !existing.DSNeedsWait {
		signed, err := p.Delegation.ZoneDNSKEY(ctx, fromNS, cmp.Or(sourceZone, zone))
		observation.unsigned = err == nil && !signed
	}
	// Record TTLs before the nameserver switch as well as after it. Lowering a
	// TTL doesn't shorten the lifetime of an older answer already in a cache.
	if observation.sourceSeen || state == delegationStateDestination {
		sourceTTL, _ := p.Delegation.ZoneNSAndSOATTL(ctx, fromNS, zone)
		observation.quietSeconds = max(existing.QuietSeconds, int64(result.ParentTTL), int64(sourceTTL))
		if state == delegationStateDestination {
			observation.quietSeconds = computeQuietSeconds(observation.quietSeconds, result.ParentTTL, sourceTTL)
		}
	}
	if observation.reachedDestination || (state == delegationStateSource && (existing.EverDelegated || missedMoveObservation(existing, observation.observedAt))) {
		destTTL, _ := p.Delegation.ZoneNSAndSOATTL(ctx, toNS, zone)
		observation.cancelQuietSeconds = max(existing.CancelQuietSeconds, int64(result.ParentTTL), int64(destTTL))
		if state == delegationStateDestination || state == delegationStateSource {
			observation.cancelQuietSeconds = computeQuietSeconds(observation.cancelQuietSeconds, result.ParentTTL, destTTL)
		}
	}
	return observation, result, code
}

// evaluateMoveState inspects live receipts, fresh public NS delegation (child
// recursive + parent referral + DS), source TTLs, and direct authoritative
// answers from every assigned destination nameserver. It never mutates the
// store or DNS providers.
func (p *Publisher) evaluateMoveState(
	ctx context.Context,
	domain string,
	servers []string,
	fromProvider string,
	toProvider string,
	fromWay resourcev1.RouteWay,
	toWay resourcev1.RouteWay,
	written []store.CloudflareRecord,
	serving map[string]*resourcev1.DnsProvider,
	existing store.DNSProviderMove,
) (moveEval, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	var res moveEval

	if existing.FromProvider == fromProvider && existing.ToProvider == toProvider {
		res.fromZoneID = existing.FromZoneID
		res.fromZone = existing.FromZone
		res.fromKind = existing.FromProviderKind
		res.fromNS = dnsproviders.NormalizeNameservers(existing.FromNameservers)
		res.toZoneID = existing.ToZoneID
		res.toZone = existing.ToZone
		res.toKind = existing.ToProviderKind
		res.expectedNS = dnsproviders.NormalizeNameservers(existing.ExpectedNameservers)
	}

	// Resolve destination provider and its assigned nameservers. Do NOT return
	// early on Unreadable so delegation and Cancel eligibility are still
	// evaluated cleanly (D2, D5).
	var toTarget *target
	toFailed := false
	if t, err := p.resolveProviderTarget(ctx, "", domain, toProvider, serving); err != nil {
		toFailed = true
		p.log().WarnContext(ctx, "cannot reach move destination DNS provider", slog.String("domain", domain), slog.String("provider", toProvider), slog.String("error", err.Error()))
		if errors.As(err, new(Unreadable)) {
			res.toUnreadable = true
		}
		if res.toKind == "" {
			res.toKind = p.providerKindOf(ctx, toProvider)
		}
	} else {
		toTarget = t
		res.toZoneID = toTarget.zone.ID
		res.toZone = toTarget.zone.Name
		res.toKind = toTarget.providerKind
		res.expectedNS = dnsproviders.NormalizeNameservers(toTarget.zone.Nameservers)
	}

	// Partition receipts into source and destination scopes.
	var fromRows, toRows []store.CloudflareRecord
	for i := range written {
		w := written[i]
		if w.Type != "A" && w.Type != "AAAA" {
			continue
		}
		if (toTarget != nil && sameRecordScope(w, toTarget)) || (toTarget == nil && w.Provider == toProvider) {
			toRows = append(toRows, w)
		} else if w.Provider == fromProvider || fromProvider == "" {
			fromRows = append(fromRows, w)
		}
	}
	res.fromRows, res.toRows = fromRows, toRows
	for i := range toRows {
		if toRows[i].State == store.CloudflareUnreadable {
			res.toUnreadable = true
		}
		if res.toZoneID == "" {
			res.toZoneID = toRows[i].ZoneID
		}
		if res.toZone == "" {
			res.toZone = toRows[i].Zone
		}
		if res.toKind == "" {
			res.toKind = recordKindOf(toRows[i])
		}
	}

	// Check source provider reachability, nameservers, and Cloudflare DNSSEC.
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
	cfDNSSEC := false
	if fromProvider != "" {
		fromTarget, ferr := p.resolveProviderTarget(ctx, "", domain, fromProvider, serving)
		if ferr != nil {
			if errors.As(ferr, new(Unreadable)) {
				res.fromUnreadable = true
			}
			if res.fromKind == "" {
				res.fromKind = p.providerKindOf(ctx, fromProvider)
			}
		} else {
			res.fromZoneID = fromTarget.zone.ID
			res.fromZone = fromTarget.zone.Name
			res.fromKind = fromTarget.providerKind
			if ns := dnsproviders.NormalizeNameservers(fromTarget.zone.Nameservers); len(ns) > 0 {
				res.fromNS = ns
			}
			if dr, ok := fromTarget.dns.(dnsproviders.DNSSECReader); ok {
				if enabled, derr := dr.DNSSECEnabled(ctx, fromTarget.zone); derr == nil {
					cfDNSSEC = enabled
				}
			}
		}
	}

	// Always read fresh public delegation, parent referral, DS, and source
	// apex TTL BEFORE any receipt-coverage early returns so planned/unreadable
	// states can never hide a moved, split, or unreadable delegation (D1, D2, D8, D9, D10).
	zoneName := cmp.Or(res.toZone, res.fromZone)
	observation, delRes, delDetailCode := p.observeDelegation(ctx, cmp.Or(zoneName, domain), res.fromZone, res.fromNS, res.expectedNS, existing)
	observation.signing = cfDNSSEC
	res.moveDelegation = observation
	res.delegationDetail = delDetailCode

	if res.delegationState != delegationStateDestination {
		res.dnssecActive = delRes.DSPresent || cfDNSSEC
	}

	// If destination provider API cannot be reached, surface that cleanly while
	// keeping the fresh delegation state populated above (D5).
	if toFailed {
		res.phase = store.DNSMovePlanned
		res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE
		res.detailProvider = toProvider
		return res, nil
	}

	// Determine expected live serving server addresses across both families.
	expected, err := p.expectedServingAddresses(ctx, domain, servers, fromRows, toRows)
	if err != nil {
		return res, err
	}
	res.expected, res.expectedRead = expected, true
	if len(expected) == 0 {
		res.phase = store.DNSMovePlanned
		res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_WAITING_FOR_SERVING_SERVER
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
			res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_MISSING
			res.detailRecordType = exp.typ
			res.detailAddress = exp.addr.String()
			res.detailProvider = toProvider
			return res, nil
		}
		if toRows[idx].State != store.CloudflarePublished {
			res.phase = store.DNSMovePlanned
			res.detailRecordType = exp.typ
			res.detailAddress = exp.addr.String()
			res.detailProvider = toProvider
			switch toRows[idx].State {
			case store.CloudflareWithdrawn, store.CloudflareWithdrawing:
				res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_HELD
			case store.CloudflareUnreadable:
				res.toUnreadable = true
				res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE
			default:
				res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_HELD
			}
			return res, nil
		}
	}

	// All destination receipts are live. Check nameservers & delegation state.
	if len(res.expectedNS) == 0 {
		res.phase = store.DNSMoveDualPublished
		res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_ASSIGNED_NAMESERVERS
		res.detailProvider = toProvider
		return res, nil
	}
	if res.delegationState != delegationStateDestination {
		res.phase = store.DNSMoveDualPublished
		res.detailCode = nameserverDNSSECStatus(existing, observation, delDetailCode, cfDNSSEC)
		if res.detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE {
			res.detailProvider = fromProvider
		}
		return res, nil
	}

	// Both parent referral and 2-of-3 public recursive resolvers agree on the
	// destination provider. Now directly query every assigned destination
	// nameserver (RD=0, AA=1) for every serving server and address family.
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
	lookupCtx, cancelLookups := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
	defer cancelLookups()
	for _, ns := range res.expectedNS {
		if len(wantA) > 0 {
			ans, aerr := p.Delegation.AuthoritativeLookup(lookupCtx, ns, domain, "A")
			if code, missing := p.checkAuthoritativeAnswer(ctx, ns, domain, "A", wantA, wantProxied, ans, aerr); code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
				res.phase = store.DNSMoveDelegated
				res.detailCode = code
				res.detailNameserver = ns
				res.detailRecordType = "A"
				res.detailAddress = missing
				return res, nil
			}
		}
		if len(wantAAAA) > 0 {
			ans, aerr := p.Delegation.AuthoritativeLookup(lookupCtx, ns, domain, "AAAA")
			if code, missing := p.checkAuthoritativeAnswer(ctx, ns, domain, "AAAA", wantAAAA, wantProxied, ans, aerr); code != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED {
				res.phase = store.DNSMoveDelegated
				res.detailCode = code
				res.detailNameserver = ns
				res.detailRecordType = "AAAA"
				res.detailAddress = missing
				return res, nil
			}
		}
	}

	// For proxied destinations, public authoritative lookups return proxy edge
	// IPs rather than origin server IPs: verify live origin records directly
	// through the destination provider's API before declaring verified (D21).
	if wantProxied && toTarget != nil {
		liveRecs, rerr := toTarget.dns.RecordsAt(ctx, toTarget.zone, domain)
		if rerr != nil {
			p.log().WarnContext(ctx, "cannot verify proxied destination records via API", slog.String("domain", domain), slog.String("provider", toProvider), slog.String("error", rerr.Error()))
			res.phase = store.DNSMoveDelegated
			res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE
			res.detailProvider = toProvider
			return res, nil
		}
		for _, exp := range expected {
			if slices.ContainsFunc(liveRecs, func(x dnsproviders.Record) bool {
				return x.Type == exp.typ && sameCanonicalValue(exp.typ, x.Content, exp.addr.String()) && x.Proxied
			}) {
				continue
			}
			res.phase = store.DNSMovePlanned
			res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PROXIED_RECORD_MISSING
			res.detailRecordType = exp.typ
			res.detailAddress = exp.addr.String()
			res.detailProvider = toProvider
			return res, nil
		}
	}

	// Leaving Cloudflare's proxy for DNS-only records cannot finish without a
	// live IPv4 record at the destination (for example while a fleet's only
	// IPv4 server is down and withdrawn) (ADR 0138, C6).
	effectiveFromWay := cmp.Or(fromWay, resourcev1.RouteWay(existing.FromWay))
	if effectiveFromWay == resourcev1.RouteWay_ROUTE_WAY_PROXY && toWay == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS {
		hasLiveIPv4 := len(wantA) > 0 && slices.ContainsFunc(toRows, func(w store.CloudflareRecord) bool {
			return w.Type == "A" && w.State == store.CloudflarePublished
		})
		if !hasLiveIPv4 {
			res.phase = store.DNSMoveDelegated
			res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_LIVE_IPV4
			res.detailProvider = toProvider
			return res, nil
		}
	}

	res.phase = store.DNSMoveVerified
	res.detailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED
	return res, nil
}

func (p *Publisher) checkAuthoritativeAnswer(ctx context.Context, ns, domain, qtype string, want []netip.Addr, proxied bool, ans dnsproviders.AuthoritativeAnswer, err error) (dockwellv1.DnsMoveDetailCode, string) {
	if err != nil {
		p.log().WarnContext(ctx, "authoritative nameserver lookup failed", slog.String("nameserver", ns), slog.String("domain", domain), slog.String("type", qtype), slog.String("error", err.Error()))
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_UNREACHABLE, ""
	}
	if ans.RCode != 0 {
		p.log().WarnContext(ctx, "authoritative nameserver returned DNS error", slog.String("nameserver", ns), slog.String("domain", domain), slog.String("type", qtype), slog.Int("rcode", ans.RCode))
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_DNS_ERROR, ""
	}
	if !ans.Authoritative {
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NOT_AUTHORITATIVE, ""
	}
	var parsed []netip.Addr
	for _, raw := range ans.Addresses {
		if a, perr := netip.ParseAddr(strings.TrimSpace(raw)); perr == nil {
			parsed = append(parsed, a.Unmap())
		}
	}
	if proxied {
		if len(parsed) == 0 {
			return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS, ""
		}
		return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, ""
	}
	got := make(map[netip.Addr]bool, len(parsed))
	for _, a := range parsed {
		got[a] = true
	}
	for _, w := range want {
		if !got[w.Unmap()] {
			return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS, w.String()
		}
	}
	return dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED, ""
}

func (p *Publisher) expectedServingAddresses(
	ctx context.Context,
	domain string,
	servers []string,
	fromRows, toRows []store.CloudflareRecord,
) ([]expectedAddr, error) {
	var out []expectedAddr
	var skipV4, skipV6 bool
	if entry, ownsV4, ownsV6, err := p.cloudEntryOwnsDNS(ctx, domain); err != nil {
		return nil, err
	} else if ownsV4 || ownsV6 {
		// If mid-move FallbackEntryDNS has already restored direct records and
		// deleted the entry receipts across both providers, verify the restored
		// direct addresses instead of the retiring entry address (E1/E7).
		fellBack := func(typ string) bool {
			hasEntry, hasPublishedDirect := false, false
			for _, rows := range [][]store.CloudflareRecord{fromRows, toRows} {
				for i := range rows {
					w := &rows[i]
					if w.Type != typ {
						continue
					}
					if isCloudEntryRecord(*w) {
						hasEntry = true
					} else if w.State == store.CloudflarePublished {
						hasPublishedDirect = true
					}
				}
			}
			return !hasEntry && hasPublishedDirect
		}
		// A Hetzner Cloud entry owns IPv4 (and IPv6 for a load balancer with
		// IPv6), while a floating IPv4 keeps direct server IPv6 records
		// (ADR 0138, section 8, part e).
		if ownsV4 && !fellBack("A") {
			if a, perr := netip.ParseAddr(strings.TrimSpace(entry.IPv4)); perr == nil {
				out = append(out, expectedAddr{typ: "A", addr: a.Unmap()})
				skipV4 = true
			}
		}
		if ownsV6 && !fellBack("AAAA") {
			if a, perr := netip.ParseAddr(strings.TrimSpace(entry.IPv6)); perr == nil {
				out = append(out, expectedAddr{typ: "AAAA", addr: a.Unmap()})
				skipV6 = true
			}
		}
		if skipV4 && skipV6 {
			return out, nil
		}
	}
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
			if (typ == "A" && skipV4) || (typ == "AAAA" && skipV6) || seenFamily[typ] {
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

func formatDetailSentence(domain, toProvider string, eval moveEval) string {
	toDisplay := cmp.Or(dnsprovider.DisplayName(eval.toKind), toProvider)
	switch eval.detailCode {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_WAITING_FOR_SERVING_SERVER:
		return "waiting for at least one ingress server to serve " + domain
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_NO_LIVE_IPV4:
		return fmt.Sprintf("no serving server has a live public IPv4 record at %s, so IPv4 visitors would get no answer once Cloudflare's proxy is removed", toDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_MISSING:
		return fmt.Sprintf("waiting for %s %s record (%s) at %s", domain, eval.detailRecordType, eval.detailAddress, toDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_RECORD_HELD:
		return fmt.Sprintf("%s %s record (%s) at %s is held until the server serves the domain", domain, eval.detailRecordType, eval.detailAddress, toDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DESTINATION_UNREADABLE:
		return fmt.Sprintf("cannot reach %s to verify %s's records", toDisplay, domain)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT:
		return fmt.Sprintf("public resolvers disagree on %s's nameservers while delegation updates", eval.toZone)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_MIXED:
		return eval.toZone + "'s nameservers mix old and new providers"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_MISMATCH:
		return fmt.Sprintf("the parent registry referral for %s does not match %s yet", eval.toZone, toDisplay)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_RETURNING:
		return fmt.Sprintf("the registrar points back to the current provider for %s while resolver caches expire", eval.toZone)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PARENT_DELEGATION_UNAVAILABLE:
		return "could not read the parent registry referral for " + eval.toZone
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_REPLY:
		return fmt.Sprintf("no answer from public DNS resolvers for %s on port 53", eval.toZone)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SERVFAIL:
		return fmt.Sprintf("public DNS resolvers returned SERVFAIL for %s (check DNSSEC)", eval.toZone)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NXDOMAIN:
		return "public DNS resolvers returned NXDOMAIN for " + eval.toZone
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_NO_NS:
		return "public DNS resolvers found no NS records for " + eval.toZone
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_DISABLED:
		return "public DNS delegation checks are unavailable on this control plane"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE:
		return "DNSSEC is active for " + eval.toZone + ". Remove its DS record at the registrar before changing nameservers"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED:
		return "could not check DS records at the parent of " + eval.toZone
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_SWITCH_WAIT, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT:
		return "cached DS records for " + eval.toZone + " must expire before the nameservers change"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE:
		return "turn off DNSSEC for " + eval.fromZone + " before changing nameservers"
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_UNREACHABLE:
		return fmt.Sprintf("%s could not be queried for %s %s", eval.detailNameserver, domain, eval.detailRecordType)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_DNS_ERROR:
		return fmt.Sprintf("%s answered with a DNS error for %s %s", eval.detailNameserver, domain, eval.detailRecordType)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NOT_AUTHORITATIVE:
		return fmt.Sprintf("%s did not answer authoritatively for %s %s", eval.detailNameserver, domain, eval.detailRecordType)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS:
		return fmt.Sprintf("%s returned no %s records for %s yet", eval.detailNameserver, eval.detailRecordType, domain)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS:
		return fmt.Sprintf("%s does not answer with %s %s for %s yet", eval.detailNameserver, eval.detailRecordType, eval.detailAddress, domain)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_PROXIED_RECORD_MISSING:
		return fmt.Sprintf("missing proxied %s record (%s) for %s at %s", eval.detailRecordType, eval.detailAddress, domain, toDisplay)
	default:
		if eval.detailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_UNSPECIFIED && len(eval.expectedNS) > 0 {
			return fmt.Sprintf("public DNS delegation for %s does not point at %s (%s)", eval.toZone, toDisplay, strings.Join(eval.expectedNS, ", "))
		}
		return fmt.Sprintf("%s is not verified at %s yet", domain, toDisplay)
	}
}

// verifyMoveReady verifies right before planning or applying Finish that the
// move is verified (live parent+recursive delegation agrees on destination +
// live destination receipts cover every serving server + every assigned
// destination nameserver answers authoritatively + for non-release finishes,
// the quiet period after the last source evidence has elapsed).
func (p *Publisher) verifyMoveReady(
	ctx context.Context,
	domain string,
	servers []string,
	fromProvider string,
	toProvider string,
	fromWay resourcev1.RouteWay,
	toWay resourcev1.RouteWay,
	written []store.CloudflareRecord,
	serving map[string]*resourcev1.DnsProvider,
	releaseWithoutDelete bool,
) error {
	domain = strings.ToLower(strings.TrimSpace(domain))
	var existing store.DNSProviderMove
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		existing, err = tx.DNSProviderMoveOf(ctx, domain)
		return err
	}); err != nil {
		return err
	}
	eval, err := p.evaluateMoveState(ctx, domain, servers, fromProvider, toProvider, fromWay, toWay, written, serving, existing)
	if err != nil {
		return err
	}
	row, err := p.saveMoveObservation(ctx, existing, eval.moveDelegation)
	if err != nil {
		return err
	}
	problem := revision.DNSMoveProblem{
		Code: eval.detailCode, Domain: domain, Zone: eval.toZone,
		From: cmp.Or(dnsprovider.DisplayName(eval.fromKind), fromProvider), To: cmp.Or(dnsprovider.DisplayName(eval.toKind), toProvider),
		Nameserver: eval.detailNameserver, RecordType: eval.detailRecordType, Address: eval.detailAddress,
	}
	if eval.phase != store.DNSMoveVerified {
		return &revision.DNSMoveRefusal{Problem: problem, Message: fmt.Sprintf("can't finish moving %s to %s yet: %s. An install admin can choose Release DNS management in Traffic path", domain, problem.To, formatDetailSentence(domain, toProvider, eval))}
	}
	if releaseWithoutDelete {
		// Releasing deletes nothing at the old provider, so cached resolvers
		// continue getting answers while finishing immediately once verified (D1).
		return nil
	}
	quiet := finishQuiet(row)
	now := p.now()
	until := now.Add(quiet)
	if anchor := finishClock(row); anchor != nil {
		until = anchor.Add(quiet)
	}
	if now.Before(until) {
		rem := until.Sub(now).Round(time.Minute)
		if rem < time.Minute {
			rem = time.Minute
		}
		problem.Code, problem.ReadyAt = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_QUIET_WAIT, &until
		return &revision.DNSMoveRefusal{Problem: problem, Message: fmt.Sprintf("can't finish moving %s to %s yet: waiting until %s (%s left) so cached resolvers expire the old delegation before old records are removed",
			domain, problem.To, until.UTC().Format(time.RFC3339), rem)}
	}
	return nil
}

// EvaluateMove reads the current fleet route and receipts for domain, runs a
// fresh delegation and authoritative-nameserver evaluation (singleflight per
// domain), and persists the updated move state into dns_provider_moves.
func (p *Publisher) EvaluateMove(ctx context.Context, domain string) (*store.DNSProviderMove, error) {
	return p.evaluateMoveSingleflight(ctx, domain, time.Now())
}

// evaluateMoveSingleflight shares one probe per domain. An explicit request
// waits for any older probe to finish, then takes a probe started since the
// request. The watcher passes a zero time so it can join any probe.
func (p *Publisher) evaluateMoveSingleflight(ctx context.Context, domain string, requestedAt time.Time) (*store.DNSProviderMove, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.moveFlightMu.Lock()
		call := p.moveFlight[domain]
		if call == nil {
			if p.moveFlight == nil {
				p.moveFlight = map[string]*moveCall{}
			}
			call = &moveCall{done: make(chan struct{}), began: time.Now()}
			p.moveFlight[domain] = call
			p.moveFlightMu.Unlock()

			call.row, call.err = p.evaluateAndSaveMove(ctx, domain)

			p.moveFlightMu.Lock()
			delete(p.moveFlight, domain)
			close(call.done)
			p.moveFlightMu.Unlock()
		} else {
			p.moveFlightMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-call.done:
				if call.began.Before(requestedAt) {
					// Only the flight already underway when the request arrived
					// can be older. Any flight started after it finishes is fresh.
					continue
				}
			}
		}
		if call.row == nil {
			return nil, call.err
		}
		cp := *call.row
		return &cp, call.err
	}
}

func (p *Publisher) evaluateAndSaveMove(ctx context.Context, domain string) (*store.DNSProviderMove, error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	mc, err := p.loadMoveContext(ctx, domain)
	if err != nil {
		return nil, err
	}
	pub := mc.route.GetPublish()
	mv := pub.GetMove()
	cleanup := moveCleanupPhase(mc.existing, pub)
	if cleanup != "" && hasMoveCleanup(mc.existing, cleanup, mc.written, mc.kept) {
		mv = &resourcev1.RouteDnsMove{Provider: mc.existing.ToProvider, Way: resourcev1.RouteWay(mc.existing.ToWay)}
	} else {
		cleanup = ""
	}
	if mc.hasExisting && store.IsActiveDNSMovePhase(mc.existing.Phase) &&
		pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
		// Release DNS management committed the route but not yet its receipts:
		// the move waits on that release, for its stall alert (ADR 0138, section 8).
		row, err := p.saveReleaseWait(ctx, domain, mc)
		if err != nil {
			return nil, err
		}
		if store.IsActiveDNSMovePhase(row.Phase) {
			row.Phase = store.DNSMoveReleasing
		}
		return &row, nil
	}
	if mc.route == nil || mv == nil {
		// Reconcile any stale active move row if the route was deleted or
		// already switched without a move.
		if mc.hasExisting && store.IsActiveDNSMovePhase(mc.existing.Phase) {
			now := p.now()
			terminal := store.DNSMoveCancelled
			if mc.route != nil && pub != nil && pub.GetProvider() == mc.existing.ToProvider {
				terminal = store.DNSMoveFinished
			}
			var saved store.DNSProviderMove
			if err := p.DB.Update(ctx, func(tx *store.Tx) error {
				cur, err := tx.DNSProviderMoveOf(ctx, domain)
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				if !store.IsActiveDNSMovePhase(cur.Phase) || cur.RouteID != mc.existing.RouteID || cur.StartChangeID != mc.existing.StartChangeID {
					saved = cur
					return nil
				}
				if mc.routeRev > 0 {
					current, err := tx.GetResourceByID(ctx, mc.routeID)
					if err != nil {
						return err
					}
					if current.Revision != mc.routeRev {
						saved = cur
						return nil
					}
				}
				cur.Phase = terminal
				if pub != nil {
					cur.Phase, err = p.reconcileMoveCleanup(ctx, tx, cur, terminal)
					if err != nil {
						return err
					}
					if store.IsActiveDNSMovePhase(cur.Phase) {
						saved = cur
						return tx.PutDNSProviderMove(ctx, cur)
					}
				}
				cur.Detail = ""
				cur.DetailCode = ""
				cur.UpdatedAt = now
				saved = cur
				if err := tx.PutDNSProviderMove(ctx, cur); err != nil {
					return err
				}
				return reconcileBatchPhase(ctx, tx, cur.BatchID, cur.EndChangeID, terminalBatchPhase(cur.Phase), now)
			}); err != nil {
				return nil, err
			}
			return &saved, nil
		}
		if mc.hasExisting {
			return &mc.existing, nil
		}
		return nil, nil
	}

	fromProvider := pub.GetProvider()
	if cleanup != "" {
		fromProvider = mc.existing.FromProvider
	}
	fromWay := pub.GetWay()
	if cleanup != "" && mc.existing.FromWay != 0 {
		fromWay = resourcev1.RouteWay(mc.existing.FromWay)
	}
	// Resolve each authoritative nameserver host once across delegation,
	// destination verification, and coverage checks (N7).
	ctx = dnsproviders.WithNameserverCache(ctx)
	eval, err := p.evaluateMoveState(ctx, domain, mc.servers, fromProvider, mv.GetProvider(), fromWay, mv.GetWay(), mc.written, nil, mc.existing)
	if err != nil {
		// Unexpected non-provider error (e.g. server lookup failure): log raw
		// error and leave stored move row untouched.
		p.log().WarnContext(ctx, "move evaluation failed", slog.String("domain", domain), slog.String("error", err.Error()))
		if mc.hasExisting {
			return &mc.existing, nil
		}
		return nil, err
	}

	gaps, gapsKnown := p.moveGaps(ctx, domain, &eval, &mc, fromProvider, mv.GetProvider(), fromWay, mv.GetWay())
	now := p.now()
	var saved store.DNSProviderMove
	wrote := false
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		// Re-check current route revision and move row inside the transaction
		// so a probe that ran concurrently with Finish/Cancel never overwrites
		// a terminal phase (D15).
		if mc.routeRev > 0 {
			curRes, rerr := tx.GetResourceByID(ctx, mc.routeID)
			if errors.Is(rerr, store.ErrNotFound) {
				return nil
			}
			if rerr != nil {
				return rerr
			}
			if curRes.Revision != mc.routeRev {
				curMove, merr := tx.DNSProviderMoveOf(ctx, domain)
				if merr == nil {
					saved = curMove
					return nil
				}
				if errors.Is(merr, store.ErrNotFound) {
					return nil
				}
				return merr
			}
		}
		cur, cerr := tx.DNSProviderMoveOf(ctx, domain)
		if cerr == nil {
			if mc.hasExisting && (cur.StartChangeID != mc.existing.StartChangeID || cur.DelegationState != mc.existing.DelegationState || !sameMoveTime(cur.DelegationObservedAt, mc.existing.DelegationObservedAt)) {
				saved = cur
				return nil
			}
			if !store.IsActiveDNSMovePhase(cur.Phase) && mc.hasExisting && cur.EndChangeID != "" && cur.EndChangeID != mc.existing.EndChangeID {
				saved = cur
				return nil
			}
			if !store.IsActiveDNSMovePhase(cur.Phase) && cur.UpdatedAt.After(mc.loadedAt) {
				saved = cur
				return nil
			}
		} else if !errors.Is(cerr, store.ErrNotFound) {
			return cerr
		}

		row := cur
		if errors.Is(cerr, store.ErrNotFound) || row.ToProvider != mv.GetProvider() || row.FromProvider != fromProvider || !store.IsActiveDNSMovePhase(row.Phase) {
			row = store.DNSProviderMove{
				Domain:       domain,
				RouteID:      mc.routeID,
				FromProvider: fromProvider,
				ToProvider:   mv.GetProvider(),
				ToWay:        int32(mv.GetWay()),
				BatchID:      mv.GetBatchId(),
				StartedAt:    now,
			}
		} else if mv.GetBatchId() != "" && row.BatchID == "" {
			row.BatchID = mv.GetBatchId()
		}
		row.RouteID = mc.routeID
		row.Phase = eval.phase
		if cleanup != "" {
			row.Phase = cleanup
		}
		row.FromProvider = fromProvider
		if eval.fromKind != "" {
			row.FromProviderKind = eval.fromKind
		}
		if eval.fromZoneID != "" {
			row.FromZoneID = eval.fromZoneID
		}
		if eval.fromZone != "" {
			row.FromZone = eval.fromZone
		}
		if len(eval.fromNS) > 0 {
			row.FromNameservers = eval.fromNS
		}
		row.ToProvider = mv.GetProvider()
		if eval.toKind != "" {
			row.ToProviderKind = eval.toKind
		}
		if eval.toZoneID != "" {
			row.ToZoneID = eval.toZoneID
		}
		if eval.toZone != "" {
			row.ToZone = eval.toZone
		}
		row.ToWay = int32(mv.GetWay())
		if len(eval.expectedNS) > 0 {
			row.ExpectedNameservers = eval.expectedNS
		}
		saveDelegation(&row, eval.moveDelegation)
		row.FromUnreadable = eval.fromUnreadable
		row.ToUnreadable = eval.toUnreadable
		row.DNSSECActive = eval.dnssecActive
		row.Detail = ""
		row.DetailCode = DetailCodeToString(eval.detailCode)
		if cleanup != "" && eval.delegationDetail != 0 {
			row.DetailCode = DetailCodeToString(eval.delegationDetail)
		} else if cleanup == store.DNSMoveCancelling && !eval.toUnreadable {
			row.DetailCode = ""
		}
		row.DetailNameserver = eval.detailNameserver
		row.DetailRecordType = eval.detailRecordType
		row.DetailAddress = eval.detailAddress
		row.DetailProvider = eval.detailProvider

		row.CheckedAt = &now
		row.UpdatedAt = now
		if gapsKnown {
			row.Gaps = gaps
		}
		waitNext(&row, p.moveViewFromRow(now, row), now)
		saved = row
		wrote = true
		if err := tx.PutDNSProviderMove(ctx, row); err != nil {
			return err
		}
		if row.BatchID != "" {
			if err := upsertBatchRow(ctx, tx, row.BatchID, row.StartChangeID, cmp.Or(row.FromZone, row.ToZone), row.FromProvider, row.FromProviderKind, row.FromZoneID, row.ToProvider, row.ToProviderKind, row.ToZoneID, row.ToZone, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if !wrote && saved.Domain == "" {
		return nil, nil
	}
	if wrote && p.OnRenewalChange != nil {
		wasHandedOff := mc.hasExisting && moveUsesDestinationRenewal(mc.existing)
		nowHandedOff := moveUsesDestinationRenewal(saved)
		if wasHandedOff != nowHandedOff {
			p.OnRenewalChange(domain)
			if saved.BatchID != "" {
				if zone := cmp.Or(saved.FromZone, saved.ToZone); zone != "" {
					p.OnRenewalChange(zone)
				}
			}
		}
	}
	return &saved, nil
}

// moveUsesDestinationRenewal reports whether row's last saved state points
// single-domain DNS-01 renewals at the destination provider (ADR 0138, part d1).
// Both directions follow one rule (D3, D4): switch only when parent and
// resolvers agree on a side, and keep ConfirmedState while unsettled or unreadable.
func moveUsesDestinationRenewal(row store.DNSProviderMove) bool {
	if !store.IsActiveDNSMovePhase(row.Phase) || row.Phase == store.DNSMoveCancelling || row.Phase == store.DNSMoveReleasing {
		return false
	}
	if row.Phase == store.DNSMoveFinishing {
		return true
	}
	switch row.DelegationState {
	case delegationStateDestination:
		return true
	case delegationStateSource:
		return false
	default:
		return row.ConfirmedState == delegationStateDestination
	}
}

func sameMoveTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// MoveStatus returns the active DNS provider move view for domain (or nil if no
// move is active). Normal TrafficPath polls (force=false) never run live DNS
// work synchronously: they return the last saved row and wake the background
// watcher when older than 30 s. Admin-triggered forced checks (force=true) run
// via per-domain singleflight, throttled to once per 10 s server-side (D13).
func (p *Publisher) MoveStatus(ctx context.Context, domain string, refresh, force bool) (*MoveView, error) {
	var requestedAt time.Time
	if force {
		requestedAt = time.Now()
	}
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
	if !found && !refresh && !force {
		return nil, nil
	}
	if found && !store.IsActiveDNSMovePhase(row.Phase) && !refresh && !force {
		return nil, nil
	}

	// If no active row was saved yet, check the route spec (store-only, zero
	// network calls) to see if a move is active.
	var fallbackRow *store.DNSProviderMove
	if !found || !store.IsActiveDNSMovePhase(row.Phase) {
		mc, err := p.loadMoveContext(ctx, domain)
		if err != nil || mc.route.GetPublish().GetMove() == nil {
			return nil, err
		}
		pub := mc.route.GetPublish()
		mv := pub.GetMove()
		fallbackRow = &store.DNSProviderMove{
			Domain:           domain,
			RouteID:          mc.routeID,
			Phase:            store.DNSMovePlanned,
			FromProvider:     pub.GetProvider(),
			FromProviderKind: p.providerKindOf(ctx, pub.GetProvider()),
			ToProvider:       mv.GetProvider(),
			ToProviderKind:   p.providerKindOf(ctx, mv.GetProvider()),
			ToWay:            int32(mv.GetWay()),
			BatchID:          mv.GetBatchId(),
		}
	}

	now := p.now()
	if force {
		// When domain belongs to an active zone batch, one Check again refreshes
		// every active member of the batch in parallel (ADR 0138, section 8, part c).
		batchID := row.BatchID
		if batchID == "" && fallbackRow != nil {
			batchID = fallbackRow.BatchID
		}
		if batchID != "" {
			if err := p.evaluateBatchSingleflight(ctx, batchID, requestedAt); err != nil {
				return nil, err
			}
			var refreshed store.DNSProviderMove
			var ok bool
			if err := p.DB.View(ctx, func(tx *store.Tx) error {
				m, err := tx.DNSProviderMoveOf(ctx, domain)
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				refreshed, ok = m, true
				return nil
			}); err != nil {
				return nil, err
			}
			if !ok || !store.IsActiveDNSMovePhase(refreshed.Phase) {
				return nil, nil
			}
			return p.moveViewFromRow(p.now(), refreshed), nil
		}

		p.moveFlightMu.Lock()
		lastForce := p.moveForceAt[domain]
		throttled := !lastForce.IsZero() && now.Sub(lastForce) < moveForceThrottle
		if !throttled {
			if p.moveForceAt == nil {
				p.moveForceAt = map[string]time.Time{}
			}
			p.moveForceAt[domain] = now
		}
		p.moveFlightMu.Unlock()

		if !throttled {
			evaluated, err := p.evaluateMoveSingleflight(ctx, domain, requestedAt)
			if err != nil {
				return nil, err
			}
			if evaluated == nil || !store.IsActiveDNSMovePhase(evaluated.Phase) {
				return nil, nil
			}
			return p.moveViewFromRow(p.now(), *evaluated), nil
		}
	} else if refresh {
		if fallbackRow != nil || row.CheckedAt == nil || now.Sub(*row.CheckedAt) >= moveRefreshFloor {
			p.wakeMoves(false)
		}
	}

	if found && store.IsActiveDNSMovePhase(row.Phase) {
		mc, err := p.loadMoveContext(ctx, domain)
		if err != nil {
			return nil, err
		}
		if mc.route.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			row.Phase = store.DNSMoveReleasing
			return p.moveViewFromRow(now, row), nil
		}
		if phase := moveCleanupPhase(row, mc.route.GetPublish()); phase != "" {
			if !hasMoveCleanup(row, phase, mc.written, mc.kept) {
				return nil, nil
			}
			row.Phase = phase
		}
		return p.moveViewFromRow(now, row), nil
	}
	if fallbackRow != nil {
		return p.moveViewFromRow(now, *fallbackRow), nil
	}
	return nil, nil
}

type moveContext struct {
	routeID     string
	routeRev    int
	route       *resourcev1.Route
	servers     []string
	written     []store.CloudflareRecord
	kept        []store.CloudflareRecord
	existing    store.DNSProviderMove
	hasExisting bool
	loadedAt    time.Time
}

// The saved route identifies the direction of cleanup after its Move was cleared.
func moveCleanupPhase(move store.DNSProviderMove, pub *resourcev1.RoutePublish) string {
	if pub == nil || pub.GetMove() != nil || !store.IsActiveDNSMovePhase(move.Phase) {
		return ""
	}
	switch pub.GetProvider() {
	case move.FromProvider:
		return store.DNSMoveCancelling
	case move.ToProvider:
		return store.DNSMoveFinishing
	}
	return ""
}

func hasMoveCleanup(move store.DNSProviderMove, phase string, rows, kept []store.CloudflareRecord) bool {
	provider := move.ToProvider
	if phase == store.DNSMoveFinishing {
		provider = move.FromProvider
	}
	return slices.ContainsFunc(rows, func(row store.CloudflareRecord) bool {
		return strings.EqualFold(row.Name, move.Domain) && (row.Provider == provider ||
			(phase == store.DNSMoveFinishing && row.Provider == move.ToProvider && row.TakenOnAt != nil))
	}) || slices.ContainsFunc(kept, func(row store.CloudflareRecord) bool {
		return strings.EqualFold(row.Name, move.Domain) && row.Provider == provider
	})
}

func (p *Publisher) reconcileMoveCleanup(ctx context.Context, tx *store.Tx, move store.DNSProviderMove, terminal string) (string, error) {
	phase := store.DNSMoveCancelling
	if terminal == store.DNSMoveFinished {
		phase = store.DNSMoveFinishing
	}
	rows, err := tx.CloudflareRecordsOf(ctx, move.RouteID)
	if err != nil {
		return "", err
	}
	kept, err := tx.CloudflarePendingOf(ctx, move.RouteID)
	if err != nil {
		return "", err
	}
	if hasMoveCleanup(move, phase, rows, kept) {
		return phase, nil
	}
	return terminal, nil
}

// Recreate the source and destination scopes for a reviewed cleanup retry.
// Ordinary edits cannot implicitly take on the remaining cleanup.
func (p *Publisher) prepareMoveRetries(ctx context.Context, routes []revision.PublishRoute) ([]revision.PublishRoute, error) {
	for i := range routes {
		r := &routes[i]
		before, after := r.Before.GetPublish(), r.After.GetPublish()
		if after.GetReleaseDnsMove() || before == nil {
			continue
		}
		if before.GetMove() != nil {
			if r.After != nil && (after == nil || after.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT) {
				return nil, errors.New("open Traffic path and choose Release DNS management before changing how the domain is published")
			}
			continue
		}
		var move store.DNSProviderMove
		var phase string
		var remains bool
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			move, err = tx.DNSProviderMoveOf(ctx, r.Before.GetDomain())
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil || move.RouteID != r.ID {
				return err
			}
			if before.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT && store.IsActiveDNSMovePhase(move.Phase) {
				return &revision.DNSMoveRefusal{
					Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_RELEASING, Domain: move.Domain},
					Message: "DNS management for " + move.Domain + " is still being released. Retry Release DNS management in Traffic path before editing the domain",
				}
			}
			phase = moveCleanupPhase(move, before)
			if phase == "" {
				return nil
			}
			rows, err := tx.CloudflareRecordsOf(ctx, r.ID)
			if err != nil {
				return err
			}
			kept, err := tx.CloudflarePendingOf(ctx, r.ID)
			if err != nil {
				return err
			}
			remains = hasMoveCleanup(move, phase, rows, kept)
			return nil
		}); err != nil {
			return nil, err
		}
		retry := after.GetFinishDnsMove() || after.GetCancelDnsMove()
		if !remains {
			if !retry || r.ResumingDNSMove {
				continue
			}
			return nil, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: r.Before.GetDomain()},
				Message: "the DNS records have already been cleaned up. Open Traffic path to check the move",
			}
		}
		dropServers := proto.Equal(r.Before, r.After) && len(r.Servers) != 0 &&
			len(r.Servers) < len(r.PreviousServers) && !slices.ContainsFunc(r.Servers, func(id string) bool {
			return !slices.Contains(r.PreviousServers, id)
		})
		if r.After == nil || dropServers {
			r.Before = withSavedMove(r.Before, move)
			r.MoveRestorePeers = move.RestorePeers
			if dropServers {
				r.After = withSavedMove(r.After, move)
			}
			continue
		}
		cancel := phase == store.DNSMoveCancelling
		code, records, action := dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_FINISHING, "old", "Finish move"
		matches := after.GetFinishDnsMove() && !after.GetCancelDnsMove() && !after.GetReleaseMove()
		if cancel {
			code, records, action = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCELLING, "new", "Cancel move"
			matches = after.GetCancelDnsMove() && !after.GetFinishDnsMove() && !after.GetReleasePrevious()
		}
		if matches {
			plain := proto.CloneOf(r.After)
			plain.Publish.FinishDnsMove, plain.Publish.CancelDnsMove = false, false
			plain.Publish.ReleasePrevious, plain.Publish.ReleaseMove = false, false
			matches = proto.Equal(r.Before, plain)
		}
		if !matches {
			return nil, &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{Code: code, Domain: move.Domain, Cancel: cancel},
				Message: fmt.Sprintf("%s DNS records remain for %s. Open Traffic path and choose %s before editing the domain, or ask an install admin to release DNS management", records, move.Domain, action),
			}
		}
		r.Before = withSavedMove(r.Before, move)
		r.MoveRestorePeers = move.RestorePeers
	}
	return routes, nil
}

func (p *Publisher) planReleaseDNSMove(ctx context.Context, changeID string, r revision.PublishRoute) ([]resource.Step, error) {
	domain := strings.ToLower(r.After.GetDomain())
	if r.Before == nil {
		return nil, errors.New("release DNS management only for an existing domain")
	}
	want := proto.CloneOf(r.Before)
	pub := r.After.GetPublish()
	want.Publish = &resourcev1.RoutePublish{
		Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true,
		CertificateDnsProvider: pub.GetCertificateDnsProvider(), CertificateDnsZoneId: pub.GetCertificateDnsZoneId(),
	}
	if !proto.Equal(want, r.After) {
		return nil, errors.New("release DNS management in a separate reviewed change")
	}
	// A single-server domain whose effective certificate proof is DNS (whether
	// set explicitly or resolved automatically by autoProof) depends on its
	// managed DNS provider to renew, so releasing DNS management would break
	// renewal silently (ADR 0138, B4).
	if r.After.GetFleet() == nil && r.After.GetTls() != ingress.TLSOff && r.After.GetCustomCert() == nil &&
		!r.ResumingDNSMove && r.Before.GetPublish().GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT {
		var autos map[string]string
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			autos, err = revision.Proofs(ctx, tx)
			return err
		}); err != nil {
			return nil, err
		}
		if cmp.Or(r.After.GetProof(), autos[r.Ref.Scope+"/"+r.Ref.Name]) == route.ProofDNS {
			return nil, fmt.Errorf("%s proves its certificate through its DNS provider, so releasing DNS management would stop it renewing. Finish or cancel the move instead, or set its proof to HTTP first", r.After.GetDomain())
		}
	}
	move, err := p.readReleaseMove(ctx, domain)
	if err != nil {
		return nil, err
	}
	if r.ResumingDNSMove && move.RouteID == r.ID && move.EndChangeID == changeID && !store.IsActiveDNSMovePhase(move.Phase) {
		return nil, nil
	}
	if r.Before.GetPublish().GetMove() != nil && !store.IsActiveDNSMovePhase(move.Phase) {
		// Start committed but stopped before its first provider step. Wait for
		// the release revision's transaction before materializing its move row.
		move = unrecordedReleaseMove(domain, changeID, r, p)
	}
	if move.RouteID != r.ID || !store.IsActiveDNSMovePhase(move.Phase) {
		return nil, &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED, Domain: domain},
			Message: "there is no active DNS move to release. Open Traffic path to see its current state",
		}
	}
	ps, err := p.releaseStep(ctx, r, move)
	if err != nil {
		return nil, err
	}
	return []resource.Step{step(r, resource.ActionNone, ps, resource.Access{Kind: resource.AccessDNSHandOver, Path: domain})}, nil
}

func takeoverIDs(takes []*resourcev1.TakeOver) []string {
	ids := make([]string, 0, len(takes))
	for _, take := range takes {
		ids = append(ids, take.GetRecordId())
	}
	return ids
}

func withSavedMove(rt *resourcev1.Route, move store.DNSProviderMove) *resourcev1.Route {
	out := proto.CloneOf(rt)
	out.Publish.Provider = move.FromProvider
	out.Publish.Way = resourcev1.RouteWay(move.FromWay)
	out.Publish.TakesOver = nil
	for _, id := range move.FromTakeovers {
		out.Publish.TakesOver = append(out.Publish.TakesOver, &resourcev1.TakeOver{RecordId: id})
	}
	out.Publish.Move = &resourcev1.RouteDnsMove{Provider: move.ToProvider, Way: resourcev1.RouteWay(move.ToWay), BatchId: move.BatchID}
	for _, id := range move.ToTakeovers {
		out.Publish.Move.TakesOver = append(out.Publish.Move.TakesOver, &resourcev1.TakeOver{RecordId: id})
	}
	return out
}

func (p *Publisher) loadMoveContext(ctx context.Context, domain string) (moveContext, error) {
	mc := moveContext{loadedAt: p.now()}
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		m, merr := tx.DNSProviderMoveOf(ctx, domain)
		if merr == nil {
			mc.existing, mc.hasExisting = m, true
		} else if !errors.Is(merr, store.ErrNotFound) {
			return merr
		}
		if mc.hasExisting && mc.existing.RouteID != "" && p.RouteByID != nil {
			rt, err := p.RouteByID(ctx, tx, mc.existing.RouteID)
			if err != nil {
				return err
			}
			if rt != nil && strings.EqualFold(rt.GetDomain(), domain) && rt.GetPublish() != nil {
				mc.routeID, mc.route = mc.existing.RouteID, rt
			}
		}
		if mc.route == nil && p.Routes != nil {
			routes, err := p.Routes(ctx, tx)
			if err != nil {
				return err
			}
			// A domain's move is its published route's: the fleet route, or the
			// route at / of a domain served from one server (part b). A route
			// with a move wins, then one that's published.
			rank := func(spec *resourcev1.Route) int {
				switch {
				case spec.GetPublish().GetMove() != nil:
					return 2
				case spec.GetPublish() != nil:
					return 1
				}
				return 0
			}
			for id, spec := range routes {
				if spec == nil || !strings.EqualFold(spec.GetDomain(), domain) {
					continue
				}
				if mc.route == nil || rank(spec) > rank(mc.route) || rank(spec) == rank(mc.route) && id < mc.routeID {
					mc.routeID, mc.route = id, spec
				}
			}
		}
		if mc.routeID == "" && mc.hasExisting {
			mc.routeID = mc.existing.RouteID
		}
		if mc.routeID != "" {
			res, err := tx.GetResourceByID(ctx, mc.routeID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			mc.routeRev = res.Revision
			if res.Spec != nil {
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
			mc.kept, err = tx.CloudflarePendingOf(ctx, mc.routeID)
			return err
		}
		return nil
	})
	return mc, err
}

// upsertMoveStart persists the initial dns_provider_moves row as soon as the
// first destination step of a Start move runs (or on Committed), so a crash
// mid-apply still guards both provider connections and preserves source and
// destination nameservers without running live DNS probes (D2, D16).
func (p *Publisher) upsertMoveStart(ctx context.Context, changeID string, rt revision.PublishRoute, dst *target) error {
	pub := rt.After.GetPublish()
	mv := pub.GetMove()
	if pub == nil || mv == nil {
		return nil
	}
	domain := strings.ToLower(strings.TrimSpace(rt.After.GetDomain()))
	now := p.now()
	fromTakeovers, toTakeovers := takeoverIDs(pub.GetTakesOver()), takeoverIDs(mv.GetTakesOver())

	var fromKind, fromZoneID, fromZone string
	var fromNS []string
	// Committed may need to create a row for a Start with no provider steps.
	// Only the publishing steps resolve targets here, when they already have
	// one. The watcher fills missing metadata after the commit.
	if dst != nil {
		if src, err := p.target(ctx, pub.GetProvider(), domain); err == nil {
			fromKind = src.providerKind
			fromZoneID = src.zone.ID
			fromZone = src.zone.Name
			fromNS = dnsproviders.NormalizeNameservers(src.zone.Nameservers)
		}
	}
	if fromKind == "" {
		fromKind = p.providerKindOf(ctx, pub.GetProvider())
	}

	var toKind, toZoneID, toZone string
	var expectedNS []string
	if dst != nil {
		toKind = dst.providerKind
		toZoneID = dst.zone.ID
		toZone = dst.zone.Name
		expectedNS = dnsproviders.NormalizeNameservers(dst.zone.Nameservers)
	} else {
		toKind = p.providerKindOf(ctx, mv.GetProvider())
	}

	batchID := mv.GetBatchId()
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		cur, err := tx.DNSProviderMoveOf(ctx, domain)
		if err == nil && store.IsActiveDNSMovePhase(cur.Phase) && cur.ToProvider == mv.GetProvider() && cur.FromProvider == pub.GetProvider() {
			changed := cur.FromWay != int32(pub.GetWay()) || cur.ToWay != int32(mv.GetWay()) || !slices.Equal(cur.FromTakeovers, fromTakeovers) || !slices.Equal(cur.ToTakeovers, toTakeovers)
			cur.FromWay, cur.ToWay = int32(pub.GetWay()), int32(mv.GetWay())
			cur.FromTakeovers, cur.ToTakeovers = fromTakeovers, toTakeovers
			oldBatchID := ""
			if cur.BatchID != batchID {
				oldBatchID = cur.BatchID
				cur.BatchID = batchID
				changed = true
			}
			if len(cur.FromNameservers) == 0 && len(fromNS) > 0 {
				cur.FromNameservers = fromNS
				changed = true
			}
			if cur.FromZone == "" && fromZone != "" {
				cur.FromZone = fromZone
				cur.FromZoneID = fromZoneID
				changed = true
			}
			if len(cur.ExpectedNameservers) == 0 && len(expectedNS) > 0 {
				cur.ExpectedNameservers = expectedNS
				changed = true
			}
			if cur.ToZone == "" && toZone != "" {
				cur.ToZone = toZone
				cur.ToZoneID = toZoneID
				changed = true
			}
			if changed {
				cur.UpdatedAt = now
				if err := tx.PutDNSProviderMove(ctx, cur); err != nil {
					return err
				}
			}
			if oldBatchID != "" && oldBatchID != cur.BatchID {
				if err := reconcileBatchPhase(ctx, tx, oldBatchID, changeID, store.DNSMoveBatchCancelled, now); err != nil {
					return err
				}
			}
			if cur.BatchID != "" {
				return upsertBatchRow(ctx, tx, cur.BatchID, changeID, cmp.Or(cur.FromZone, cur.ToZone), cur.FromProvider, cur.FromProviderKind, cur.FromZoneID, cur.ToProvider, cur.ToProviderKind, cur.ToZoneID, cur.ToZone, now)
			}
			return nil
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if fromZoneID == "" {
			if recs, rerr := tx.CloudflareRecordsOf(ctx, rt.ID); rerr == nil {
				for i := range recs {
					if recs[i].Provider == pub.GetProvider() {
						fromKind = recordKindOf(recs[i])
						fromZoneID = recs[i].ZoneID
						fromZone = recs[i].Zone
						break
					}
				}
			}
		}
		if err := tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
			Domain:              domain,
			RouteID:             rt.ID,
			Phase:               store.DNSMovePlanned,
			FromProvider:        pub.GetProvider(),
			FromWay:             int32(pub.GetWay()),
			FromTakeovers:       fromTakeovers,
			ToTakeovers:         toTakeovers,
			FromProviderKind:    fromKind,
			FromZoneID:          fromZoneID,
			FromZone:            fromZone,
			FromNameservers:     fromNS,
			ToProvider:          mv.GetProvider(),
			ToProviderKind:      toKind,
			ToZoneID:            toZoneID,
			ToZone:              toZone,
			ToWay:               int32(mv.GetWay()),
			ExpectedNameservers: expectedNS,
			StartChangeID:       changeID,
			StartedAt:           now,
			UpdatedAt:           now,
			BatchID:             batchID,
		}); err != nil {
			return err
		}
		if batchID != "" {
			return upsertBatchRow(ctx, tx, batchID, changeID, cmp.Or(fromZone, toZone), pub.GetProvider(), fromKind, fromZoneID, mv.GetProvider(), toKind, toZoneID, toZone, now)
		}
		return nil
	})
}

// Committed reconciles move metadata after the provider steps finish and wakes
// WatchMoves. The watcher can also recover the phase from the saved route and
// receipts if cleanup was interrupted.
func (p *Publisher) Committed(ctx context.Context, changeID string, routes []revision.PublishRoute) {
	reconcileBatches := map[string]string{}
	for i := range routes {
		r := routes[i]
		beforeMove := r.Before.GetPublish().GetMove()
		afterMove := r.After.GetPublish().GetMove()
		switch {
		case r.After.GetPublish().GetReleaseDnsMove():
			p.wakeMoves(false)
		case r.After == nil:
			p.removedMoveRoute(ctx, changeID, r)
		case afterMove != nil:
			_ = p.upsertMoveStart(ctx, changeID, r, nil)
			p.wakeMoves(true)
		case beforeMove != nil || r.After.GetPublish().GetFinishDnsMove() || r.After.GetPublish().GetCancelDnsMove():
			domain := strings.ToLower(strings.TrimSpace(r.Before.GetDomain()))
			if domain == "" {
				domain = strings.ToLower(strings.TrimSpace(r.After.GetDomain()))
			}
			terminal := store.DNSMoveCancelled
			if r.After != nil && r.After.GetPublish() != nil && (r.After.GetPublish().GetProvider() == beforeMove.GetProvider() || r.After.GetPublish().GetFinishDnsMove()) {
				terminal = store.DNSMoveFinished
			}
			now := p.now()
			var batchID, batchZone, hintPhase string
			_ = p.DB.Update(ctx, func(tx *store.Tx) error {
				cur, err := tx.DNSProviderMoveOf(ctx, domain)
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				if err != nil {
					return err
				}
				cur.Phase = terminal
				if r.After.GetPublish() != nil {
					cur.Phase, err = p.reconcileMoveCleanup(ctx, tx, cur, terminal)
					if err != nil {
						return err
					}
					if store.IsActiveDNSMovePhase(cur.Phase) {
						return tx.PutDNSProviderMove(ctx, cur)
					}
				}
				cur.EndChangeID = changeID
				cur.Detail = ""
				cur.DetailCode = ""
				cur.UpdatedAt = now
				if err := tx.PutDNSProviderMove(ctx, cur); err != nil {
					return err
				}
				if cur.BatchID != "" {
					batchID = cur.BatchID
					batchZone = cmp.Or(cur.FromZone, cur.ToZone)
					hintPhase = terminalBatchPhase(cur.Phase)
				}
				return nil
			})
			if batchID != "" {
				if prev, ok := reconcileBatches[batchID]; !ok || prev != store.DNSMoveBatchFinished {
					reconcileBatches[batchID] = hintPhase
				}
			}
			p.moveFlightMu.Lock()
			delete(p.moveForceAt, domain)
			p.moveFlightMu.Unlock()
			if p.OnRenewalChange != nil && (terminal == store.DNSMoveCancelled || terminal == store.DNSMoveFinished) {
				p.OnRenewalChange(domain)
				if batchZone != "" {
					p.OnRenewalChange(batchZone)
				}
			}
			p.wakeMoves(false)
		}
	}
	// Y4: reconcile each affected batch once per commit rather than once per member.
	if len(reconcileBatches) > 0 && p.DB != nil {
		now := p.now()
		for bid, hint := range reconcileBatches {
			_ = p.DB.Update(ctx, func(tx *store.Tx) error {
				return p.reconcileBatchAfterMember(ctx, tx, bid, changeID, hint, now)
			})
		}
	}
}

func (p *Publisher) wakeMoves(immediate bool) {
	p.moveMu.Lock()
	if immediate {
		p.moveWakeImmediate = true
	}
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
// When zero moves are active, it stops its timer completely and sleeps on wake
// notifications or ctx.Done(), making zero DB, DNS, or provider calls (D14).
func (p *Publisher) WatchMoves(ctx context.Context, logger *slog.Logger) {
	p.moveMu.Lock()
	if p.moveWake == nil {
		p.moveWake = make(chan struct{}, 1)
	}
	wake := p.moveWake
	p.moveMu.Unlock()

	run := func(onlyStale bool) int {
		var active []store.DNSProviderMove
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			active, err = tx.DNSProviderMovesActive(ctx)
			return err
		}); err != nil {
			if logger != nil && ctx.Err() == nil {
				logger.WarnContext(ctx, "can't list active DNS provider moves", slog.String("error", err.Error()))
			}
			return 1
		}
		now := p.now()
		var probes errgroup.Group
		probes.SetLimit(16)
		for i := range active {
			if ctx.Err() != nil {
				break
			}
			if onlyStale && active[i].CheckedAt != nil && now.Sub(*active[i].CheckedAt) < moveRefreshFloor {
				continue
			}
			domain := active[i].Domain
			probes.Go(func() error {
				if _, err := p.evaluateMoveSingleflight(ctx, domain, time.Time{}); err != nil && logger != nil && ctx.Err() == nil {
					logger.WarnContext(ctx, "can't evaluate active DNS provider move", slog.String("domain", domain), slog.String("error", err.Error()))
				}
				return nil
			})
		}
		_ = probes.Wait()
		return len(active)
	}

	var timer *time.Timer
	var timerC <-chan time.Time
	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerC = nil
	}
	armTimer := func() {
		if timer == nil {
			timer = time.NewTimer(moveWatchEvery)
		} else {
			stopTimer()
			timer.Reset(moveWatchEvery)
		}
		timerC = timer.C
	}
	defer stopTimer()

	if run(false) > 0 {
		armTimer()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-timerC:
			if run(false) > 0 {
				armTimer()
			} else {
				timerC = nil
			}
		case <-wake:
			p.moveMu.Lock()
			immediate := p.moveWakeImmediate
			p.moveWakeImmediate = false
			p.moveMu.Unlock()
			if run(!immediate) > 0 {
				armTimer()
			} else {
				stopTimer()
			}
		}
	}
}

// dnssecChangeTarget rechecks public delegation and DS cache expiry both
// while planning and immediately before disabling signing at the provider.
func (p *Publisher) dnssecChangeTarget(ctx context.Context, domain, provider string) (*target, error) {
	t, err := p.target(ctx, provider, domain)
	if err != nil {
		return nil, err
	}
	if _, ok := t.dns.(*dnsproviders.Cloudflare); !ok {
		return nil, errors.New("turn off DNSSEC through the source provider after removing its DS record at your registrar")
	}
	var move store.DNSProviderMove
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		move, err = tx.DNSProviderMoveOf(ctx, domain)
		return err
	}); err != nil {
		return nil, err
	}
	observation, _, delegationCode := p.observeDelegation(ctx, t.zone.Name, t.zone.Name, t.zone.Nameservers, move.ExpectedNameservers, move)
	// Turning signing off is asked of a zone the source signs.
	observation.signing = true
	move, err = p.saveMoveObservation(ctx, move, observation)
	if err != nil {
		return nil, err
	}
	code, readyAt := dnssecStatus(move, observation, delegationCode)
	if code == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE {
		return t, nil
	}
	from, to := dnsprovider.DisplayName(move.FromProviderKind), dnsprovider.DisplayName(move.ToProviderKind)
	var msg string
	switch code {
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_ACTIVE:
		msg = fmt.Sprintf("the DS record for %s is still visible in public DNS. Remove it at your registrar and wait before turning off DNSSEC", t.zone.Name)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_UNCHECKED:
		msg = fmt.Sprintf("can't check the DS record for %s. Leave the nameservers as they are and check again in Traffic path", t.zone.Name)
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_QUIET_WAIT:
		msg = fmt.Sprintf("cached DS records for %s may still be in use. Wait until %s before turning off DNSSEC", t.zone.Name, readyAt.UTC().Format(time.RFC3339))
	case dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_DELEGATION_AT_DESTINATION:
		msg = fmt.Sprintf("public DNS for %s points to %s. Turn off DNSSEC at %s only while delegation agrees on %s", t.zone.Name, to, from, from)
	default:
		msg = fmt.Sprintf("can't confirm that public DNS for %s points to %s. Check delegation in Traffic path before turning off DNSSEC", t.zone.Name, from)
	}
	return nil, &revision.DNSMoveRefusal{
		Problem: revision.DNSMoveProblem{Code: code, Domain: domain, Zone: t.zone.Name, From: from, To: to, ReadyAt: readyAt},
		Message: msg,
	}
}
