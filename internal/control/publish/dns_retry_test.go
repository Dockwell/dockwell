// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func TestKeeperSkipsBusyDNSLeaseUntilNextTick(t *testing.T) {
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	ctx := t.Context()
	keeper := &fleetingress.Records{
		DB: f.db, Recorder: f.pub,
		Routes: func(context.Context) ([]fleetingress.Route, error) {
			return []fleetingress.Route{{ID: f.route.ID, Domain: ownerName, Ingress: f.route.Servers}}, nil
		},
		Addresses: func() map[string][]netip.Addr {
			return map[string][]netip.Addr{"one": {netip.MustParseAddr(ownerIP)}, "two": {netip.MustParseAddr("203.0.113.11")}}
		},
		Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
			return server != "one", true
		},
	}
	l := store.DNSLease{Provider: f.first.ProviderKind, ZoneID: f.first.ZoneID, Name: f.first.Name, Type: f.first.Type, Holder: "release"}
	if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.TakeDNSLease(ctx, &l) }); err != nil {
		t.Fatal(err)
	}
	tick, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for range 3 {
		if err := keeper.Look(tick); err != nil {
			t.Fatal(err)
		}
	}
	if tick.Err() != nil || len(f.cf.Records(ownerZone)) != 2 {
		t.Fatalf("keeper waited for or bypassed a busy lease: %v", tick.Err())
	}
	if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.FenceDNSLease(ctx, l, true) }); err != nil {
		t.Fatal(err)
	}
	if err := keeper.Look(ctx); err != nil {
		t.Fatal(err)
	}
	if live := f.cf.Records(ownerZone); len(live) != 1 || live[0].Content == ownerIP {
		t.Fatalf("keeper did not retry on the next tick: %+v", live)
	}
}

