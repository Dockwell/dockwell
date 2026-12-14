// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// ADR 0138, section 8: a move that waits on a person or a failure opens its
// alert from when it began to wait, one per domain and what it waits on, so a
// restart doesn't restart the count and the alert ends as the move goes on. A
// provider visitors may reach that doesn't answer opens one per side, and a
// move whose checks stopped says nothing either way.
func TestDNSMoveAlertsFromTheMoveRows(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		dayAgo, hourAgo, stale := now.Add(-25*time.Hour), now.Add(-time.Hour), now.Add(-time.Hour)
		checked := now.Add(-30 * time.Second)
		move := func(domain, phase, waiting string, since *time.Time, gaps ...store.DNSMoveGap) store.DNSProviderMove {
			return store.DNSProviderMove{
				Domain: domain, RouteID: "rte_" + strings.Split(domain, ".")[0], Phase: phase,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner",
				StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: waiting, WaitingSince: since, Gaps: gaps,
			}
		}
		gap := store.DNSMoveGap{
			Side: store.DNSMoveSource, Provider: "cloudflare", Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS.String(),
			Nameserver: "ada.ns.cloudflare.com", RecordType: "A", Address: "203.0.113.10", ServerID: "srv_1",
		}
		staleRow := move("stale.example.com", store.DNSMoveDualPublished, publish.WaitingNameservers, &dayAgo, gap)
		staleRow.CheckedAt = &stale
		full := gap
		full.Full, full.Code, full.Address, full.ServerID = true, dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_UNREACHABLE.String(), "", ""
		propagating := move("split.example.com", store.DNSMoveDualPublished, publish.WaitingPropagation, &dayAgo)
		propagating.QuietSeconds = int64((48 * time.Hour).Seconds())
		returning := move("return.example.com", store.DNSMoveDualPublished, publish.WaitingReturn, &dayAgo)
		returning.QuietSeconds = int64(time.Hour.Seconds())
		returning.CancelQuietSeconds = int64((48 * time.Hour).Seconds())
		cantRead := move("blind.example.com", store.DNSMoveDualPublished, publish.WaitingCantRead, &hourAgo)
		rows := []store.DNSProviderMove{
			move("ns.example.com", store.DNSMoveDualPublished, publish.WaitingNameservers, &dayAgo),
			move("down.example.com", store.DNSMoveDualPublished, "", nil, full),
			propagating,
			returning,
			cantRead,
			move("fresh.example.com", store.DNSMoveVerified, publish.WaitingFinish, &hourAgo),
			move("quiet.example.com", store.DNSMoveVerified, "", nil),
			move("gap.example.com", store.DNSMoveDualPublished, "", nil, gap),
			staleRow,
			move("done.example.com", store.DNSMoveFinished, publish.WaitingFinish, &dayAgo, gap),
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for i := range rows {
				if err := tx.PutDNSProviderMove(ctx, rows[i]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e := &Evaluator{DB: db, Now: func() time.Time { return now.Add(-time.Hour) }}
		e.init()
		s := &signals{e: e, now: now}

		stalled, err := s.movesStalled(ctx)
		if err != nil {
			t.Fatal(err)
		}
		things := map[string]finding{}
		for _, f := range stalled {
			things[f.thing] = f
		}
		// A2, N5: propagation and return count only once their quiet period ran out;
		// A6: a stale row says nothing either way; N8: cant_read never names Copy nameservers.
		if len(stalled) != 6 || things["dns-move-stalled:ns.example.com:nameservers"].since != dayAgo ||
			things["dns-move-stalled:fresh.example.com:finish"].facts.Variant != "dns_move_finish" ||
			!things["dns-move-stalled:split.example.com:propagation"].since.Equal(dayAgo.Add(48*time.Hour)) ||
			!things["dns-move-stalled:return.example.com:return"].since.Equal(dayAgo.Add(48*time.Hour)) ||
			things["dns-move-stalled:blind.example.com:cant_read"].facts.Variant != "dns_move_cant_read" ||
			strings.Contains(things["dns-move-stalled:blind.example.com:cant_read"].detail, "Copy nameservers") ||
			things["dns-move-stalled:stale.example.com:"].verdict != unknown || !things["dns-move-stalled:stale.example.com:"].prefix {
			t.Fatalf("stalled moves = %+v", stalled)
		}
		ns := things["dns-move-stalled:ns.example.com:nameservers"]
		if ns.facts.Where != "Hetzner" || ns.path != "/domains?traffic=ns.example.com" || !strings.Contains(ns.title, "nameservers to point at Hetzner") {
			t.Fatalf("the nameservers alert says %+v", ns)
		}
		rule := rule{id: "alr_stalled", name: "dns-move-stalled", spec: &resourcev1.AlertRule{
			Condition: resourcev1.AlertRule_CONDITION_DNS_MOVE_STALLED, Duration: alert.FormatDuration(alert.DNSMoveStalledFor),
		}}
		opens, _ := e.judge(rule, stalled, nil, now, false)
		if len(opens) != 1 || opens[0].SubjectName != "ns.example.com" {
			t.Fatalf("a day of waiting opens one alert, an hour none, propagation within its quiet period none: %+v", opens)
		}
		// The registrar switched: the move waits on nothing, so its alert ends now.
		_, resolves := e.judge(rule, nil, opens, now.Add(time.Minute), false)
		if len(resolves) != 1 {
			t.Fatalf("the alert of a move that went on stays open: %+v", resolves)
		}

		// A4: a partial gap holds the warning rule, a full one the critical.
		verdicts := map[string]verdict{}
		for _, full := range []bool{true, false} {
			uncovered, err := s.movesUncovered(ctx, full)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range uncovered {
				verdicts[f.thing] = f.verdict
				switch f.thing {
				case "dns-move-partial:gap.example.com:source":
					if f.facts.Variant != "dns_move_source_partial" || f.facts.Where != "Cloudflare" || f.serverID != "srv_1" ||
						!strings.Contains(f.detail, "ada.ns.cloudflare.com lacks 203.0.113.10") || !strings.Contains(f.detail, "Check the records at Cloudflare.") {
						t.Fatalf("the partial gap alert says %+v", f)
					}
				case "dns-move-gap:down.example.com:source":
					if f.facts.Variant != "dns_move_source_gap" || f.title != "Cloudflare doesn't answer for down.example.com" ||
						strings.Contains(f.detail, "Check the records") {
						t.Fatalf("the full gap alert says %+v", f)
					}
				}
			}
		}
		// N2: a full gap reads unknown for the partial rule (not fine), so it keeps
		// any pending partial clock without opening a warning on a steady outage.
		if verdicts["dns-move-partial:gap.example.com:source"] != holds || verdicts["dns-move-gap:gap.example.com:source"] != fine ||
			verdicts["dns-move-gap:down.example.com:source"] != holds || verdicts["dns-move-partial:down.example.com:source"] != unknown ||
			verdicts["dns-move-gap:gap.example.com:destination"] != fine ||
			verdicts["dns-move-gap:ns.example.com:source"] != fine || verdicts["dns-move-gap:stale.example.com:source"] != unknown {
			t.Fatalf("gap verdicts = %v", verdicts)
		}
		if _, ok := verdicts["dns-move-gap:done.example.com:source"]; ok {
			t.Fatal("a finished move's gap still counts")
		}
	})
}

// ADR 0138, section 8, part c: a zone move batch raises ONE stall alert for the
// whole batch (subject = zone, thing = dns-move-stalled:batch:<id>:<waiting>),
// suppresses premature nameservers/finish waits while any member is still in an
// earlier phase, and keeps coverage/partial alerts per domain and side.
func TestDNSMoveBatchAlertsAggregate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		earlier := now.Add(-30 * time.Hour)
		dayAgo := now.Add(-25 * time.Hour)
		stale := now.Add(-time.Hour)
		checked := now.Add(-30 * time.Second)

		mkMove := func(batchID, domain, phase, waiting string, since *time.Time, gaps ...store.DNSMoveGap) store.DNSProviderMove {
			return store.DNSProviderMove{
				Domain: domain, RouteID: "rte_" + strings.Split(domain, ".")[0], Phase: phase, BatchID: batchID,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner",
				StartedAt: earlier, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: waiting, WaitingSince: since, Gaps: gaps,
			}
		}
		gap := store.DNSMoveGap{
			Side: store.DNSMoveDestination, Provider: "hetzner", Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_MISSING_ADDRESS.String(),
			Nameserver: "hydrogen.ns.hetzner.com", RecordType: "A", Address: "203.0.113.10", ServerID: "srv_1",
		}
		staleA := mkMove("dmb_stale", "s1.stale.test", store.DNSMoveDualPublished, publish.WaitingNameservers, &dayAgo)
		staleB := mkMove("dmb_stale", "s2.stale.test", store.DNSMoveDualPublished, publish.WaitingNameservers, &dayAgo)
		staleA.CheckedAt, staleB.CheckedAt = &stale, &stale

		batches := []store.DNSMoveBatch{
			{ID: "dmb_ns", Zone: "ns.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: earlier, UpdatedAt: checked},
			{ID: "dmb_mixed", Zone: "mixed.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: earlier, UpdatedAt: checked},
			{ID: "dmb_hold", Zone: "hold.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: earlier, UpdatedAt: checked},
			{ID: "dmb_fin", Zone: "fin.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: earlier, UpdatedAt: checked},
			{ID: "dmb_stale", Zone: "stale.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: earlier, UpdatedAt: checked},
		}
		rows := []store.DNSProviderMove{
			// 1. Both dual_published waiting on nameservers -> ONE batch nameservers alert using latest member clock (dayAgo).
			mkMove("dmb_ns", "a.ns.test", store.DNSMoveDualPublished, publish.WaitingNameservers, &earlier),
			mkMove("dmb_ns", "b.ns.test", store.DNSMoveDualPublished, publish.WaitingNameservers, &dayAgo),
			// 2. One dual_published, one planned waiting on destination -> ONE batch destination alert (NOT nameservers).
			mkMove("dmb_mixed", "a.mixed.test", store.DNSMoveDualPublished, publish.WaitingNameservers, &earlier),
			mkMove("dmb_mixed", "b.mixed.test", store.DNSMovePlanned, publish.WaitingDestination, &dayAgo),
			// 3. One verified (finish), one delegated with gap -> NO premature finish alert; gap alert stays per-domain!
			mkMove("dmb_hold", "a.hold.test", store.DNSMoveVerified, publish.WaitingFinish, &earlier),
			mkMove("dmb_hold", "b.hold.test", store.DNSMoveDelegated, "", nil, gap),
			// 4. Both verified waiting on finish -> ONE batch finish alert using latest clock (dayAgo).
			mkMove("dmb_fin", "a.fin.test", store.DNSMoveVerified, publish.WaitingFinish, &earlier),
			mkMove("dmb_fin", "b.fin.test", store.DNSMoveVerified, publish.WaitingFinish, &dayAgo),
			// 5. All members stale -> ONE unknown batch finding holding open alerts.
			staleA,
			staleB,
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for i := range batches {
				if err := tx.PutDNSMoveBatch(ctx, batches[i]); err != nil {
					return err
				}
			}
			for i := range rows {
				if err := tx.PutDNSProviderMove(ctx, rows[i]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		e := &Evaluator{DB: db, Now: func() time.Time { return now.Add(-time.Hour) }}
		e.init()
		s := &signals{e: e, now: now}

		stalled, err := s.movesStalled(ctx)
		if err != nil {
			t.Fatal(err)
		}
		byThing := map[string]finding{}
		for _, f := range stalled {
			byThing[f.thing] = f
		}
		if len(stalled) != 4 {
			t.Fatalf("expected 4 batch stall findings (ns, mixed->destination, fin, stale->unknown), got %d: %+v", len(stalled), stalled)
		}
		nsFinding, ok := byThing["dns-move-stalled:batch:dmb_ns:nameservers"]
		if !ok || nsFinding.subjectName != "ns.test" || !nsFinding.since.Equal(dayAgo) || nsFinding.subjectID != "a.ns.test" {
			t.Fatalf("batch nameservers finding = %+v", nsFinding)
		}
		if _, ok := byThing["dns-move-stalled:batch:dmb_mixed:destination"]; !ok {
			t.Fatalf("mixed batch should stall on destination, not nameservers: %+v", byThing)
		}
		if _, ok := byThing["dns-move-stalled:batch:dmb_hold:finish"]; ok {
			t.Fatalf("hold batch opened premature finish stall while one member is delegated: %+v", byThing)
		}
		finFinding, ok := byThing["dns-move-stalled:batch:dmb_fin:finish"]
		if !ok || finFinding.subjectName != "fin.test" || !finFinding.since.Equal(dayAgo) {
			t.Fatalf("batch finish finding = %+v", finFinding)
		}
		staleFinding, ok := byThing["dns-move-stalled:batch:dmb_stale:"]
		if !ok || staleFinding.verdict != unknown || !staleFinding.prefix {
			t.Fatalf("stale batch finding = %+v", staleFinding)
		}

		// Coverage/partial alerts remain per domain and side!
		partial, err := s.movesUncovered(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		var sawBPartial, sawAPartial bool
		for _, f := range partial {
			if f.thing == "dns-move-partial:b.hold.test:destination" && f.verdict == holds {
				sawBPartial = true
			}
			if f.thing == "dns-move-partial:a.hold.test:destination" && f.verdict == holds {
				sawAPartial = true
			}
		}
		if !sawBPartial || sawAPartial {
			t.Fatalf("per-domain partial gap alerts wrong: sawB=%v sawA=%v (%+v)", sawBPartial, sawAPartial, partial)
		}
	})
}
