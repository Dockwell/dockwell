// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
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
		if !ok || nsFinding.subjectName != "ns.test" || !nsFinding.since.Equal(dayAgo) || nsFinding.subjectID != "dmb_ns" || nsFinding.path != "/domains?batch=dmb_ns" {
			t.Fatalf("batch nameservers finding = %+v", nsFinding)
		}
		mixedFinding, ok := byThing["dns-move-stalled:batch:dmb_mixed:destination"]
		if !ok || mixedFinding.subjectID != "dmb_mixed" || mixedFinding.path != "/domains?batch=dmb_mixed" ||
			mixedFinding.facts.Variant != "dns_move_batch_destination" || mixedFinding.facts.Server != "b.mixed.test" ||
			!strings.Contains(mixedFinding.title, "b.mixed.test") {
			t.Fatalf("mixed batch should stall on destination naming blocking domain: %+v", mixedFinding)
		}
		if _, ok := byThing["dns-move-stalled:batch:dmb_hold:finish"]; ok {
			t.Fatalf("hold batch opened premature finish stall while one member is delegated: %+v", byThing)
		}
		finFinding, ok := byThing["dns-move-stalled:batch:dmb_fin:finish"]
		if !ok || finFinding.subjectName != "fin.test" || !finFinding.since.Equal(dayAgo) || finFinding.subjectID != "dmb_fin" || finFinding.path != "/domains?batch=dmb_fin" {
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

// Z1 & Z5: neither a batch nor a standalone move prompts Copy nameservers while
// another Dockwell domain on from_provider sits outside the move in that zone
// (unjoined direct route, tunnel, or active cloud entry). A manual-DNS route
// doesn't hold the batch alert.
func TestDNSMoveAlertsHoldNameserversForUnjoinedAndSiblings(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		dayAgo := now.Add(-25 * time.Hour)
		checked := now.Add(-30 * time.Second)

		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := incidentTestChange(ctx, tx, "chg_seed", store.ChangeApplied, dayAgo); err != nil {
				return err
			}
			provSpec, err := proto.Marshal(&resourcev1.DnsProvider{
				Provider: "cloudflare",
				Zones:    []string{"unjoined.test", "tunnel.test", "cloud.test", "sib.test", "manual.test"},
			})
			if err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "dns_cf", Kind: string(dnsprovider.Kind), Scope: "org_1", Name: "cloudflare", Change: "chg_seed", At: dayAgo, Spec: provSpec,
			}); err != nil {
				return err
			}
			addRoute := func(id, name, domain string, pub *resourcev1.RoutePublish) error {
				raw, err := proto.Marshal(&resourcev1.Route{Domain: domain, Path: "/", Service: "web", Publish: pub})
				if err != nil {
					return err
				}
				_, err = tx.AddRevision(ctx, store.NewRevision{
					ID: id, Kind: string(route.Kind), Scope: "env_1", Name: name, Change: "chg_seed", At: dayAgo, Spec: raw,
				})
				return err
			}
			direct := &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS}
			tunnel := &resourcev1.RoutePublish{Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, Tunnel: "tun_1"}
			front := &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT}
			for _, tc := range []struct {
				id, name, domain string
				pub              *resourcev1.RoutePublish
			}{
				{"rt_u1", "u1", "app.unjoined.test", direct},
				{"rt_u2", "u2", "blog.unjoined.test", direct},
				{"rt_t1", "t1", "app.tunnel.test", direct},
				{"rt_t2", "t2", "tun.tunnel.test", tunnel},
				{"rt_c1", "c1", "app.cloud.test", direct},
				{"rt_c2", "c2", "entry.cloud.test", direct},
				{"rt_s1", "s1", "solo.sib.test", direct},
				{"rt_s2", "s2", "peer.sib.test", direct},
				{"rt_m1", "m1", "app.manual.test", direct},
				{"rt_m2", "m2", "legacy.manual.test", front},
			} {
				if err := addRoute(tc.id, tc.name, tc.domain, tc.pub); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutCloudAsset(ctx, store.CloudAsset{
				ResourceID: "cld_entry_1", ChangeID: "chg_seed", Kind: string(cloud.EntryKind), Name: "entry.cloud.test", State: "ready",
			}); err != nil {
				return err
			}
			for _, b := range []store.DNSMoveBatch{
				{ID: "dmb_unjoined", Zone: "unjoined.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_tunnel", Zone: "tunnel.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_cloud", Zone: "cloud.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_manual", Zone: "manual.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
			} {
				if err := tx.PutDNSMoveBatch(ctx, b); err != nil {
					return err
				}
			}
			for _, m := range []store.DNSProviderMove{
				{Domain: "app.unjoined.test", RouteID: "rt_u1", BatchID: "dmb_unjoined", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "unjoined.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
				{Domain: "app.tunnel.test", RouteID: "rt_t1", BatchID: "dmb_tunnel", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "tunnel.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
				{Domain: "app.cloud.test", RouteID: "rt_c1", BatchID: "dmb_cloud", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "cloud.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
				{Domain: "solo.sib.test", RouteID: "rt_s1", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "sib.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
				{Domain: "app.manual.test", RouteID: "rt_m1", BatchID: "dmb_manual", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "manual.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
			} {
				if err := tx.PutDNSProviderMove(ctx, m); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		e := &Evaluator{DB: db, Now: func() time.Time { return now }}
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
		for _, bad := range []string{
			"dns-move-stalled:batch:dmb_unjoined:nameservers",
			"dns-move-stalled:batch:dmb_tunnel:nameservers",
			"dns-move-stalled:batch:dmb_cloud:nameservers",
			"dns-move-stalled:solo.sib.test:nameservers",
		} {
			if _, exists := byThing[bad]; exists {
				t.Fatalf("unexpected nameservers alert %s while zone holds blockers: %+v", bad, byThing)
			}
		}
		u := byThing["dns-move-stalled:batch:dmb_unjoined:unjoined"]
		if u.facts.Variant != "dns_move_unjoined" || u.path != "/domains?batch=dmb_unjoined" || strings.Contains(u.detail, "Copy nameservers") {
			t.Fatalf("unjoined batch alert = %+v", u)
		}
		tun := byThing["dns-move-stalled:batch:dmb_tunnel:unjoined"]
		if tun.facts.Variant != "dns_move_zone_blocked" || strings.Contains(tun.detail, "Copy nameservers") {
			t.Fatalf("tunnel-blocked batch alert = %+v", tun)
		}
		cld := byThing["dns-move-stalled:batch:dmb_cloud:unjoined"]
		if cld.facts.Variant != "dns_move_zone_blocked" || strings.Contains(cld.detail, "Copy nameservers") {
			t.Fatalf("cloud-entry-blocked batch alert = %+v", cld)
		}
		sib := byThing["dns-move-stalled:solo.sib.test:unjoined"]
		if sib.facts.Variant != "dns_move_standalone_siblings" || sib.path != "/domains?traffic=solo.sib.test" || strings.Contains(sib.detail, "Copy nameservers") {
			t.Fatalf("standalone sibling alert = %+v", sib)
		}
		man := byThing["dns-move-stalled:batch:dmb_manual:nameservers"]
		if man.facts.Variant != "dns_move_nameservers" || man.path != "/domains?batch=dmb_manual" {
			t.Fatalf("manual-only sibling should not block batch nameservers alert: %+v", man)
		}
	})
}
