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
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource/certificate"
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
		// Y6: never revive a batch that has already ended.
		if cur.Phase != store.DNSMoveBatchActive {
			return fmt.Errorf("%s's zone move has already ended, so new domains can't join it", cmp.Or(cur.Zone, z, "this zone"))
		}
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

// routeByIDInTx loads a single route by ID inside tx without scanning the
// install (Y4), falling back to p.Routes only when a test didn't wire RouteByID.
func (p *Publisher) routeByIDInTx(ctx context.Context, tx *store.Tx, routeID string) (*resourcev1.Route, bool, error) {
	if routeID == "" {
		return nil, false, nil
	}
	if p.RouteByID != nil {
		rt, err := p.RouteByID(ctx, tx, routeID)
		if err != nil {
			return nil, false, err
		}
		return rt, rt != nil, nil
	}
	if p.Routes != nil {
		all, err := p.Routes(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		rt, ok := all[routeID]
		return rt, ok && rt != nil, nil
	}
	return nil, false, nil
}

// memberCleanupDoneInTx reports whether an active move row's committed route
// has already switched (or been deleted) and has zero remaining cleanup records
// at the retired provider, so a resumed or retried batch Finish/Cancel must not
// treat it as missing (Z3, Y4).
func (p *Publisher) memberCleanupDoneInTx(ctx context.Context, tx *store.Tx, m store.DNSProviderMove) (done bool, terminal string) {
	if (p.RouteByID == nil && p.Routes == nil) || m.RouteID == "" {
		return false, ""
	}
	rt, ok, err := p.routeByIDInTx(ctx, tx, m.RouteID)
	if err != nil {
		return false, ""
	}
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
// completed before a crash or retry, then updates the batch row itself (Z3, Y4).
func (p *Publisher) reconcileBatchAfterMember(ctx context.Context, tx *store.Tx, batchID, changeID, hintPhase string, now time.Time) error {
	if strings.TrimSpace(batchID) == "" {
		return nil
	}
	active, err := tx.DNSProviderMovesActiveInBatch(ctx, batchID)
	if err != nil {
		return err
	}
	for i := range active {
		done, terminal := p.memberCleanupDoneInTx(ctx, tx, active[i])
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
		if bv.Batch.FromZoneID == "" && m.FromZoneID != "" {
			bv.Batch.FromZoneID = m.FromZoneID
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
// Finish/Cancel completeness across routes and shared wildcard certificates at
// both plan and apply time (ADR 0138, section 8, parts c & d2).
func (p *Publisher) checkBatchScopeRules(ctx context.Context, routes []revision.PublishRoute, serving map[string]*resourcev1.DnsProvider, certs []revision.PublishCertificate) error {
	type batchIntent struct {
		fromProvider   string
		fromZone       string
		toProvider     string
		toZone         string
		anchorRouteIDs []string
	}
	startingBatches := map[string]batchIntent{}
	finishingByBatch := map[string]map[string]bool{}
	freshFinishingByBatch := map[string]bool{}
	cancellingByBatch := map[string]map[string]bool{}
	releaseMoveByBatch := map[string]bool{}
	releasingByBatch := map[string]map[string]bool{}
	detachingByBatch := map[string]map[string]bool{}
	deletedDomains := map[string]bool{}
	var standaloneStarts []struct {
		domain       string
		fromProvider string
		toProvider   string
		project      string
	}
	var standaloneFinishes []struct {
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
		beforeMove := beforePub.GetMove()
		if afterPub == nil || afterPub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
			// X2: track fresh releases of batched moves so releasing the last
			// active member after delegation switched cannot end the batch
			// while another domain sits stranded on the old provider.
			if beforeMove != nil {
				if bid := cmp.Or(beforeMove.GetBatchId(), existingMoves[dom].BatchID); bid != "" {
					addTo(releasingByBatch, bid, dom)
				}
			}
			continue
		}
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
			if r.ID != "" {
				want.anchorRouteIDs = []string{r.ID}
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
				if r.ID != "" {
					prev.anchorRouteIDs = append(prev.anchorRouteIDs, r.ID)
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
				if afterPub.GetProvider() == beforeMove.GetProvider() {
					standaloneFinishes = append(standaloneFinishes, struct {
						domain       string
						fromProvider string
						toProvider   string
						project      string
					}{domain: dom, fromProvider: beforePub.GetProvider(), toProvider: beforeMove.GetProvider(), project: projectOf(r)})
				}
				continue
			}
			switch afterPub.GetProvider() {
			case beforeMove.GetProvider():
				addTo(finishingByBatch, bid, dom)
				freshFinishingByBatch[bid] = true
			case beforePub.GetProvider():
				addTo(cancellingByBatch, bid, dom)
				if afterPub.GetReleaseMove() {
					releaseMoveByBatch[bid] = true
				}
			}
		} else if r.ResumingDNSMove || afterPub.GetFinishDnsMove() || afterPub.GetCancelDnsMove() {
			if bid := existingMoves[dom].BatchID; bid != "" {
				if afterPub.GetFinishDnsMove() || (!afterPub.GetCancelDnsMove() && afterPub.GetProvider() == existingMoves[dom].ToProvider) {
					addTo(finishingByBatch, bid, dom)
				} else {
					addTo(cancellingByBatch, bid, dom)
					if afterPub.GetReleaseMove() {
						releaseMoveByBatch[bid] = true
					}
				}
			}
		}
	}

	// Validate batch start/join consistency against existing active and ended batches (Z8, Y6).
	batchTerminatingPhase := func(tx *store.Tx, bid string) (string, error) {
		members, err := tx.DNSProviderMovesActiveInBatch(ctx, bid)
		if err != nil {
			return "", err
		}
		if len(members) == 0 {
			return "", nil
		}
		var term string
		allReleasing := true
		for i := range members {
			row := members[i]
			phase := row.Phase
			if rt, ok, rerr := p.routeByIDInTx(ctx, tx, row.RouteID); rerr == nil && ok && rt != nil {
				pub := rt.GetPublish()
				if pub.GetMove() == nil {
					if pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
						phase = store.DNSMoveReleasing
					} else if cp := moveCleanupPhase(row, pub); cp != "" {
						phase = cp
					}
				}
			}
			if phase != store.DNSMoveReleasing {
				allReleasing = false
			}
			switch phase {
			case store.DNSMoveFinishing:
				term = store.DNSMoveFinishing
			case store.DNSMoveCancelling:
				if term != store.DNSMoveFinishing {
					term = store.DNSMoveCancelling
				}
			}
		}
		if term != "" {
			return term, nil
		}
		if allReleasing {
			return store.DNSMoveReleasing, nil
		}
		return "", nil
	}

	for bid, intent := range startingBatches {
		isNewBatch := false
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			existing, err := tx.DNSMoveBatchOf(ctx, bid)
			switch {
			case err == nil:
				if existing.Phase != store.DNSMoveBatchActive {
					return &revision.DNSMoveRefusal{
						Problem: revision.DNSMoveProblem{
							Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED,
							BatchID: bid,
							Zone:    existing.Zone,
						},
						Message: cmp.Or(existing.Zone, "this zone") + "'s zone move has already ended, so new domains can't join it",
					}
				}
				if tp, terr := batchTerminatingPhase(tx, bid); terr != nil {
					return terr
				} else if tp != "" {
					return &revision.DNSMoveRefusal{
						Problem: revision.DNSMoveProblem{
							Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED,
							BatchID: bid,
							Zone:    existing.Zone,
						},
						Message: fmt.Sprintf("%s's zone move is already %s, so new domains can't join it", cmp.Or(existing.Zone, "this zone"), terminatingBatchWords(tp)),
					}
				}
				if existing.FromProvider != intent.fromProvider || existing.ToProvider != intent.toProvider ||
					(intent.fromZone != "" && existing.Zone != "" && existing.Zone != intent.fromZone) {
					return fmt.Errorf("zone batch %s already moves %s from %s to %s", bid, existing.Zone, existing.FromProvider, existing.ToProvider)
				}
			case errors.Is(err, store.ErrNotFound):
				isNewBatch = true
			default:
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
		// W7, U3: enforce fail-closed verification and the install-admin
		// requirement for starting a new zone move carrying a shared
		// certificate in checkBatchScopeRules too (not only in DomainService),
		// while keeping JOIN_BATCH available to project developers when the
		// batch is already active.
		if isNewBatch && intent.fromZone != "" && intent.fromProvider != "" {
			certHold := p.classifyZoneCertsOutsideTx(ctx, intent.fromZone, intent.fromProvider, "", "", intent.toProvider, intent.anchorRouteIDs, serving)
			if certHold.Unreadable {
				return &revision.DNSMoveRefusal{
					Problem: revision.DNSMoveProblem{
						Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE,
						BatchID: bid,
						Zone:    intent.fromZone,
					},
					Message: certHold.UnreadableMessage(intent.fromZone, "starting the move", AdminCaller(ctx)),
				}
			}
			if !AdminCaller(ctx) && (len(certHold.Moving) > 0 || len(certHold.BlockedMultiZone) > 0) {
				return fault.New(revision.ErrNeedsRole, "moving %s includes a shared certificate, which only an install admin can move", intent.fromZone)
			}
		}
	}

	// Standalone Start cannot target a different destination, or join a
	// terminating batch, while a zone batch is active (Z8, Y6).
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
			if tp, terr := batchTerminatingPhase(tx, other.ID); terr != nil {
				return terr
			} else if tp != "" {
				return &revision.DNSMoveRefusal{
					Problem: revision.DNSMoveProblem{
						Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_MOVE_CHANGED,
						BatchID: other.ID,
						Zone:    other.Zone,
					},
					Message: fmt.Sprintf("%s's zone move is already %s, so %s can't join it", cmp.Or(other.Zone, fromZone), terminatingBatchWords(tp), s.domain),
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}

	// All-or-nothing batch Finish and whole-batch Cancel completeness (Z2, Z3, Z7, Z11, Y2, Y3, Y4, Y7, X2, X4, X7, d2).
	if err := p.checkBatchEndCompleteness(ctx, finishingByBatch, freshFinishingByBatch, nil, deletedDomains, nil, certs, false); err != nil {
		return err
	}
	if err := p.checkBatchEndCompleteness(ctx, cancellingByBatch, nil, releaseMoveByBatch, deletedDomains, detachingByBatch, certs, true); err != nil {
		return err
	}
	// X2, d2: refuse a batch Release (or releasing the last active member) after
	// delegation reached the destination while another domain or shared
	// certificate stays stranded on the old provider.
	if err := p.checkBatchReleaseUnjoined(ctx, releasingByBatch, deletedDomains, certs); err != nil {
		return err
	}
	// X4, d2: refuse a standalone Finish while another Dockwell domain or shared
	// wildcard certificate in the same zone still sits on the source zone.
	for _, sf := range standaloneFinishes {
		m := existingMoves[sf.domain]
		fromProv := cmp.Or(m.FromProvider, sf.fromProvider)
		toProv := cmp.Or(m.ToProvider, sf.toProvider)
		zone := cmp.Or(m.FromZone, resolveZone(sf.project, sf.domain, fromProv))
		if zone == "" || fromProv == "" || p.Routes == nil {
			continue
		}
		synthetic := store.DNSMoveBatch{
			Zone:             zone,
			FromProvider:     fromProv,
			FromProviderKind: m.FromProviderKind,
			FromZoneID:       m.FromZoneID,
			ToProvider:       toProv,
			ToProviderKind:   m.ToProviderKind,
		}
		var active []store.DNSProviderMove
		if m.Domain != "" {
			active = []store.DNSProviderMove{m}
		}
		if err := p.checkZoneUnjoinedBeforeEnd(ctx, "", sf.domain, synthetic, active, map[string]bool{sf.domain: true}, deletedDomains, certs, "finish", true); err != nil {
			return err
		}
	}
	return nil
}

func terminatingBatchWords(phase string) string {
	switch phase {
	case store.DNSMoveCancelling:
		return "cancelling"
	case store.DNSMoveFinishing:
		return "finishing"
	case store.DNSMoveReleasing:
		return "releasing DNS management"
	default:
		return "ending"
	}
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
	freshFinishingByBatch map[string]bool,
	releaseMoveByBatch map[string]bool,
	deletedDomains map[string]bool,
	detachingByBatch map[string]map[string]bool,
	certs []revision.PublishCertificate,
	cancel bool,
) error {
	for bid, included := range byBatch {
		missingCount := 0
		var batch store.DNSMoveBatch
		var active []store.DNSProviderMove
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			// X7a: never swallow DNSMoveBatchOf errors; backfill from members only on ErrNotFound.
			b, err := tx.DNSMoveBatchOf(ctx, bid)
			if err == nil {
				batch = b
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			active, err = tx.DNSProviderMovesActiveInBatch(ctx, bid)
			if err != nil {
				return err
			}
			for i := range active {
				dom := active[i].Domain
				if deletedDomains[dom] || included[dom] {
					continue
				}
				// Z3, Y4: skip members whose route already switched and whose
				// retired-provider cleanup is already finished, reading only
				// that member's route by ID.
				if done, _ := p.memberCleanupDoneInTx(ctx, tx, active[i]); done {
					continue
				}
				missingCount++
			}
			return nil
		}); err != nil {
			return err
		}
		batch = backfillBatchFromMembers(batch, active)
		zone := batch.Zone
		if missingCount > 0 {
			// Z2, Y3, Y7: never name missing domains outside the change, link
			// to the batch view (not the zone as a domain), and match verb number.
			if cancel && len(detachingByBatch[bid]) > 0 {
				remainVerb := "remain"
				if missingCount == 1 {
					remainVerb = "remains"
				}
				return &revision.DNSMoveRefusal{
					Problem: revision.DNSMoveProblem{
						Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY,
						BatchID: bid,
						Zone:    zone,
						Cancel:  true,
					},
					Message: fmt.Sprintf("can't detach a domain from %s's zone move while %s in the zone %s active. Cancel the zone move from Traffic path or Domains instead", cmp.Or(zone, "this zone"), otherDomainCount(missingCount), remainVerb),
				}
			}
			verb, rest := "finishes", "Finish the zone move from Traffic path or Domains so every domain verifies and switches together"
			if cancel {
				verb, rest = "cancels", "Cancel the zone move from Traffic path or Domains"
			}
			negVerb := "aren't"
			if missingCount == 1 {
				negVerb = "isn't"
			}
			return &revision.DNSMoveRefusal{
				Problem: revision.DNSMoveProblem{
					Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY,
					BatchID: bid,
					Zone:    zone,
					Cancel:  cancel,
				},
				Message: fmt.Sprintf("every domain in %s's zone move %s together, and %s in the zone %s included. %s", cmp.Or(zone, "this zone"), verb, otherDomainCount(missingCount), negVerb, rest),
			}
		}

		// W7, U3: cancelling a whole zone move (including Undo of Start) that
		// carries a shared certificate requires an install admin even when the
		// caller holds every member route. Check Unreadable first so a dead
		// second connection returns the specific unreadable refusal rather than
		// claiming a shared certificate is affected. Checked after missingCount
		// so a developer's Undo of Join still gets the batch-completeness refusal.
		if cancel && zone != "" && batch.FromProvider != "" && (!releaseMoveByBatch[bid] || !AdminCaller(ctx)) {
			anchorIDs := make([]string, 0, len(active))
			for i := range active {
				if active[i].RouteID != "" {
					anchorIDs = append(anchorIDs, active[i].RouteID)
				}
			}
			certHold := p.classifyZoneCertsOutsideTx(ctx, zone, batch.FromProvider, batch.FromProviderKind, batch.FromZoneID, batch.ToProvider, anchorIDs, nil)
			if certHold.Unreadable {
				return &revision.DNSMoveRefusal{
					Problem: revision.DNSMoveProblem{
						Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE,
						BatchID: bid,
						Zone:    zone,
						Cancel:  true,
					},
					Message: certHold.UnreadableMessage(zone, "cancelling the move", AdminCaller(ctx)),
				}
			}
			if !AdminCaller(ctx) && (len(certHold.Moving) > 0 || len(certHold.BlockedMultiZone) > 0) {
				return fault.New(revision.ErrNeedsRole, "cancelling %s's zone move affects a shared certificate, which only an install admin can do", zone)
			}
		}

		// Y2, d2: hold Finish while another Dockwell domain or shared wildcard
		// certificate in the zone still sits on the source zone (unupdated in
		// this change), so Finish cannot close the batch and strand them.
		if !cancel && freshFinishingByBatch[bid] && zone != "" && batch.FromProvider != "" && p.Routes != nil {
			if err := p.checkZoneUnjoinedBeforeEnd(ctx, bid, "", batch, active, included, deletedDomains, certs, "finish", true); err != nil {
				return err
			}
		}
	}
	return nil
}

func backfillBatchFromMembers(batch store.DNSMoveBatch, active []store.DNSProviderMove) store.DNSMoveBatch {
	for i := range active {
		m := active[i]
		if batch.Zone == "" {
			batch.Zone = cmp.Or(m.FromZone, m.ToZone)
		}
		if batch.FromProvider == "" {
			batch.FromProvider = m.FromProvider
		}
		if batch.FromProviderKind == "" {
			batch.FromProviderKind = m.FromProviderKind
		}
		if batch.FromZoneID == "" {
			batch.FromZoneID = m.FromZoneID
		}
		if batch.ToProvider == "" {
			batch.ToProvider = m.ToProvider
		}
		if batch.ToProviderKind == "" {
			batch.ToProviderKind = m.ToProviderKind
		}
	}
	return batch
}

// checkBatchReleaseUnjoined refuses a release that would end a zone batch as
// released after delegation reached the destination while another Dockwell
// domain still sits on the source zone (X2). Per-member release (Z4) stays
// allowed while other active members remain in the batch.
func (p *Publisher) checkBatchReleaseUnjoined(
	ctx context.Context,
	releasingByBatch map[string]map[string]bool,
	deletedDomains map[string]bool,
	certs []revision.PublishCertificate,
) error {
	if len(releasingByBatch) == 0 || p.Routes == nil {
		return nil
	}
	for bid, releasing := range releasingByBatch {
		var batch store.DNSMoveBatch
		var active []store.DNSProviderMove
		remainingActive := 0
		anySwitched := false
		anyFinishing := false
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			b, err := tx.DNSMoveBatchOf(ctx, bid)
			if err == nil {
				batch = b
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			active, err = tx.DNSProviderMovesActiveInBatch(ctx, bid)
			if err != nil {
				return err
			}
			for i := range active {
				m := active[i]
				if MoveDelegationReachedDestination(m) {
					anySwitched = true
				}
				if m.Phase == store.DNSMoveFinishing {
					anyFinishing = true
				}
				dom := m.Domain
				if deletedDomains[dom] || releasing[dom] || m.Phase == store.DNSMoveReleasing {
					continue
				}
				if done, _ := p.memberCleanupDoneInTx(ctx, tx, m); done {
					continue
				}
				remainingActive++
			}
			return nil
		}); err != nil {
			return err
		}
		if remainingActive > 0 || !anySwitched {
			continue
		}
		batch = backfillBatchFromMembers(batch, active)
		if batch.Zone == "" || batch.FromProvider == "" {
			continue
		}
		// W3: whole-zone Release only switches shared certificates once public
		// delegation confirmed the destination (or Finish already started),
		// matching BatchDelegationConfirmedDestination in the release planner.
		requireCertSwitch := BatchDelegationConfirmedDestination(active) || anyFinishing
		if err := p.checkZoneUnjoinedBeforeEnd(ctx, bid, "", batch, active, releasing, deletedDomains, certs, "release", requireCertSwitch); err != nil {
			return err
		}
	}
	return nil
}

func (p *Publisher) checkZoneUnjoinedBeforeEnd(
	ctx context.Context,
	bid string,
	standaloneDomain string,
	batch store.DNSMoveBatch,
	active []store.DNSProviderMove,
	included map[string]bool,
	deletedDomains map[string]bool,
	certs []revision.PublishCertificate,
	verb string,
	requireCertSwitch bool,
) error {
	isBatch := bid != ""
	providerZones := map[string][]string{}
	providerKinds := map[string]string{}
	if p.Providers != nil {
		if all, err := p.Providers.All(ctx); err == nil {
			for i := range all {
				providerZones[all[i].Name] = all[i].Spec.GetZones()
				providerKinds[all[i].Name] = all[i].Spec.GetProvider()
			}
		}
	}
	excluded := make(map[string]bool, len(active)+len(included)+len(deletedDomains))
	anchorRouteIDs := make([]string, 0, len(active))
	fromZoneID := batch.FromZoneID
	fromKind := batch.FromProviderKind
	for i := range active {
		excluded[strings.ToLower(active[i].Domain)] = true
		if active[i].RouteID != "" {
			anchorRouteIDs = append(anchorRouteIDs, active[i].RouteID)
		}
		if fromZoneID == "" && active[i].FromZoneID != "" {
			fromZoneID = active[i].FromZoneID
		}
		if fromKind == "" && active[i].FromProviderKind != "" {
			fromKind = active[i].FromProviderKind
		}
	}
	for dom := range included {
		excluded[dom] = true
	}
	for dom := range deletedDomains {
		excluded[dom] = true
	}

	editedCertByID := map[string]*resourcev1.DnsCertificate{}
	editedCertByName := map[string]*resourcev1.DnsCertificate{}
	for i := range certs {
		c := certs[i]
		if c.ID != "" {
			editedCertByID[c.ID] = c.After
		}
		if c.Ref.Name != "" {
			editedCertByName[c.Ref.Name] = c.After
		}
	}

	var hold ZoneHoldResult
	var certHold ZoneCertificateHoldResult
	var storedCerts []ZoneCertificate
	var certsUnreadable bool
	var fromReceiptUnreadable bool
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		committed, err := p.Routes(ctx, tx)
		if err != nil {
			return err
		}
		cloudEntries, err := BlockingCloudEntryStates(ctx, tx)
		if err != nil {
			return err
		}
		byDomain := map[string]ZoneCandidateRoute{}
		for routeID, rt := range committed {
			if rt == nil {
				continue
			}
			dom := strings.ToLower(strings.TrimSpace(rt.GetDomain()))
			if dom == "" {
				continue
			}
			pub := rt.GetPublish()
			manual := pub == nil || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED
			cur, has := byDomain[dom]
			if has && (!cur.Manual || manual) {
				continue
			}
			blockReason := cloudEntries[dom]
			byDomain[dom] = ZoneCandidateRoute{
				RouteID:           routeID,
				Domain:            dom,
				Provider:          pub.GetProvider(),
				Way:               pub.GetWay(),
				MoveProvider:      pub.GetMove().GetProvider(),
				HasCloudEntry:     blockReason != CloudEntryNotBlocked,
				CloudEntryCleanup: blockReason == CloudEntryNeedsCleanup,
				Manual:            manual,
			}
		}
		candidates := make([]ZoneCandidateRoute, 0, len(byDomain))
		for _, c := range byDomain {
			candidates = append(candidates, c)
		}
		hold = ClassifyZoneRoutes(ctx, tx, ZoneHoldQuery{
			Zone:             batch.Zone,
			FromProvider:     batch.FromProvider,
			FromProviderKind: fromKind,
			FromZoneID:       fromZoneID,
			ToProvider:       batch.ToProvider,
			FromZones:        providerZones[batch.FromProvider],
			Excluded:         excluded,
			AnchorRouteIDs:   anchorRouteIDs,
			ProviderZones:    providerZones,
			ProviderKinds:    providerKinds,
		}, candidates)
		storedCerts, certsUnreadable = LoadZoneCertificates(ctx, tx)
		if fromZoneID == "" {
			zid, rk, bad := ResolveFromZoneID(ctx, tx, batch.Zone, batch.FromProvider, fromKind, anchorRouteIDs)
			if bad {
				fromReceiptUnreadable = true
			} else {
				if zid != "" {
					fromZoneID = zid
				}
				if rk != "" && fromKind == "" {
					fromKind = rk
				}
			}
		}
		return nil
	}); err != nil {
		hold.RecordsUnreadable = true
	}

	// W5: run ClassifyZoneCertificates outside the read transaction so any
	// ZoneIDOf call never holds a DB transaction open.
	switch {
	case certsUnreadable:
		certHold.Unreadable = true
		certHold.UnreadableCertStore = true
	case fromReceiptUnreadable:
		certHold.Unreadable = true
	case !hold.RecordsUnreadable:
		effectiveCerts := make([]ZoneCertificate, 0, len(storedCerts))
		for i := range storedCerts {
			sc := storedCerts[i]
			if after, ok := editedCertByID[sc.ID]; ok {
				if after == nil {
					continue
				}
				sc.Spec = after
			} else if after, ok := editedCertByName[sc.Name]; ok {
				if after == nil {
					continue
				}
				sc.Spec = after
			}
			effectiveCerts = append(effectiveCerts, sc)
		}
		certHold = ClassifyZoneCertificates(ctx, nil, ZoneCertificateHoldQuery{
			Zone:             batch.Zone,
			FromProvider:     batch.FromProvider,
			FromProviderKind: fromKind,
			FromZoneID:       fromZoneID,
			ToProvider:       batch.ToProvider,
			FromZones:        providerZones[batch.FromProvider],
			ProviderZones:    providerZones,
			ProviderKinds:    providerKinds,
			ZoneIDOf:         p.ZoneIDOf,
		}, effectiveCerts)
	}

	if hold.RecordsUnreadable || certHold.Unreadable {
		actionGerund := "finishing"
		if verb == "release" {
			actionGerund = "releasing"
		}
		msg := fmt.Sprintf("couldn't read DNS receipts for %s to verify the zone before %s. Check the control plane logs and try again", batch.Zone, actionGerund)
		if !hold.RecordsUnreadable && certHold.Unreadable {
			msg = certHold.UnreadableMessage(batch.Zone, actionGerund, AdminCaller(ctx))
		}
		return &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{
				Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_ZONE_RECORDS_UNREADABLE,
				Domain:  standaloneDomain,
				BatchID: bid,
				Zone:    batch.Zone,
			},
			Message: msg,
		}
	}
	leftCount := len(hold.Unjoined) + len(hold.StandaloneMoves) + len(hold.BlockedTunnel) + len(hold.BlockedCloudEntry) + len(hold.BlockedOtherConn)
	if leftCount > 0 {
		fromLabel := cmp.Or(dnsprovider.DisplayName(batch.FromProviderKind), batch.FromProvider)
		toLabel := cmp.Or(dnsprovider.DisplayName(batch.ToProviderKind), batch.ToProvider)
		beVerb, subjectPronoun, stayVerb := "are", "they", "stay"
		if leftCount == 1 {
			beVerb, subjectPronoun, stayVerb = "is", "it", "stays"
		}
		fix := PostSwitchFixSentence(hold, batch.Zone, batch.FromProvider, toLabel, isBatch, leftCount > 1)
		var msg string
		switch {
		case verb == "release":
			msg = fmt.Sprintf("can't release %s's zone move to %s while %s in the zone %s still on %s, as releasing would end the move and close its alert while %s %s offline. %s", batch.Zone, toLabel, otherDomainCount(leftCount), beVerb, fromLabel, subjectPronoun, stayVerb, fix)
		case isBatch:
			msg = fmt.Sprintf("can't finish %s's zone move to %s while %s in the zone %s still on %s. %s", batch.Zone, toLabel, otherDomainCount(leftCount), beVerb, fromLabel, fix)
		default:
			msg = fmt.Sprintf("can't finish %s's move to %s while %s in %s %s still on %s. %s", standaloneDomain, toLabel, otherDomainCount(leftCount), batch.Zone, beVerb, fromLabel, fix)
		}
		return &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{
				Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_UNJOINED_AFTER_SWITCH,
				Domain:  standaloneDomain,
				BatchID: bid,
				Zone:    batch.Zone,
				From:    fromLabel,
				To:      toLabel,
			},
			Message: msg,
		}
	}
	if len(certHold.BlockedMultiZone) > 0 {
		fromLabel := cmp.Or(dnsprovider.DisplayName(batch.FromProviderKind), batch.FromProvider)
		toLabel := cmp.Or(dnsprovider.DisplayName(batch.ToProviderKind), batch.ToProvider)
		return &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{
				Code:    dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_BLOCKED_BY_MULTI_ZONE_CERT,
				Domain:  standaloneDomain,
				BatchID: bid,
				Zone:    batch.Zone,
				From:    fromLabel,
				To:      toLabel,
			},
			Message: fmt.Sprintf("can't %s %s's move to %s because a shared certificate in %s also covers names outside %s. Have an install admin split %s's names into their own certificate first", verb, cmp.Or(standaloneDomain, batch.Zone), toLabel, batch.Zone, batch.Zone, batch.Zone),
		}
	}
	if requireCertSwitch && len(certHold.Moving) > 0 {
		fromLabel := cmp.Or(dnsprovider.DisplayName(batch.FromProviderKind), batch.FromProvider)
		toLabel := cmp.Or(dnsprovider.DisplayName(batch.ToProviderKind), batch.ToProvider)
		certPhrase, beVerb, negVerb := "a shared wildcard certificate", "is", "isn't"
		if len(certHold.Moving) > 1 {
			certPhrase = fmt.Sprintf("%d shared wildcard certificates", len(certHold.Moving))
			beVerb, negVerb = "are", "aren't"
		}
		var code dockwellv1.DnsMoveDetailCode
		var msg string
		switch {
		case verb == "release":
			code = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_WILDCARD_REQUIRES_BATCH
			msg = fmt.Sprintf("can't release %s's zone move to %s while %s in %s %s still on %s. Plan the release again or finish the zone move instead", batch.Zone, toLabel, certPhrase, batch.Zone, beVerb, fromLabel)
		case isBatch:
			code = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_MEMBER_NOT_READY
			msg = fmt.Sprintf("every shared certificate in %s's zone move finishes together, and %s in %s %s updated to %s. Finish the zone move from Traffic path or Domains so every domain and shared certificate switches together", batch.Zone, certPhrase, batch.Zone, negVerb, toLabel)
		default:
			code = dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_BATCH_WILDCARD_REQUIRES_BATCH
			msg = fmt.Sprintf("can't finish %s's move to %s while %s in %s %s still on %s. Move zone %s in Traffic path, or have an install admin update the certificate to %s first", standaloneDomain, toLabel, certPhrase, batch.Zone, beVerb, fromLabel, batch.Zone, toLabel)
		}
		return &revision.DNSMoveRefusal{
			Problem: revision.DNSMoveProblem{
				Code:    code,
				Domain:  standaloneDomain,
				BatchID: bid,
				Zone:    batch.Zone,
				From:    fromLabel,
				To:      toLabel,
			},
			Message: msg,
		}
	}
	return nil
}

