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

	"golang.org/x/sync/errgroup"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// BatchView is the live evaluated state of a zone-wide DNS move batch, derived
// directly from its active member rows so it cannot drift from them.
type BatchView struct {
	Batch               store.DNSMoveBatch
	Members             []*MoveView
	Phase               string
	CanFinish           bool
	CanCancel           bool
	FinishReadyAt       *time.Time
	CancelReadyAt       *time.Time
	CancelBlockedCode   dockwellv1.DnsMoveDetailCode
	FromUnreadable      bool
	ToUnreadable        bool
	DNSSECActive        bool
	CanDisableDNSSEC    bool
	DNSSECReadyAt       *time.Time
	ExpectedNameservers []string
	DetailCode          dockwellv1.DnsMoveDetailCode
	BlockingDomain      string
	DetailNameserver    string
	DetailRecordType    string
	DetailAddress       string
}

func terminalBatchPhase(movePhase string) string {
	switch movePhase {
	case store.DNSMoveFinished:
		return store.DNSMoveBatchFinished
	case store.DNSMoveReleasing:
		return store.DNSMoveBatchReleased
	default:
		return store.DNSMoveBatchCancelled
	}
}

func upsertBatchRow(
	ctx context.Context,
	tx *store.Tx,
	batchID, changeID, zone string,
	fromProvider, fromKind, fromZoneID string,
	toProvider, toKind, toZoneID, toZone string,
	now time.Time,
) error {
	if strings.TrimSpace(batchID) == "" {
		return nil
	}
	z := strings.ToLower(strings.TrimSpace(cmp.Or(zone, toZone)))
	cur, err := tx.DNSMoveBatchOf(ctx, batchID)
	if err == nil {
		if z != "" && cur.Zone == "" {
			cur.Zone = z
		}
		if cur.FromProvider == "" {
			cur.FromProvider = fromProvider
		}
		if cur.FromProviderKind == "" && fromKind != "" {
			cur.FromProviderKind = fromKind
		}
		if cur.FromZoneID == "" && fromZoneID != "" {
			cur.FromZoneID = fromZoneID
		}
		if cur.ToProvider == "" {
			cur.ToProvider = toProvider
		}
		if cur.ToProviderKind == "" && toKind != "" {
			cur.ToProviderKind = toKind
		}
		if cur.ToZoneID == "" && toZoneID != "" {
			cur.ToZoneID = toZoneID
		}
		if cur.ToZone == "" && toZone != "" {
			cur.ToZone = toZone
		}
		cur.Phase = store.DNSMoveBatchActive
		cur.EndChangeID = ""
		cur.UpdatedAt = now
		return tx.PutDNSMoveBatch(ctx, cur)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if z == "" {
		return nil
	}
	return tx.PutDNSMoveBatch(ctx, store.DNSMoveBatch{
		ID:               batchID,
		Zone:             z,
		FromProvider:     fromProvider,
		FromProviderKind: fromKind,
		FromZoneID:       fromZoneID,
		ToProvider:       toProvider,
		ToProviderKind:   toKind,
		ToZoneID:         toZoneID,
		ToZone:           cmp.Or(toZone, z),
		Phase:            store.DNSMoveBatchActive,
		StartChangeID:    changeID,
		StartedAt:        now,
		UpdatedAt:        now,
	})
}

// reconcileBatchPhase updates a batch row once no active member moves remain in
// that batch (Finish, Cancel, Release, or deleting the last member route).
func reconcileBatchPhase(ctx context.Context, tx *store.Tx, batchID, changeID, hintPhase string, now time.Time) error {
	if strings.TrimSpace(batchID) == "" {
		return nil
	}
	batch, err := tx.DNSMoveBatchOf(ctx, batchID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	members, err := tx.DNSProviderMovesInBatch(ctx, batchID)
	if err != nil {
		return err
	}
	finishedCount := 0
	for i := range members {
		if store.IsActiveDNSMovePhase(members[i].Phase) {
			if batch.Phase != store.DNSMoveBatchActive {
				batch.Phase = store.DNSMoveBatchActive
				batch.EndChangeID = ""
				batch.UpdatedAt = now
				return tx.PutDNSMoveBatch(ctx, batch)
			}
			return nil
		}
		if members[i].Phase == store.DNSMoveFinished {
			finishedCount++
		}
	}
	nextPhase := cmp.Or(hintPhase, store.DNSMoveBatchCancelled)
	if nextPhase == store.DNSMoveBatchCancelled && finishedCount > 0 {
		nextPhase = store.DNSMoveBatchFinished
	}
	batch.Phase = nextPhase
	if changeID != "" {
		batch.EndChangeID = changeID
	}
	batch.UpdatedAt = now
	return tx.PutDNSMoveBatch(ctx, batch)
}

// memberCleanupDoneInTx reports whether an active move row's committed route
// has already switched (or been deleted) and has zero remaining cleanup records
// at the retired provider, so a resumed or retried batch Finish/Cancel must not
// treat it as missing (Z3).
func (p *Publisher) memberCleanupDoneInTx(ctx context.Context, tx *store.Tx, committed map[string]*resourcev1.Route, m store.DNSProviderMove) (done bool, terminal string) {
	if committed == nil || m.RouteID == "" {
		return false, ""
	}
	rt, ok := committed[m.RouteID]
	if !ok || rt == nil {
		return true, store.DNSMoveCancelled
	}
	pub := rt.GetPublish()
	if pub.GetMove() != nil {
		return false, ""
	}
	if pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
		rows, rerr := tx.CloudflareRecordsOf(ctx, m.RouteID)
		kept, kerr := tx.CloudflarePendingOf(ctx, m.RouteID)
		if rerr == nil && kerr == nil && len(rows) == 0 && len(kept) == 0 {
			return true, store.DNSMoveCancelled
		}
		return false, ""
	}
	phase := moveCleanupPhase(m, pub)
	if phase == "" {
		return false, ""
	}
	rows, rerr := tx.CloudflareRecordsOf(ctx, m.RouteID)
	kept, kerr := tx.CloudflarePendingOf(ctx, m.RouteID)
	if rerr != nil || kerr != nil || hasMoveCleanup(m, phase, rows, kept) {
		return false, ""
	}
	if phase == store.DNSMoveFinishing {
		return true, store.DNSMoveFinished
	}
	return true, store.DNSMoveCancelled
}

// reconcileBatchAfterMember stamps any sibling rows whose cleanup already
// completed before a crash or retry, then updates the batch row itself (Z3).
func (p *Publisher) reconcileBatchAfterMember(ctx context.Context, tx *store.Tx, batchID, changeID, hintPhase string, now time.Time) error {
	if strings.TrimSpace(batchID) == "" {
		return nil
	}
	active, err := tx.DNSProviderMovesActiveInBatch(ctx, batchID)
	if err != nil {
		return err
	}
	var committed map[string]*resourcev1.Route
	if len(active) > 0 && p.Routes != nil {
		committed, _ = p.Routes(ctx, tx)
	}
	for i := range active {
		done, terminal := p.memberCleanupDoneInTx(ctx, tx, committed, active[i])
		if !done {
			continue
		}
		row := active[i]
		row.Phase = terminal
		row.EndChangeID = changeID
		row.Detail = ""
		row.DetailCode = ""
		row.UpdatedAt = now
		if err := tx.PutDNSProviderMove(ctx, row); err != nil {
			return err
		}
	}
	return reconcileBatchPhase(ctx, tx, batchID, changeID, hintPhase, now)
}

// ActiveBatchForZone returns the active DNS move batch covering fromProvider
// and zone, or nil when none is active.
func (p *Publisher) ActiveBatchForZone(ctx context.Context, fromProvider, zone string) (*store.DNSMoveBatch, error) {
	var out *store.DNSMoveBatch
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		b, err := tx.DNSMoveBatchActiveForZone(ctx, fromProvider, zone)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		out = &b
		return nil
	})
	return out, err
}