func TestPutBackOwnershipConflictStillWithdrawsUnhealthySibling(t *testing.T) {
	for _, variant := range []string{"owner", "copied"} {
		t.Run(variant, func(t *testing.T) {
			ctx := t.Context()
			f := liveFleetOn(t, dnsprovider.Cloudflare, store.SQLite, []string{"one", "two", "three"})
			owner := f.cfRecord(t, f.first.ID)
			if err := f.pub.Withdraw(ctx, f.first.ID); err != nil {
				t.Fatal(err)
			}
			if variant == "owner" {
				owner.Comment = "manually managed"
			}
			owner.ID = f.cf.Put(ownerZone, owner)
			var logs bytes.Buffer
			keeper := &fleetingress.Records{
				DB: f.db, Recorder: f.pub, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
				Routes: func(context.Context) ([]fleetingress.Route, error) {
					return []fleetingress.Route{{ID: f.route.ID, Domain: ownerName, Ingress: f.route.Servers}}, nil
				},
				Addresses: func() map[string][]netip.Addr {
					return map[string][]netip.Addr{"one": {netip.MustParseAddr(ownerIP)}, "two": {netip.MustParseAddr("203.0.113.11")}, "three": {netip.MustParseAddr("203.0.113.12")}}
				},
				Healthy: func(_ context.Context, server, _ string, _ []string, _ fleetingress.Family) (bool, bool) {
					return server != "two", true
				},
			}
			for range 4 {
				if err := keeper.Look(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(logs.String(), "Traffic path") || strings.Contains(logs.String(), "Integrations") {
				t.Errorf("wrong guidance for ownership conflict: %s", logs.String())
			}
			f.preserved(t, owner)
			if live := f.cf.Records(ownerZone); len(live) != 2 || slices.ContainsFunc(live, func(x cftest.Record) bool { return x.Content == "203.0.113.11" }) {
				t.Fatalf("unhealthy sibling still live: %+v", live)
			}
			rows := f.rows(t)
			for i := range rows {
				row := &rows[i]
				if row.State != map[string]string{"one": store.CloudflareChanged, "two": store.CloudflareWithdrawn, "three": store.CloudflarePublished}[row.ServerID] {
					t.Fatalf("unexpected receipts: %+v", rows)
				}
			}
			if err := f.db.View(ctx, func(tx *store.Tx) error {
				events, err := tx.ListEvents(ctx, 100)
				n := 0
				for i := range events {
					if events[i].Action == publish.ActionLetGo {
						n++
					}
				}
				if n != 1 {
					t.Errorf("got %d let-go events, want one", n)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func singleDNSWrite(t *testing.T, f *ownershipFleet, change string, r revision.PublishRoute) resource.ProviderStep {
	t.Helper()
	plan, err := f.pub.Plan(t.Context(), change, []revision.PublishRoute{r}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan[r.Ref]) != 1 || plan[r.Ref][0].Provider == nil {
		t.Fatalf("expected one provider step: %+v", plan)
	}
	return *plan[r.Ref][0].Provider
}

func retrySite(f *ownershipFleet) revision.PublishRoute {
	r := f.route
	r.ID, r.Ref.Name, r.Server, r.Servers = "rte_site", "site", "one", nil
	r.After = &resourcev1.Route{Domain: "site.example.com", Publish: r.After.Publish}
	return r
}

type lostCreate struct{ *dnsproviders.Cloudflare }

func (c lostCreate) CreateRecord(ctx context.Context, z dnsproviders.Zone, r dnsproviders.Record) (dnsproviders.Record, error) {
	_, err := c.Cloudflare.CreateRecord(ctx, z, r)
	if err == nil {
		err = context.DeadlineExceeded
	}
	return dnsproviders.Record{}, err
}

func loseCreateResponse(f *ownershipFleet) func() {
	base := f.provs.Cloudflare
	f.provs.Cloudflare = func(tok string) dnsproviders.API { return lostCreate{base(tok).(*dnsproviders.Cloudflare)} }
	return func() { f.provs.Cloudflare = base }
}

func TestReplaceRetriesAfterDelete(t *testing.T) {
	for _, failure := range []string{"429", "429-owner", "lost-response"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			r := retrySite(f)
			if _, err := f.pub.Apply(ctx, "chg_site", r, singleDNSWrite(t, f, "chg_site", r)); err != nil {
				t.Fatal(err)
			}
			r.Before, r.Server = r.After, "two"
			step := singleDNSWrite(t, f, "chg_move", r)
			if step.Action != resource.ProviderReplaceRecord {
				t.Fatalf("wanted replacement: %+v", step)
			}
			reset := func() { f.cf.Limit(nil) }
			if strings.HasPrefix(failure, "429") {
				f.cf.Limit(func(req string) bool {
					return strings.HasPrefix(req, "POST ") && strings.HasSuffix(req, "/dns_records")
				})
			} else {
				reset = loseCreateResponse(f)
			}
			_, err := f.pub.Apply(ctx, "chg_move", r, step)
			reset()
			if err == nil {
				t.Fatal("expected create failure")
			}
			if failure == "429-owner" {
				want := step.Record
				owner := cftest.Record{Name: want.Name, Type: want.Type, Content: want.Content, TTL: want.TTL, Comment: want.Comment, Proxied: want.Proxied}
				owner.ID = f.cf.Put(ownerZone, owner)
				if _, err := f.pub.Apply(ctx, "chg_move", r, step); err == nil {
					t.Fatal("definitively rejected create authorized adoption")
				}
				f.preserved(t, owner)
				return
			}
			if failure == "429" && len(f.cf.Records(ownerZone)) != 2 {
				t.Fatal("old address wasn't removed")
			}
			if _, err := f.pub.Apply(ctx, "chg_other", r, step); err == nil {
				t.Fatal("different change reused the delete intent")
			}
			if _, err := f.pub.Apply(ctx, "chg_move", r, step); err != nil {
				t.Fatal(err)
			}
			live := f.cf.Records(ownerZone)
			if len(live) != 3 || !slices.ContainsFunc(live, func(x cftest.Record) bool { return x.Name == r.After.Domain && x.Content == "203.0.113.11" }) {
				t.Fatalf("replacement missing: %+v", live)
			}
			if err := f.db.View(ctx, func(tx *store.Tx) error {
				rows, err := tx.CloudflareRecordsOf(ctx, r.ID)
				if len(rows) != 1 || rows[0].Content != "203.0.113.11" || rows[0].Replaced != "" {
					t.Errorf("retry receipts: %+v", rows)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLostCreateResponseRequiresMatchingChangeAndUniqueRecord(t *testing.T) {
	for _, path := range []string{"route", "entry"} {
		for _, variant := range []string{"retry", "duplicate", "edited"} {
			t.Run(path+"/"+variant, func(t *testing.T) {
				ctx := t.Context()
				f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
				r := retrySite(f)
				step := singleDNSWrite(t, f, "chg_site", r)
				name, routeID := r.After.Domain, r.ID
				if path == "entry" {
					name, routeID = ownerName, f.route.ID
				}
				run := func(change string) error {
					if path == "entry" {
						return f.pub.EntryDNS(ctx, store.CloudAsset{ChangeID: change, Name: ownerName, Marker: "lb", IPv4: "192.0.2.50"}, true, nil)
					}
					_, err := f.pub.Apply(ctx, change, r, step)
					return err
				}
				reset := loseCreateResponse(f)
				err := run("chg_site")
				reset()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("wanted lost response: %v", err)
				}
				var got cftest.Record
				for _, x := range f.cf.Records(ownerZone) {
					if x.Name == name && (path == "route" || x.Content == "192.0.2.50") {
						got = x
					}
				}
				if got.ID == "" {
					t.Fatal("create didn't land")
				}
				if err := run("chg_other"); err == nil {
					t.Fatal("another change claimed the record")
				}
				switch variant {
				case "duplicate":
					f.cf.Put(ownerZone, got)
				case "edited":
					got.TTL = 600
					f.cf.EditInPlace(ownerZone, got.ID, func(x *cftest.Record) { *x = got })
				}
				err = run("chg_site")
				if (err == nil) != (variant == "retry") {
					t.Fatalf("retry: %v", err)
				}
				f.preserved(t, got)
				if err := f.db.View(ctx, func(tx *store.Tx) error {
					rows, err := tx.CloudflareRecordsOf(ctx, routeID)
					if slices.ContainsFunc(rows, func(row store.CloudflareRecord) bool { return row.ID == got.ID && row.ChangeID == "chg_site" }) != (variant == "retry") {
						t.Errorf("unexpected adoption: %+v", rows)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestEmergencyWithdrawalIdentityAndCriticalAlert(t *testing.T) {
	for _, edit := range []string{"proxy", "comment", "value", "new-id", "after-withdrawal", "provider-failure"} {
		t.Run(edit, func(t *testing.T) {
			ctx := t.Context()
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			rec := f.cfRecord(t, f.first.ID)
			switch edit {
			case "proxy":
				rec.Proxied = true
			case "comment":
				rec.Comment = "manually managed"
			case "value":
				rec.Content = "192.0.2.90"
			case "new-id":
				f.cf.Remove(ownerZone, rec.ID)
				rec.ID = f.cf.Put(ownerZone, rec)
			case "after-withdrawal":
				if err := f.pub.Withdraw(ctx, f.first.ID); err != nil {
					t.Fatal(err)
				}
				rec.ID = f.cf.Put(ownerZone, rec)
			case "provider-failure":
				f.cf.Limit(func(req string) bool { return strings.HasPrefix(req, "DELETE ") })
			}
			f.cf.EditInPlace(ownerZone, rec.ID, func(x *cftest.Record) { *x = rec })
			err := f.pub.WithdrawCompromised(ctx, f.first.ID)
			refused := edit != "proxy" && edit != "comment"
			if (err != nil) != refused {
				t.Fatalf("emergency withdrawal: %v", err)
			}
			if refused {
				f.preserved(t, rec)
			} else if len(f.cf.Records(ownerZone)) != 1 {
				t.Fatal("compromised address still live")
			}
			check := func(open bool) {
				t.Helper()
				if err := f.db.View(ctx, func(tx *store.Tx) error {
					alerts, err := tx.OpenAlerts(ctx)
					if open && (len(alerts) != 1 || alerts[0].Severity != int32(resourcev1.AlertRule_SEVERITY_CRITICAL) || !strings.Contains(alerts[0].Detail, ownerIP)) || !open && len(alerts) != 0 {
						t.Errorf("emergency alerts: %+v", alerts)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(refused)
			if edit == "provider-failure" {
				f.cf.Limit(nil)
				if err := f.pub.WithdrawCompromised(ctx, f.first.ID); err != nil {
					t.Fatal(err)
				}
				check(false)
			}
		})
	}
}

func TestEmergencyWithdrawalHetznerComment(t *testing.T) {
	f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
	f.hz.ReplaceRecordComment(ownerZone, "web", "A", ownerIP, "owner")
	if err := f.pub.WithdrawCompromised(t.Context(), f.first.ID); err != nil {
		t.Fatal(err)
	}
	sets := f.hz.RRSets(ownerZone)
	if len(sets) != 1 || len(sets[0].Records) != 1 || sets[0].Records[0].Value != "203.0.113.11" {
		t.Fatalf("expected only the healthy sibling: %+v", sets)
	}
}

func TestDisabledEntryRemovesLostCreate(t *testing.T) {
	ctx := t.Context()
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	a := store.CloudAsset{Name: ownerName, Marker: "lb", IPv4: "192.0.2.50", ChangeID: "chg_entry"}
	reset := loseCreateResponse(f)
	err := f.pub.EntryDNS(ctx, a, true, nil)
	reset()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := f.pub.EntryDNS(ctx, a, false, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(f.cf.Records(ownerZone), func(r cftest.Record) bool { return r.Content == a.IPv4 }) {
		t.Fatal("entry address survived shutdown")
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		intents, err := tx.EntryDNSIntents(ctx, f.first.RouteID)
		if len(intents) != 0 {
			t.Errorf("resolved intent still present: %+v", intents)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.pub.EntryDNS(ctx, a, true, nil); err != nil {
		t.Fatalf("new entry run: %v", err)
	}
}

func TestDriftResolvesCompromisedAlertAfterManualRemoval(t *testing.T) {
	ctx := t.Context()
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	r := f.cfRecord(t, f.first.ID)
	f.cf.Remove(ownerZone, r.ID)
	r.ID = f.cf.Put(ownerZone, r)
	if err := f.pub.WithdrawCompromised(ctx, f.first.ID); !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		t.Fatal(err)
	}
	if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.DeleteCloudflareRecord(ctx, f.first.ID) }); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []bool{false, true} {
		if gone {
			f.cf.Remove(ownerZone, r.ID)
		}
		if err := f.pub.Sync(ctx, dnsprovider.Cloudflare); err != nil {
			t.Fatal(err)
		}
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			_, err := tx.OpenAlertFor(ctx, store.CompromisedDNSAlert, f.first.ID)
			if gone != errors.Is(err, store.ErrNotFound) {
				t.Errorf("address gone=%v, alert read: %v", gone, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDisableRefusesEditedUnconfirmedEntry(t *testing.T) {
	ctx := t.Context()
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	a := store.CloudAsset{Name: ownerName, Marker: "lb", IPv4: "192.0.2.50", ChangeID: "chg_entry"}
	reset := loseCreateResponse(f)
	err := f.pub.EntryDNS(ctx, a, true, nil)
	reset()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	for _, r := range f.cf.Records(ownerZone) {
		if r.Content == a.IPv4 {
			f.cf.EditInPlace(ownerZone, r.ID, func(x *cftest.Record) { x.Comment = "edited" })
		}
	}
	if err := f.pub.EntryDNS(ctx, a, false, func(string) bool { return true }); !errors.Is(err, dnsproviders.ErrOwnershipChanged) || !strings.Contains(err.Error(), ownerName) || !strings.Contains(err.Error(), a.IPv4) {
		t.Fatalf("expected refusal naming the domain and address: %v", err)
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		intents, err := tx.EntryDNSIntents(ctx, f.first.RouteID)
		if len(intents) != 1 {
			t.Errorf("unresolved intent lost: %+v", intents)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEntryShutdownPrunesOnlyRetiredScopes(t *testing.T) {
	ctx := t.Context()
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	f.saveProvider(t, "dnp_other", "other", dnsprovider.Cloudflare, testCFToken, []string{ownerZone})
	a := store.CloudAsset{Name: ownerName, Marker: "lb", IPv4: "192.0.2.50", ChangeID: "chg_entry"}
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		for _, scope := range []struct{ provider, zone string }{{"deleted", f.first.ZoneID}, {"cloudflare", "deleted-zone"}, {"other", f.first.ZoneID}} {
			identity := fmt.Sprintf(`{"Provider":%q,"Kind":"cloudflare","ZoneID":%q,"Record":{"name":%q,"type":"A","content":%q}}`, scope.provider, scope.zone, ownerName, a.IPv4)
			if err := tx.PutDNSWriteIntent(ctx, store.DNSWriteIntent{RouteID: f.route.ID, ChangeID: a.ChangeID, Operation: "entry", IdentityJSON: identity}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.pub.EntryDNS(ctx, a, false, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		intents, err := tx.EntryDNSIntents(ctx, f.route.ID)
		if len(intents) != 1 || !strings.Contains(intents[0].IdentityJSON, `"other"`) {
			t.Errorf("expected only the other active connection: %+v", intents)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