// classifyZoneCertsOutsideTx loads committed shared certificates and resolves
// the source zone ID inside a short read transaction, then classifies outside
// the transaction so live ZoneIDOf checks never hold a DB read tx open (W5).
func (p *Publisher) classifyZoneCertsOutsideTx(
	ctx context.Context,
	zone, fromProvider, fromKind, fromZoneID, toProvider string,
	anchorRouteIDs []string,
	serving map[string]*resourcev1.DnsProvider,
) ZoneCertificateHoldResult {
	providerZones := map[string][]string{}
	providerKinds := map[string]string{}
	if p.Providers != nil {
		if all, err := p.Providers.All(ctx); err == nil {
			for i := range all {
				providerZones[all[i].Name] = all[i].Spec.GetZones()
				providerKinds[all[i].Name] = all[i].Spec.GetProvider()
			}
		}
	}
	for name, spec := range serving {
		if spec == nil {
			delete(providerZones, name)
			delete(providerKinds, name)
			continue
		}
		providerZones[name] = spec.GetZones()
		providerKinds[name] = spec.GetProvider()
	}
	var storedCerts []ZoneCertificate
	var certsUnreadable bool
	var recUnreadable bool
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		storedCerts, certsUnreadable = LoadZoneCertificates(ctx, tx)
		if fromZoneID == "" {
			zid, rk, bad := ResolveFromZoneID(ctx, tx, zone, fromProvider, fromKind, anchorRouteIDs)
			if bad {
				recUnreadable = true
			} else {
				if zid != "" {
					fromZoneID = zid
				}
				if rk != "" && fromKind == "" {
					fromKind = rk
				}
			}
		}
		return nil
	}); err != nil {
		return ZoneCertificateHoldResult{Unreadable: true, UnreadableCertStore: true}
	}
	if certsUnreadable {
		return ZoneCertificateHoldResult{Unreadable: true, UnreadableCertStore: true}
	}
	if recUnreadable {
		return ZoneCertificateHoldResult{Unreadable: true}
	}
	return ClassifyZoneCertificates(ctx, nil, ZoneCertificateHoldQuery{
		Zone:             zone,
		FromProvider:     fromProvider,
		FromProviderKind: fromKind,
		FromZoneID:       fromZoneID,
		ToProvider:       toProvider,
		FromZones:        providerZones[fromProvider],
		ProviderZones:    providerZones,
		ProviderKinds:    providerKinds,
		ZoneIDOf:         p.ZoneIDOf,
	}, storedCerts)
}

