// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"errors"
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
				Zones:    []string{"unjoined.test", "tunnel.test", "cloud.test", "readycloud.test", "sib.test", "manual.test"},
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
				{"rt_rc1", "rc1", "app.readycloud.test", direct},
				{"rt_rc2", "rc2", "entry.readycloud.test", direct},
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
			// In-transition cloud entry blocks; ready cloud entry with IPv4+Marker is joinable (part e).
			if err := tx.PutCloudAsset(ctx, store.CloudAsset{
				ResourceID: "cld_entry_1", ChangeID: "chg_seed", Kind: string(cloud.EntryKind), Name: "entry.cloud.test", State: "switching",
			}); err != nil {
				return err
			}
			if err := tx.PutCloudAsset(ctx, store.CloudAsset{
				ResourceID: "cld_entry_2", ChangeID: "chg_seed", Kind: string(cloud.EntryKind), Name: "entry.readycloud.test",
				Marker: "dw-ready-1", IPv4: "198.51.100.55", State: "ready",
			}); err != nil {
				return err
			}
			for _, b := range []store.DNSMoveBatch{
				{ID: "dmb_unjoined", Zone: "unjoined.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_tunnel", Zone: "tunnel.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_cloud", Zone: "cloud.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_readycloud", Zone: "readycloud.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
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
				{Domain: "app.readycloud.test", RouteID: "rt_rc1", BatchID: "dmb_readycloud", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "readycloud.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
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
			"dns-move-stalled:batch:dmb_readycloud:nameservers",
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
		rcld := byThing["dns-move-stalled:batch:dmb_readycloud:unjoined"]
		if rcld.facts.Variant != "dns_move_unjoined" || strings.Contains(rcld.detail, "Copy nameservers") {
			t.Fatalf("ready cloud-entry sibling should be joinable (dns_move_unjoined), got %+v", rcld)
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

// Y1 & Y2: a route on a second DNS connection to the same source zone ID holds
// the batch nameservers alert (while a separate account's copy with a different
// zone ID does not), and after any member verifies, an unjoined domain left on
// the source zone suppresses dns_move_finish and opens an immediate critical
// coverage alert that resolves once the domain joins or is removed.
func TestDNSMoveAlertsSecondConnectionAndPostSwitchUnjoined(t *testing.T) {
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
			addProv := func(id, name string, zones []string) error {
				raw, err := proto.Marshal(&resourcev1.DnsProvider{Provider: "cloudflare", Zones: zones})
				if err != nil {
					return err
				}
				_, err = tx.AddRevision(ctx, store.NewRevision{
					ID: id, Kind: string(dnsprovider.Kind), Scope: "org_1", Name: name, Change: "chg_seed", At: dayAgo, Spec: raw,
				})
				return err
			}
			for _, p := range []struct {
				id, name string
				zones    []string
			}{
				{"dns_cf", "cloudflare", []string{"otherconn.test", "diffacc.test", "postswitch.test"}},
				{"dns_cfb", "cloudflare-b", []string{"otherconn.test"}},
				{"dns_cfc", "cloudflare-other", []string{"diffacc.test"}},
			} {
				if err := addProv(p.id, p.name, p.zones); err != nil {
					return err
				}
			}
			addRoute := func(id, name, domain, prov string) error {
				raw, err := proto.Marshal(&resourcev1.Route{
					Domain: domain, Path: "/", Service: "web",
					Publish: &resourcev1.RoutePublish{Provider: prov, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				})
				if err != nil {
					return err
				}
				_, err = tx.AddRevision(ctx, store.NewRevision{
					ID: id, Kind: string(route.Kind), Scope: "env_1", Name: name, Change: "chg_seed", At: dayAgo, Spec: raw,
				})
				return err
			}
			for _, rt := range []struct{ id, name, domain, prov string }{
				{"rt_oc1", "oc1", "app.otherconn.test", "cloudflare"},
				{"rt_oc2", "oc2", "blog.otherconn.test", "cloudflare-b"},
				{"rt_da1", "da1", "app.diffacc.test", "cloudflare"},
				{"rt_da2", "da2", "copy.diffacc.test", "cloudflare-other"},
				{"rt_ps1", "ps1", "app.postswitch.test", "cloudflare"},
				{"rt_ps2", "ps2", "late.postswitch.test", "cloudflare"},
			} {
				if err := addRoute(rt.id, rt.name, rt.domain, rt.prov); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, rec := range []store.CloudflareRecord{
				{ID: "rec_1", RouteID: "rt_oc1", Provider: "cloudflare", ProviderKind: "cloudflare", Zone: "otherconn.test", ZoneID: "z_oc_live", ServerID: "srv_1", Type: "A", Name: "app.otherconn.test", Content: "203.0.113.10", CreatedAt: dayAgo},
				{ID: "rec_2", RouteID: "rt_oc2", Provider: "cloudflare-b", ProviderKind: "cloudflare", Zone: "otherconn.test", ZoneID: "z_oc_live", ServerID: "srv_1", Type: "A", Name: "blog.otherconn.test", Content: "203.0.113.10", CreatedAt: dayAgo},
				{ID: "rec_3", RouteID: "rt_da1", Provider: "cloudflare", ProviderKind: "cloudflare", Zone: "diffacc.test", ZoneID: "z_da_live", ServerID: "srv_1", Type: "A", Name: "app.diffacc.test", Content: "203.0.113.10", CreatedAt: dayAgo},
				{ID: "rec_4", RouteID: "rt_da2", Provider: "cloudflare-other", ProviderKind: "cloudflare", Zone: "diffacc.test", ZoneID: "z_da_other", ServerID: "srv_1", Type: "A", Name: "copy.diffacc.test", Content: "203.0.113.10", CreatedAt: dayAgo},
			} {
				if err := tx.PutCloudflareRecord(ctx, rec); err != nil {
					return err
				}
			}
			for _, b := range []store.DNSMoveBatch{
				{ID: "dmb_oc", Zone: "otherconn.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZoneID: "z_oc_live", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_da", Zone: "diffacc.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZoneID: "z_da_live", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_ps", Zone: "postswitch.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZoneID: "z_ps_live", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
			} {
				if err := tx.PutDNSMoveBatch(ctx, b); err != nil {
					return err
				}
			}
			for _, m := range []store.DNSProviderMove{
				{Domain: "app.otherconn.test", RouteID: "rt_oc1", BatchID: "dmb_oc", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "otherconn.test", FromZoneID: "z_oc_live", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
				{Domain: "app.diffacc.test", RouteID: "rt_da1", BatchID: "dmb_da", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "diffacc.test", FromZoneID: "z_da_live", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo},
				{Domain: "app.postswitch.test", RouteID: "rt_ps1", BatchID: "dmb_ps", Phase: store.DNSMoveVerified, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "postswitch.test", FromZoneID: "z_ps_live", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, DelegatedAt: &dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingFinish, WaitingSince: &dayAgo},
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
		// Y1: same zone ID via cloudflare-b holds nameservers under dns_move_zone_other_connection.
		if _, ok := byThing["dns-move-stalled:batch:dmb_oc:nameservers"]; ok {
			t.Fatalf("Y1 batch with second connection on same zone ID must not prompt nameservers: %+v", byThing)
		}
		oc := byThing["dns-move-stalled:batch:dmb_oc:unjoined"]
		if oc.facts.Variant != "dns_move_zone_other_connection" || oc.facts.Server != "blog.otherconn.test" || !strings.Contains(oc.detail, "cloudflare-b") {
			t.Fatalf("Y1 other-connection batch alert = %+v", oc)
		}
		// Y1: different zone ID (separate account) does NOT hold nameservers.
		da := byThing["dns-move-stalled:batch:dmb_da:nameservers"]
		if da.facts.Variant != "dns_move_nameservers" {
			t.Fatalf("Y1 separate account with different zone ID should still prompt nameservers: %+v", byThing)
		}
		// Y2: post-switch unjoined domain suppresses dns_move_finish and emits dns_move_unjoined_after_switch.
		if _, ok := byThing["dns-move-stalled:batch:dmb_ps:finish"]; ok {
			t.Fatalf("Y2 verified batch with unjoined domain must not emit dns_move_finish: %+v", byThing)
		}
		ps := byThing["dns-move-stalled:batch:dmb_ps:unjoined_after_switch"]
		if ps.facts.Variant != "dns_move_unjoined_after_switch" || ps.facts.Server != "late.postswitch.test" || ps.subjectID != "dmb_ps" || ps.path != "/domains?batch=dmb_ps" {
			t.Fatalf("Y2 post-switch stalled finding = %+v", ps)
		}

		// Y2: critical DNS_MOVE_COVERAGE fires immediately for the unjoined domain, then resolves once joined.
		uncovered, err := s.movesUncovered(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		var gapFinding *finding
		for i := range uncovered {
			if uncovered[i].thing == "dns-move-gap:batch:dmb_ps:unjoined" {
				gapFinding = &uncovered[i]
				break
			}
		}
		if gapFinding == nil || gapFinding.verdict != holds || gapFinding.facts.Variant != "dns_move_unjoined_after_switch" || gapFinding.subjectID != "dmb_ps" {
			t.Fatalf("Y2 post-switch coverage finding = %+v", gapFinding)
		}

		// Join late.postswitch.test into dmb_ps -> coverage finding resolves to fine.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "late.postswitch.test", RouteID: "rt_ps2", BatchID: "dmb_ps", Phase: store.DNSMovePlanned,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "postswitch.test", FromZoneID: "z_ps_live",
				ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: now, CheckedAt: &checked, UpdatedAt: checked,
			})
		}); err != nil {
			t.Fatal(err)
		}
		uncoveredAfter, err := s.movesUncovered(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		var gapAfter *finding
		for i := range uncoveredAfter {
			if uncoveredAfter[i].thing == "dns-move-gap:batch:dmb_ps:unjoined" {
				gapAfter = &uncoveredAfter[i]
				break
			}
		}
		if gapAfter == nil || gapAfter.verdict != fine {
			t.Fatalf("Y2 post-switch coverage finding after JOIN should resolve to fine: %+v", gapAfter)
		}
	})
}

// X1, X3, X4, X5, X7b:
// - X1: delegation waits and other-side gaps never tell channels to "Copy nameservers" while the zone is held.
// - X3: post-switch alert opens as soon as delegation reaches the destination (split/delegated), naming the stranded domain.
// - X4: standalone moves get the same post-switch coverage and stall alerts.
// - X5: non-joinable post-switch blockers never say "Add it to ... move".
// - X7b: an unreadable/corrupt route spec fails closed instead of skipping.
func TestDNSMoveAlertsHeldDelegationOtherGapEarlySplitStandaloneAndCorruptRoute(t *testing.T) {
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
				Zones:    []string{"del.test", "split.test", "solo.test", "tun.test"},
			})
			if err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "dns_cf", Kind: string(dnsprovider.Kind), Scope: "org_1", Name: "cloudflare", Change: "chg_seed", At: dayAgo, Spec: provSpec,
			}); err != nil {
				return err
			}
			addRoute := func(id, name, domain string, way resourcev1.RouteWay) error {
				pub := &resourcev1.RoutePublish{Provider: "cloudflare", Way: way}
				if way == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL {
					pub.Tunnel = "tun_1"
				}
				raw, err := proto.Marshal(&resourcev1.Route{Domain: domain, Path: "/", Service: "web", Publish: pub})
				if err != nil {
					return err
				}
				_, err = tx.AddRevision(ctx, store.NewRevision{
					ID: id, Kind: string(route.Kind), Scope: "env_1", Name: name, Change: "chg_seed", At: dayAgo, Spec: raw,
				})
				return err
			}
			for _, rt := range []struct {
				id, name, domain string
				way              resourcev1.RouteWay
			}{
				// X1: delegation wait + other-side gap on held zone (late.del.test unjoined).
				{"rt_d1", "d1", "app.del.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				{"rt_d2", "d2", "late.del.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				// X3: split propagation before verified on batch (late.split.test stranded).
				{"rt_sp1", "sp1", "app.split.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				{"rt_sp2", "sp2", "late.split.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				// X4: standalone move post-switch with sibling (stray.solo.test stranded).
				{"rt_so1", "so1", "app.solo.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				{"rt_so2", "so2", "stray.solo.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				// X5: post-switch batch with tunnel domain that cannot join.
				{"rt_tu1", "tu1", "app.tun.test", resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				{"rt_tu2", "tu2", "t.tun.test", resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL},
			} {
				if err := addRoute(rt.id, rt.name, rt.domain, rt.way); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		otherGap := store.DNSMoveGap{
			Side: store.DNSMoveOther, Provider: "", Full: true,
			Code:       dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS.String(),
			Nameserver: "ns1.stranger.test", RecordType: "A",
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, b := range []store.DNSMoveBatch{
				{ID: "dmb_del", Zone: "del.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_split", Zone: "split.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
				{ID: "dmb_tun", Zone: "tun.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked},
			} {
				if err := tx.PutDNSMoveBatch(ctx, b); err != nil {
					return err
				}
			}
			for _, m := range []store.DNSProviderMove{
				// X1: delegation wait pointing at unrelated NS + other-side full gap while late.del.test holds zone.
				{Domain: "app.del.test", RouteID: "rt_d1", BatchID: "dmb_del", Phase: store.DNSMoveDualPublished, FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "del.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingDelegation, WaitingSince: &dayAgo, Gaps: []store.DNSMoveGap{otherGap}},
				// X3: still DUAL_PUBLISHED with DELEGATION_SPLIT (not VERIFIED yet!).
				{Domain: "app.split.test", RouteID: "rt_sp1", BatchID: "dmb_split", Phase: store.DNSMoveDualPublished, DelegationState: "split", DetailCode: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_DELEGATION_SPLIT.String(), FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "split.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingPropagation, WaitingSince: &dayAgo},
				// X4: standalone move already delegated with stray.solo.test unjoined.
				{Domain: "app.solo.test", RouteID: "rt_so1", Phase: store.DNSMoveDelegated, DelegationState: "destination", FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "solo.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, DelegatedAt: &dayAgo, CheckedAt: &checked, UpdatedAt: checked},
				// X5: verified batch with a tunnel route still on cloudflare.
				{Domain: "app.tun.test", RouteID: "rt_tu1", BatchID: "dmb_tun", Phase: store.DNSMoveVerified, DelegationState: "destination", FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "tun.test", ToProvider: "hetzner", ToProviderKind: "hetzner", StartedAt: dayAgo, DelegatedAt: &dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingFinish, WaitingSince: &dayAgo},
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
		stalledByThing := map[string]finding{}
		for _, f := range stalled {
			stalledByThing[f.thing] = f
		}
		// X1: delegation wait on held zone must route to unjoined, never "Copy nameservers".
		delF, ok := stalledByThing["dns-move-stalled:batch:dmb_del:unjoined"]
		if !ok || strings.Contains(delF.detail, "Copy nameservers") {
			t.Fatalf("X1 held delegation wait alert = %+v (all=%+v)", delF, stalledByThing)
		}
		if _, bad := stalledByThing["dns-move-stalled:batch:dmb_del:delegation"]; bad {
			t.Fatalf("X1 held delegation wait should not emit raw delegation alert: %+v", stalledByThing)
		}
		// X3: split propagation batch triggers post-switch stall immediately.
		splitStalled, ok := stalledByThing["dns-move-stalled:batch:dmb_split:unjoined_after_switch"]
		if !ok || splitStalled.facts.Server != "late.split.test" || !strings.Contains(splitStalled.title, "late.split.test") {
			t.Fatalf("X3 split propagation batch stall = %+v", splitStalled)
		}
		// X4: standalone delegated move triggers post-switch stall naming stray.solo.test without "Add it to".
		soloStalled, ok := stalledByThing["dns-move-stalled:app.solo.test:unjoined_after_switch"]
		if !ok || soloStalled.facts.Variant != "dns_move_blocked_after_switch" || soloStalled.facts.Server != "stray.solo.test" || strings.Contains(soloStalled.detail, "Add it to") {
			t.Fatalf("X4 standalone post-switch stall = %+v", soloStalled)
		}
		// X5: post-switch batch with tunnel domain uses dns_move_blocked_after_switch and tunnel fix (not "Add it to").
		tunStalled, ok := stalledByThing["dns-move-stalled:batch:dmb_tun:unjoined_after_switch"]
		if !ok || tunStalled.facts.Variant != "dns_move_blocked_after_switch" || !strings.Contains(tunStalled.detail, "tunnel") || strings.Contains(tunStalled.detail, "Add it to") {
			t.Fatalf("X5 tunnel post-switch stall = %+v", tunStalled)
		}

		// Coverage alerts: X1 other-side gap, X3 early split batch, X4 standalone post-switch, X5 tunnel fix.
		cov, err := s.movesUncovered(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		covByThing := map[string]finding{}
		for _, f := range cov {
			covByThing[f.thing] = f
		}
		// X1: other-side gap while held must NOT say "Copy nameservers".
		otherF := covByThing["dns-move-gap:app.del.test:other"]
		if otherF.verdict != holds || strings.Contains(otherF.detail, "Copy nameservers") || !strings.Contains(otherF.detail, "Nameservers are held") {
			t.Fatalf("X1 other-side gap on held zone = %+v", otherF)
		}
		// X3: split propagation batch raises critical coverage naming late.split.test before VERIFIED.
		splitCov := covByThing["dns-move-gap:batch:dmb_split:unjoined"]
		if splitCov.verdict != holds || splitCov.facts.Server != "late.split.test" || !strings.Contains(splitCov.title, "late.split.test") {
			t.Fatalf("X3 split propagation coverage = %+v", splitCov)
		}
		// X4: standalone delegated move raises critical coverage naming stray.solo.test.
		soloCov := covByThing["dns-move-gap:app.solo.test:unjoined"]
		if soloCov.verdict != holds || soloCov.facts.Variant != "dns_move_blocked_after_switch" || soloCov.facts.Server != "stray.solo.test" || strings.Contains(soloCov.detail, "Add it to") {
			t.Fatalf("X4 standalone post-switch coverage = %+v", soloCov)
		}
		// X5: tunnel coverage alert gives tunnel fix, never "Add it to".
		tunCov := covByThing["dns-move-gap:batch:dmb_tun:unjoined"]
		if tunCov.verdict != holds || tunCov.facts.Variant != "dns_move_blocked_after_switch" || !strings.Contains(tunCov.detail, "tunnel") || strings.Contains(tunCov.detail, "Add it to") {
			t.Fatalf("X5 tunnel post-switch coverage = %+v", tunCov)
		}

		// X7b: adding a route with undecodable bytes forces recordsUnreadable (fail closed) on a clean zone.
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			_, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "rt_corrupt", Kind: string(route.Kind), Scope: "env_1", Name: "corrupt", Change: "chg_seed", At: now, Spec: []byte{0xff, 0xff, 0xff},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutDNSMoveBatch(ctx, store.DNSMoveBatch{
				ID: "dmb_clean", Zone: "clean.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive, StartedAt: dayAgo, UpdatedAt: checked,
			}); err != nil {
				return err
			}
			return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "app.clean.test", RouteID: "rt_clean", BatchID: "dmb_clean", Phase: store.DNSMoveDualPublished,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "clean.test", ToProvider: "hetzner", ToProviderKind: "hetzner",
				StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked, WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo,
			})
		}); err != nil {
			t.Fatal(err)
		}
		stalledCorrupt, err := s.movesStalled(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var cleanF *finding
		for i := range stalledCorrupt {
			if stalledCorrupt[i].subjectID == "dmb_clean" {
				cleanF = &stalledCorrupt[i]
				break
			}
		}
		if cleanF == nil || cleanF.facts.Variant != "dns_move_zone_records_unreadable" {
			t.Fatalf("X7b corrupt route spec must fail closed with dns_move_zone_records_unreadable, got %+v", cleanF)
		}
	})
}

// ADR 0138, section 8, part d2: a shared wildcard certificate on a zone without
// a batch holds a standalone move's nameservers and post-switch Finish alerts
// (and never prompts Copy nameservers on other-gap alerts); a multi-zone shared
// certificate holds a zone batch.
func TestWildcardCertificateSwitchHoldAlerts(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
		dayAgo := now.Add(-25 * time.Hour)
		checked := now.Add(-time.Minute)

		mustSpec := func(m proto.Message) []byte {
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := incidentTestChange(ctx, tx, "chg_seed", store.ChangeApplied, dayAgo); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "dns_cf", Kind: "dns.provider", Scope: "org_1", Name: "cloudflare", Change: "chg_seed", At: now,
				Spec: mustSpec(&resourcev1.DnsProvider{Provider: "cloudflare", Zones: []string{"wild.test", "multi.test", "extra.test"}}),
			}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "dns_hz", Kind: "dns.provider", Scope: "org_1", Name: "hetzner", Change: "chg_seed", At: now,
				Spec: mustSpec(&resourcev1.DnsProvider{Provider: "hetzner", Zones: []string{"wild.test", "multi.test"}}),
			}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "crt_wild", Kind: "certificate", Scope: "org_1", Name: "wild-cert", Change: "chg_seed", At: now,
				Spec: mustSpec(&resourcev1.DnsCertificate{Domains: []string{"*.wild.test"}, DnsProvider: "cloudflare", Projects: []string{"prj_1"}}),
			}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "crt_multi", Kind: "certificate", Scope: "org_1", Name: "multi-cert", Change: "chg_seed", At: now,
				Spec: mustSpec(&resourcev1.DnsCertificate{Domains: []string{"*.multi.test", "*.extra.test"}, DnsProvider: "cloudflare", Projects: []string{"prj_1"}}),
			}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "rt_solo", Kind: string(route.Kind), Scope: "env_1", Name: "solo", Change: "chg_seed", At: now,
				Spec: mustSpec(&resourcev1.Route{Domain: "app.wild.test", Path: "/", Service: "web", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
					Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
					Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
				}}),
			}); err != nil {
				return err
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "rt_multi", Kind: string(route.Kind), Scope: "env_1", Name: "multi", Change: "chg_seed", At: now,
				Spec: mustSpec(&resourcev1.Route{Domain: "app.multi.test", Path: "/", Service: "web", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
					Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
					Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, BatchId: "dmb_multi"},
				}}),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		if err := db.Update(ctx, func(tx *store.Tx) error {
			// Standalone move waiting on nameservers with an other-side gap on wild.test (has *.wild.test).
			if err := tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "app.wild.test", RouteID: "rt_solo", Phase: store.DNSMoveDualPublished,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "wild.test",
				ToProvider: "hetzner", ToProviderKind: "hetzner", ToZone: "wild.test",
				StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked,
				WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo,
				Gaps: []store.DNSMoveGap{{Side: store.DNSMoveOther, Full: true, Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_AUTH_NO_RECORDS.String()}},
			}); err != nil {
				return err
			}
			// Active batch on multi.test blocked by multi-zone certificate (*.multi.test + *.extra.test).
			if err := tx.PutDNSMoveBatch(ctx, store.DNSMoveBatch{
				ID: "dmb_multi", Zone: "multi.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare",
				ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive,
				StartedAt: dayAgo, UpdatedAt: checked,
			}); err != nil {
				return err
			}
			return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "app.multi.test", RouteID: "rt_multi", BatchID: "dmb_multi", Phase: store.DNSMoveDualPublished,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "multi.test",
				ToProvider: "hetzner", ToProviderKind: "hetzner", ToZone: "multi.test",
				StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked,
				WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo,
			})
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
		wildF, ok := byThing["dns-move-stalled:app.wild.test:unjoined"]
		if !ok || wildF.facts.Variant != "dns_move_standalone_wildcard" || strings.Contains(wildF.detail, "Copy nameservers") {
			t.Fatalf("standalone wildcard stall = %+v, want dns_move_standalone_wildcard without Copy nameservers", wildF)
		}
		multiF, ok := byThing["dns-move-stalled:batch:dmb_multi:unjoined"]
		if !ok || multiF.facts.Variant != "dns_move_multi_zone_cert" || strings.Contains(multiF.detail, "Copy nameservers") {
			t.Fatalf("multi-zone batch stall = %+v, want dns_move_multi_zone_cert without Copy nameservers", multiF)
		}

		cov, err := s.movesUncovered(ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range cov {
			if f.thing == "dns-move-gap:app.wild.test:other" {
				if f.verdict != holds || strings.Contains(f.detail, "Copy nameservers") || !strings.Contains(f.detail, "wildcard certificate") {
					t.Fatalf("standalone wildcard other-gap alert = %+v", f)
				}
			}
		}

		// Post-switch standalone move with wildcard cert holds Finish under dns_move_wildcard_after_switch.
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "app.wild.test", RouteID: "rt_solo", Phase: store.DNSMoveVerified,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "wild.test",
				ToProvider: "hetzner", ToProviderKind: "hetzner", ToZone: "wild.test",
				DelegationState: "destination", DelegatedAt: &dayAgo,
				StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked,
				WaitingOn: publish.WaitingFinish, WaitingSince: &dayAgo,
			})
		}); err != nil {
			t.Fatal(err)
		}
		postStalled, err := s.movesStalled(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var postF *finding
		for i := range postStalled {
			if postStalled[i].thing == "dns-move-stalled:app.wild.test:unjoined_after_switch" {
				postF = &postStalled[i]
				break
			}
		}
		if postF == nil || postF.facts.Variant != "dns_move_wildcard_after_switch" {
			t.Fatalf("post-switch standalone wildcard stall = %+v, want dns_move_wildcard_after_switch", postF)
		}

		// W5: unreadable ZoneIDOf on a same-kind second connection names the
		// failing connection and fix ("Replace cloudflare-b's token in DNS connections").
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := incidentTestChange(ctx, tx, "chg_seed2", store.ChangeApplied, dayAgo); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "dnp_cf_b", Kind: string(dnsprovider.Kind), Scope: "org_1", Name: "cloudflare-b", Change: "chg_seed2", At: now,
				Spec: mustSpec(&resourcev1.DnsProvider{Provider: dnsprovider.Cloudflare, Zones: []string{"unreadable.test"}, EveryProject: true}),
			}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "crt_unreadable", Kind: "certificate", Scope: "org_1", Name: "unreadable-wild", Change: "chg_seed2", At: now,
				Spec: mustSpec(&resourcev1.DnsCertificate{Domains: []string{"*.unreadable.test"}, DnsProvider: "cloudflare-b", Projects: []string{"prj_1"}}),
			}); err != nil {
				return err
			}
			_, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "rt_unread", Kind: string(route.Kind), Scope: "env_1", Name: "unread", Change: "chg_seed2", At: now,
				Spec: mustSpec(&resourcev1.Route{Domain: "app.unreadable.test", Path: "/", Service: "web", Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
					Provider: "cloudflare", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
					Move: &resourcev1.RouteDnsMove{Provider: "hetzner", Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, BatchId: "dmb_unread"},
				}}),
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutDNSMoveBatch(ctx, store.DNSMoveBatch{
				ID: "dmb_unread", Zone: "unreadable.test", FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZoneID: "z_cf_1",
				ToProvider: "hetzner", ToProviderKind: "hetzner", Phase: store.DNSMoveBatchActive,
				StartedAt: dayAgo, UpdatedAt: checked,
			}); err != nil {
				return err
			}
			return tx.PutDNSProviderMove(ctx, store.DNSProviderMove{
				Domain: "app.unreadable.test", RouteID: "rt_unread", BatchID: "dmb_unread", Phase: store.DNSMoveDualPublished,
				FromProvider: "cloudflare", FromProviderKind: "cloudflare", FromZone: "unreadable.test", FromZoneID: "z_cf_1",
				ToProvider: "hetzner", ToProviderKind: "hetzner", ToZone: "unreadable.test",
				StartedAt: dayAgo, CheckedAt: &checked, UpdatedAt: checked,
				WaitingOn: publish.WaitingNameservers, WaitingSince: &dayAgo,
			})
		}); err != nil {
			t.Fatal(err)
		}
		e.DNSZoneID = func(_ context.Context, provider, _ string) (string, error) {
			if provider == "cloudflare-b" {
				return "", errors.New("token revoked")
			}
			return "z_cf_1", nil
		}
		unreadStalled, err := s.movesStalled(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var unreadF *finding
		for i := range unreadStalled {
			if unreadStalled[i].thing == "dns-move-stalled:batch:dmb_unread:unjoined" {
				unreadF = &unreadStalled[i]
				break
			}
		}
		if unreadF == nil || unreadF.facts.Variant != "dns_move_zone_records_unreadable" ||
			!strings.Contains(unreadF.detail, "Replace cloudflare-b's token in DNS connections") {
			t.Fatalf("W5 unreadable provider batch stall = %+v, want cloudflare-b fix", unreadF)
		}
	})
}