// BatchViewByID builds the live BatchView for batchID from its active member
// rows, or returns nil when the batch is not active.
func (p *Publisher) BatchViewByID(ctx context.Context, batchID string) (*BatchView, error) {
	if strings.TrimSpace(batchID) == "" {
		return nil, nil
	}
	var batch store.DNSMoveBatch
	var rows []store.DNSProviderMove
	found := false
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		b, err := tx.DNSMoveBatchOf(ctx, batchID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if b.Phase != store.DNSMoveBatchActive {
			return nil
		}
		m, err := tx.DNSProviderMovesActiveInBatch(ctx, batchID)
		if err != nil {
			return err
		}
		batch, rows, found = b, m, true
		return nil
	}); err != nil {
		return nil, err
	}
	if !found || len(rows) == 0 {
		return nil, nil
	}
	return p.buildBatchViewFromRows(ctx, batch, rows)
}

// ActiveBatchViews returns every active DNS move batch's live view, sorted by
// zone then ID.
func (p *Publisher) ActiveBatchViews(ctx context.Context) ([]*BatchView, error) {
	var batches []store.DNSMoveBatch
	byBatch := map[string][]store.DNSProviderMove{}
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		batches, err = tx.DNSMoveBatchesActive(ctx)
		if err != nil {
			return err
		}
		if len(batches) == 0 {
			return nil
		}
		active, err := tx.DNSProviderMovesActive(ctx)
		if err != nil {
			return err
		}
		for i := range active {
			if active[i].BatchID != "" {
				byBatch[active[i].BatchID] = append(byBatch[active[i].BatchID], active[i])
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	out := make([]*BatchView, 0, len(batches))
	for i := range batches {
		rows := byBatch[batches[i].ID]
		if len(rows) == 0 {
			continue
		}
		bv, err := p.buildBatchViewFromRows(ctx, batches[i], rows)
		if err != nil {
			return nil, err
		}
		if bv != nil {
			out = append(out, bv)
		}
	}
	return out, nil
}

func (p *Publisher) buildBatchViewFromRows(ctx context.Context, batch store.DNSMoveBatch, rows []store.DNSProviderMove) (*BatchView, error) {
	now := p.now()
	members := make([]*MoveView, 0, len(rows))
	for i := range rows {
		row := rows[i]
		// Reflect committed releasing/finishing/cancelling route state just like MoveStatus.
		if mc, err := p.loadMoveContext(ctx, row.Domain); err == nil {
			if mc.route.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
				row.Phase = store.DNSMoveReleasing
			} else if phase := moveCleanupPhase(row, mc.route.GetPublish()); phase != "" {
				if !hasMoveCleanup(row, phase, mc.written, mc.kept) {
					continue
				}
				row.Phase = phase
			}
		}
		members = append(members, p.moveViewFromRow(now, row))
	}
	if len(members) == 0 {
		return nil, nil
	}
	slices.SortFunc(members, func(a, b *MoveView) int {
		return strings.Compare(a.Move.Domain, b.Move.Domain)
	})
	return aggregateBatchView(batch, members), nil
}

func aggregateBatchView(batch store.DNSMoveBatch, members []*MoveView) *BatchView {
	bv := &BatchView{
		Batch:     batch,
		Members:   members,
		CanFinish: true,
		CanCancel: true,
	}
	// Backfill batch provider/zone display metadata from members if needed.
	for i := range members {
		m := members[i].Move
		if bv.Batch.Zone == "" {
			bv.Batch.Zone = cmp.Or(m.FromZone, m.ToZone)
		}
		if bv.Batch.FromProviderKind == "" {
			bv.Batch.FromProviderKind = m.FromProviderKind
		}
		if bv.Batch.ToProviderKind == "" {
			bv.Batch.ToProviderKind = m.ToProviderKind
		}
	}

	var hasReleasing, hasFinishing, hasCancelling, hasPlanned, hasDual, hasDelegated bool
	allReleasing := true
	var anyVerified bool
	var expectedNS []string

	for i := range members {
		v := members[i]
		m := v.Move
		if m.Phase != store.DNSMoveReleasing {
			allReleasing = false
		}
		switch m.Phase {
		case store.DNSMoveReleasing:
			hasReleasing = true
		case store.DNSMoveFinishing:
			hasFinishing = true
		case store.DNSMoveCancelling:
			hasCancelling = true
		case store.DNSMovePlanned:
			hasPlanned = true
		case store.DNSMoveDualPublished:
			hasDual = true
		case store.DNSMoveDelegated:
			hasDelegated = true
		case store.DNSMoveVerified:
			anyVerified = true
		}
		if !v.CanFinish {
			bv.CanFinish = false
		}
		if !v.CanCancel {
			bv.CanCancel = false
			if bv.CancelBlockedCode == 0 || (bv.CancelBlockedCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT && v.CancelBlockedCode != 0 && v.CancelBlockedCode != dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_CANCEL_QUIET_WAIT) {
				bv.CancelBlockedCode = v.CancelBlockedCode
			}
		}
		if v.FinishReadyAt != nil && (bv.FinishReadyAt == nil || v.FinishReadyAt.After(*bv.FinishReadyAt)) {
			t := *v.FinishReadyAt
			bv.FinishReadyAt = &t
		}
		if v.CancelReadyAt != nil && (bv.CancelReadyAt == nil || v.CancelReadyAt.After(*bv.CancelReadyAt)) {
			t := *v.CancelReadyAt
			bv.CancelReadyAt = &t
		}
		if v.FromUnreadable {
			bv.FromUnreadable = true
		}
		if v.ToUnreadable {
			bv.ToUnreadable = true
		}
		if v.DNSSECActive {
			bv.DNSSECActive = true
		}
		if v.DetailCode == dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DNSSEC_CAN_DISABLE {
			bv.CanDisableDNSSEC = true
		}
		if v.DNSSECReadyAt != nil && (bv.DNSSECReadyAt == nil || v.DNSSECReadyAt.After(*bv.DNSSECReadyAt)) {
			t := *v.DNSSECReadyAt
			bv.DNSSECReadyAt = &t
		}
		if len(expectedNS) == 0 && len(m.ExpectedNameservers) > 0 {
			expectedNS = slices.Clone(m.ExpectedNameservers)
		}
	}

	switch {
	case allReleasing && hasReleasing:
		bv.Phase = store.DNSMoveReleasing
	case hasFinishing:
		bv.Phase = store.DNSMoveFinishing
	case hasCancelling:
		bv.Phase = store.DNSMoveCancelling
	case hasPlanned:
		bv.Phase = store.DNSMovePlanned
	case hasDual:
		bv.Phase = store.DNSMoveDualPublished
	case hasDelegated:
		bv.Phase = store.DNSMoveDelegated
	default:
		bv.Phase = store.DNSMoveVerified
	}

	// Only expose FinishReadyAt when every active member is verified or finishing
	// (waiting strictly on quiet periods, not on an unverified member).
	if bv.Phase != store.DNSMoveVerified && bv.Phase != store.DNSMoveFinishing {
		bv.FinishReadyAt = nil
	}

	// Pick the structured detail and blocking member when the batch waits.
	switch bv.Phase {
	case store.DNSMoveVerified:
		if !bv.CanFinish && bv.FinishReadyAt != nil {
			bv.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_QUIET_WAIT
		}
	case store.DNSMovePlanned, store.DNSMoveDelegated:
		for i := range members {
			v := members[i]
			if v.Move.Phase != bv.Phase {
				continue
			}
			bv.BlockingDomain = v.Move.Domain
			bv.DetailCode = v.DetailCode
			if bv.DetailCode == 0 {
				bv.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY
			}
			bv.DetailNameserver = v.Move.DetailNameserver
			bv.DetailRecordType = v.Move.DetailRecordType
			bv.DetailAddress = v.Move.DetailAddress
			break
		}
	case store.DNSMoveDualPublished:
		// If some members already verified while another is still dual_published,
		// surface the unverified member's detail; otherwise surface zone-level
		// delegation/DNSSEC detail.
		for i := range members {
			v := members[i]
			if v.DetailCode != 0 {
				bv.DetailCode = v.DetailCode
				if anyVerified {
					bv.BlockingDomain = v.Move.Domain
				}
				bv.DetailNameserver = v.Move.DetailNameserver
				bv.DetailRecordType = v.Move.DetailRecordType
				bv.DetailAddress = v.Move.DetailAddress
				break
			}
		}
		if bv.DetailCode == 0 && anyVerified {
			for i := range members {
				if members[i].Move.Phase == store.DNSMoveDualPublished {
					bv.BlockingDomain = members[i].Move.Domain
					bv.DetailCode = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY
					break
				}
			}
		}
	}

	// Only prompt the registrar nameserver switch once EVERY active member has
	// live destination records (phase is dual_published, none planned), DNSSEC is
	// off, the destination is readable, and setting nameservers is the fix (D7).
	if bv.Phase == store.DNSMoveDualPublished && !bv.DNSSECActive && !bv.ToUnreadable && batchShowsNameservers(bv.DetailCode) {
		bv.ExpectedNameservers = expectedNS
	}

	return bv
}

func batchShowsNameservers(code dockwellv1.DnsMoveDetailCode) bool {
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

// evaluateBatchSingleflight forces a fresh evaluation of every active member of
// batchID in parallel, subject to the per-domain force throttle.
func (p *Publisher) evaluateBatchSingleflight(ctx context.Context, batchID string, requestedAt time.Time) error {
	var members []store.DNSProviderMove
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		members, err = tx.DNSProviderMovesActiveInBatch(ctx, batchID)
		return err
	}); err != nil {
		return err
	}
	if len(members) == 0 {
		return nil
	}
	now := p.now()
	var g errgroup.Group
	g.SetLimit(8)
	for i := range members {
		domain := members[i].Domain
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
		if throttled {
			continue
		}
		g.Go(func() error {
			_, err := p.evaluateMoveSingleflight(ctx, domain, requestedAt)
			return err
		})
	}
	return g.Wait()
}