// checkMovingCertificateEdits guards shared wildcard certificate edits while an
// active non-terminating zone move runs, including certificate-only changes
// (ADR 0138, W4). Deleting a certificate is always allowed, and switching to
// to_provider is allowed once public delegation confirmed the destination (or
// as part of the batch's Finish/Release change).
func (p *Publisher) checkMovingCertificateEdits(
	ctx context.Context,
	certs []revision.PublishCertificate,
	routes []revision.PublishRoute,
	serving map[string]*resourcev1.DnsProvider,
) error {
	if p == nil || p.DB == nil || len(certs) == 0 {
		return nil
	}
	hasWrite := false
	for i := range certs {
		if certs[i].After != nil {
			hasWrite = true
			break
		}
	}
	if !hasWrite {
		return nil
	}

	// U4: exempt only an actual batch Finish (whose own planMoveFinish checks
	// destination confirmation and propagation wait), never a member route
	// deletion or partial/pre-confirmation release. Whole-zone Release after
	// confirmation already satisfies BatchDelegationConfirmedDestination or
	// anyFinishing.
	finishingBatch := map[string]bool{}
	for i := range routes {
		r := &routes[i]
		beforeMove := r.Before.GetPublish().GetMove()
		if beforeMove == nil || beforeMove.GetBatchId() == "" {
			continue
		}
		afterPub := r.After.GetPublish()
		if afterPub != nil && afterPub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT &&
			afterPub.GetMove() == nil && afterPub.GetProvider() == beforeMove.GetProvider() {
			finishingBatch[beforeMove.GetBatchId()] = true
		}
	}

	type activeBatchInfo struct {
		batch        store.DNSMoveBatch
		members      []store.DNSProviderMove
		fromZoneID   string
		fromKind     string
		anyFinishing bool
	}
	var activeBatches []activeBatchInfo
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		batches, err := tx.DNSMoveBatchesActive(ctx)
		if err != nil {
			return err
		}
		for i := range batches {
			b := batches[i]
			members, merr := tx.DNSProviderMovesActiveInBatch(ctx, b.ID)
			if merr != nil {
				return merr
			}
			if len(members) == 0 {
				continue
			}
			terminating := false
			anyFinishing := false
			fromZoneID := b.FromZoneID
			fromKind := b.FromProviderKind
			var anchorIDs []string
			for j := range members {
				m := members[j]
				if m.Phase == store.DNSMoveCancelling || m.Phase == store.DNSMoveReleasing {
					terminating = true
					break
				}
				if m.Phase == store.DNSMoveFinishing {
					anyFinishing = true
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
			b = backfillBatchFromMembers(b, members)
			if b.Zone == "" || b.FromProvider == "" {
				continue
			}
			activeBatches = append(activeBatches, activeBatchInfo{
				batch:        b,
				members:      members,
				fromZoneID:   cmp.Or(fromZoneID, b.FromZoneID),
				fromKind:     cmp.Or(fromKind, b.FromProviderKind),
				anyFinishing: anyFinishing,
			})
		}
		return nil
	}); err != nil {
		return err
	}
	if len(activeBatches) == 0 {
		return nil
	}

	providerZones := map[string][]string{}
	providerKinds := map[string]string{}
	if p.Providers != nil {
		if all, err := p.Providers.All(ctx); err == nil {
			for i := range all {
				providerZones[all[i].Name] = all[i].Spec.GetZones()
				providerKinds[all[i].Name] = all[i].Spec.GetProvider()
			}
		}
	}
	for name, spec := range serving {
		if spec == nil {
			delete(providerZones, name)
			delete(providerKinds, name)
			continue
		}
		providerZones[name] = spec.GetZones()
		providerKinds[name] = spec.GetProvider()
	}

	countZoneCoverage := func(spec *resourcev1.DnsCertificate, zone string) (inZone, outsideZone int) {
		prov := strings.TrimSpace(spec.GetDnsProvider())
		pZones := providerZones[prov]
		for _, n := range spec.GetDomains() {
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
		return inZone, outsideZone
	}

	for i := range activeBatches {
		ab := activeBatches[i]
		b := ab.batch
		fromLabel := cmp.Or(dnsprovider.DisplayName(ab.fromKind), b.FromProvider)
		toLabel := cmp.Or(dnsprovider.DisplayName(b.ToProviderKind), b.ToProvider)
		q := ZoneCertificateHoldQuery{
			Zone:             b.Zone,
			FromProvider:     b.FromProvider,
			FromProviderKind: ab.fromKind,
			FromZoneID:       ab.fromZoneID,
			ToProvider:       b.ToProvider,
			FromZones:        providerZones[b.FromProvider],
			ProviderZones:    providerZones,
			ProviderKinds:    providerKinds,
			ZoneIDOf:         p.ZoneIDOf,
		}
		for j := range certs {
			pc := certs[j]
			if pc.After == nil {
				continue
			}
			wasMoving := false
			if pc.Before != nil {
				beforeHold := ClassifyZoneCertificates(ctx, nil, q, []ZoneCertificate{{
					ID: pc.ID, Scope: pc.Ref.Scope, Name: pc.Ref.Name, Spec: pc.Before,
				}})
				wasMoving = len(beforeHold.Moving) > 0
			}
			if wasMoving {
				inZone, outsideZone := countZoneCoverage(pc.After, b.Zone)
				if inZone > 0 && outsideZone > 0 {
					return fmt.Errorf("shared certificate %s can't cover names outside %s while %s's zone move to %s is active, because multi-zone certificates can't hand off renewals or finish with the zone. Put names for other zones in a separate certificate, or finish or cancel %s's zone move first", pc.Ref.Name, b.Zone, b.Zone, toLabel, b.Zone)
				}
				if inZone == 0 {
					return fmt.Errorf("shared certificate %s can't move off %s while %s's zone move to %s is active. Delete the certificate, or finish or cancel %s's zone move first", pc.Ref.Name, b.Zone, b.Zone, toLabel, b.Zone)
				}
				beforeProv := strings.TrimSpace(pc.Before.GetDnsProvider())
				afterProv := strings.TrimSpace(pc.After.GetDnsProvider())
				if afterProv != beforeProv {
					if afterProv == b.ToProvider {
						if !BatchDelegationConfirmedDestination(ab.members) && !ab.anyFinishing && !finishingBatch[b.ID] {
							return fmt.Errorf("shared certificate %s can't switch to %s before public DNS confirms %s for %s, as renewals would fail while public DNS still points at %s. Wait for public DNS to confirm %s, or let Finish switch the certificate with the zone move", pc.Ref.Name, toLabel, toLabel, b.Zone, fromLabel, toLabel)
						}
						if zones := providerZones[b.ToProvider]; len(zones) > 0 && certificate.Outside(pc.After.GetDomains(), zones) != "" {
							return fmt.Errorf("shared certificate %s names a domain outside %s's zones, so it can't switch to %s", pc.Ref.Name, toLabel, toLabel)
						}
					} else {
						return fmt.Errorf("shared certificate %s can't switch to %s while %s's zone move to %s is active. Finish or cancel %s's zone move first", pc.Ref.Name, afterProv, b.Zone, toLabel, b.Zone)
					}
				}
				continue
			}
			afterHold := ClassifyZoneCertificates(ctx, nil, q, []ZoneCertificate{{
				ID: pc.ID, Scope: pc.Ref.Scope, Name: pc.Ref.Name, Spec: pc.After,
			}})
			if len(afterHold.BlockedMultiZone) > 0 {
				return fmt.Errorf("shared certificate %s can't cover names in %s together with names outside %s while %s's zone move to %s is active. Put %s's names in their own certificate, or finish or cancel %s's zone move first", pc.Ref.Name, b.Zone, b.Zone, b.Zone, toLabel, b.Zone, b.Zone)
			}
		}
	}
	return nil
}
