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
		staleRow := move("stale.example.com", store.DNSMoveDualPublished, "", nil, gap)
		staleRow.CheckedAt = &stale
		rows := []store.DNSProviderMove{
			move("ns.example.com", store.DNSMoveDualPublished, publish.WaitingNameservers, &dayAgo),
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
		e := &Evaluator{DB: db}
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
		if len(stalled) != 2 || things["dns-move-stalled:ns.example.com:nameservers"].since != dayAgo ||
			things["dns-move-stalled:fresh.example.com:finish"].facts.Variant != "dns_move_finish" {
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
			t.Fatalf("a day of waiting opens one alert, an hour none: %+v", opens)
		}
		// The registrar switched: the move waits on nothing, so its alert ends now.
		_, resolves := e.judge(rule, nil, opens, now.Add(time.Minute), false)
		if len(resolves) != 1 {
			t.Fatalf("the alert of a move that went on stays open: %+v", resolves)
		}

		uncovered, err := s.movesUncovered(ctx)
		if err != nil {
			t.Fatal(err)
		}
		verdicts := map[string]verdict{}
		for _, f := range uncovered {
			verdicts[f.thing] = f.verdict
			if f.thing == "dns-move-gap:gap.example.com:source" &&
				(f.facts.Variant != "dns_move_source_gap" || f.facts.Where != "Cloudflare" || f.serverID != "srv_1" ||
					!strings.Contains(f.detail, "ada.ns.cloudflare.com lacks 203.0.113.10")) {
				t.Fatalf("the gap alert says %+v", f)
			}
		}
		if verdicts["dns-move-gap:gap.example.com:source"] != holds || verdicts["dns-move-gap:gap.example.com:destination"] != fine ||
			verdicts["dns-move-gap:ns.example.com:source"] != fine || verdicts["dns-move-gap:stale.example.com:source"] != unknown {
			t.Fatalf("gap verdicts = %v", verdicts)
		}
		if _, ok := verdicts["dns-move-gap:done.example.com:source"]; ok {
			t.Fatal("a finished move's gap still counts")
		}
	})
}