// checkBatchScopeRules enforces zone-batch consistency and all-or-nothing
// Finish/Cancel completeness across routes at both plan and apply time
// (ADR 0138, section 8, part c).
func (p *Publisher) checkBatchScopeRules(ctx context.Context, routes []revision.PublishRoute, serving map[string]*resourcev1.DnsProvider) error {
	type batchIntent struct {
		fromProvider string
		fromZone     string
		toProvider   string
		toZone       string
	}
	startingBatches := map[string]batchIntent{}
	finishingByBatch := map[string]map[string]bool{}
	cancellingByBatch := map[string]map[string]bool{}
	detachingByBatch := map[string]map[string]bool{}
	deletedDomains := map[string]bool{}
	var standaloneStarts []struct {
		domain       string
		fromProvider string
		toProvider   string
		project      string
	}
	addTo := func(m map[string]map[string]bool, bid, dom string) {
		if m[bid] == nil {
			m[bid] = map[string]bool{}
		}
		m[bid][dom] = true
	}

	resolveZone := func(project, domain, provider string) string {
		if t, err := p.resolveProviderTarget(ctx, project, domain, provider, serving); err == nil && t.zone.Name != "" {
			return strings.ToLower(t.zone.Name)
		}
		return ""
	}
	projectOf := func(r revision.PublishRoute) string {
		if r.Project != "" {
			return r.Project
		}
		proj, _ := p.ProjectOf(ctx, r.Environment)
		return proj
	}

	// Read existing move rows for any route ending a move so we know its batch_id
	// even if a direct ProposeChange didn't carry it in RoutePublish.move.
	existingMoves := map[string]store.DNSProviderMove{}
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		for i := range routes {
			r := &routes[i]
			dom := strings.ToLower(cmp.Or(r.Before.GetDomain(), r.After.GetDomain()))
			if dom == "" {
				continue
			}
			m, err := tx.DNSProviderMoveOf(ctx, dom)
			if err == nil {
				existingMoves[dom] = m
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}

	for i := range routes {
		r := routes[i]
		dom := strings.ToLower(cmp.Or(r.After.GetDomain(), r.Before.GetDomain()))
		if r.After == nil {
			if dom != "" {
				deletedDomains[dom] = true
			}
			continue
		}
		beforePub := r.Before.GetPublish()
		afterPub := r.After.GetPublish()
		if afterPub == nil || afterPub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			continue
		}
		beforeMove := beforePub.GetMove()
		afterMove := afterPub.GetMove()

		if afterMove != nil {
			bid := afterMove.GetBatchId()
			if bid == "" {
				if beforeMove == nil {
					standaloneStarts = append(standaloneStarts, struct {
						domain       string
						fromProvider string
						toProvider   string
						project      string
					}{domain: dom, fromProvider: afterPub.GetProvider(), toProvider: afterMove.GetProvider(), project: projectOf(r)})
				} else if prevBid := cmp.Or(beforeMove.GetBatchId(), existingMoves[dom].BatchID); prevBid != "" {
					// Z7: dropping batch_id returns an adopted standalone move
					// back to standalone; allowed only when the rest of the
					// batch cancels together (e.g. Undo of an adopting Start).
					addTo(detachingByBatch, prevBid, dom)
					addTo(cancellingByBatch, prevBid, dom)
				}
				continue
			}
			proj := projectOf(r)
			fromZone := resolveZone(proj, dom, afterPub.GetProvider())
			toZone := resolveZone(proj, dom, afterMove.GetProvider())
			want := batchIntent{
				fromProvider: afterPub.GetProvider(),
				fromZone:     fromZone,
				toProvider:   afterMove.GetProvider(),
				toZone:       toZone,
			}
			if prev, ok := startingBatches[bid]; ok {
				if prev.fromProvider != want.fromProvider || prev.toProvider != want.toProvider ||
					(prev.fromZone != "" && want.fromZone != "" && prev.fromZone != want.fromZone) ||
					(prev.toZone != "" && want.toZone != "" && prev.toZone != want.toZone) {
					return errors.New("every domain in a zone move batch must move the same zone between the same DNS providers")
				}
				if prev.fromZone == "" {
					prev.fromZone = want.fromZone
				}
				if prev.toZone == "" {
					prev.toZone = want.toZone
				}
				startingBatches[bid] = prev
			} else {
				startingBatches[bid] = want
			}
			continue
		}

		// Ending a move (Finish or Cancel, including cleanup retries restored by
		// prepareMoveRetries and already-cleaned members on resume, Z3).
		if beforeMove != nil {
			bid := cmp.Or(beforeMove.GetBatchId(), existingMoves[dom].BatchID)
			if bid == "" {
				continue
			}
			switch afterPub.GetProvider() {
			case beforeMove.GetProvider():
				addTo(finishingByBatch, bid, dom)
			case beforePub.GetProvider():
				addTo(cancellingByBatch, bid, dom)
			}
		} else if r.ResumingDNSMove || afterPub.GetFinishDnsMove() || afterPub.GetCancelDnsMove() {
			if bid := existingMoves[dom].BatchID; bid != "" {
				if afterPub.GetFinishDnsMove() || (!afterPub.GetCancelDnsMove() && afterPub.GetProvider() == existingMoves[dom].ToProvider) {
					addTo(finishingByBatch, bid, dom)
				} else {
					addTo(cancellingByBatch, bid, dom)
				}
			}
		}
	}

	// Validate batch start/join consistency against existing active batches.
	for bid, intent := range startingBatches {
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			if existing, err := tx.DNSMoveBatchOf(ctx, bid); err == nil && existing.Phase == store.DNSMoveBatchActive {
				if existing.FromProvider != intent.fromProvider || existing.ToProvider != intent.toProvider ||
					(intent.fromZone != "" && existing.Zone != "" && existing.Zone != intent.fromZone) {
					return fmt.Errorf("zone batch %s already moves %s from %s to %s", bid, existing.Zone, existing.FromProvider, existing.ToProvider)
				}
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if intent.fromZone != "" {
				if other, err := tx.DNSMoveBatchActiveForZone(ctx, intent.fromProvider, intent.fromZone); err == nil && other.ID != bid {
					toLabel := dnsprovider.DisplayName(other.ToProviderKind)
					if toLabel == "" {
						toLabel = other.ToProvider
					}
					return fmt.Errorf("%s already has an active zone move to %s. Add domains to that move, or finish or cancel it first", intent.fromZone, toLabel)
				} else if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// Standalone Start cannot target a different destination while a zone batch is active.
	for _, s := range standaloneStarts {
		fromZone := resolveZone(s.project, s.domain, s.fromProvider)
		if fromZone == "" {
			continue
		}
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			other, err := tx.DNSMoveBatchActiveForZone(ctx, s.fromProvider, fromZone)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if other.ToProvider != s.toProvider {
				toLabel := dnsprovider.DisplayName(other.ToProviderKind)
				if toLabel == "" {
					toLabel = other.ToProvider
				}
				return fmt.Errorf("%s already has a zone move in progress to %s, so %s can't move to %s at the same time. Join, finish or cancel %s's move first", fromZone, toLabel, s.domain, s.toProvider, fromZone)
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// All-or-nothing batch Finish and whole-batch Cancel completeness (Z2, Z3, Z7, Z11).
	if err := p.checkBatchEndCompleteness(ctx, finishingByBatch, deletedDomains, nil, false); err != nil {
		return err
	}
	if err := p.checkBatchEndCompleteness(ctx, cancellingByBatch, deletedDomains, detachingByBatch, true); err != nil {
		return err
	}
	return nil
}

func otherDomainCount(n int) string {
	if n == 1 {
		return "1 other domain"
	}
	return fmt.Sprintf("%d other domains", n)
}

func (p *Publisher) checkBatchEndCompleteness(
	ctx context.Context,
	byBatch map[string]map[string]bool,
	deletedDomains map[string]bool,
	detachingByBatch map[string]map[string]bool,
	cancel bool,
) error {
	for bid, included := range byBatch {
		missingCount := 0
		var zone string
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			if b, err := tx.DNSMoveBatchOf(ctx, bid); err == nil {
				zone = b.Zone
			}
			active, err := tx.DNSProviderMovesActiveInBatch(ctx, bid)
			if err != nil {
				return err
			}
			var committed map[string]*resourcev1.Route
			if len(active) > 0 && p.Routes != nil {
				committed, _ = p.Routes(ctx, tx)
			}
			for i := range active {
				dom := active[i].Domain
				if deletedDomains[dom] || included[dom] {
					continue
				}
				// Z3: skip members whose route already switched and whose
				// retired-provider cleanup is already finished.
				if done, _ := p.memberCleanupDoneInTx(ctx, tx, committed, active[i]); done {
					continue
				}
				missingCount++
			}
			return nil
		}); err != nil {
			return err
		}
		if missingCount > 0 {
			// Z2: never name missing domains outside the change, since they may
			// belong to projects the caller cannot view.
			if cancel && len(detachingByBatch[bid]) > 0 {
				return &revision.DNSMoveRefusal{
					Problem: revision.DNSMoveProblem{
						Code:   dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY,
						Domain: zone,
						Zone:   zone,
						Cancel: true,
					},
					Message: fmt.Sprintf("can't detach a domain from %s's zone move while %s in the zone remain active. Cancel the zone move from Traffic path or Domains instead", cmp.Or(zone, "this zone"), otherDomainCount(missingCount)),
				}
			}
			verb, rest := "finishes", "Finish the zone move from Traffic path or Domains so every domain verifies and switches together"
			if cancel {
				verb, rest = "cancels", "Cancel the zone move from Traffic path or Domains"
			}
			return &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{
					Code:   dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY,
					Domain: zone,
					Zone:   zone,
					Cancel: cancel,
				},
				Message: fmt.Sprintf("every domain in %s's zone move %s together, and %s in the zone isn't included. %s", cmp.Or(zone, "this zone"), verb, otherDomainCount(missingCount), rest),
			}
		}
	}
	return nil
}
