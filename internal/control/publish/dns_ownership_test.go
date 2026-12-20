// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const (
	ownerZone = "example.com"
	ownerName = "web.example.com"
	ownerIP   = "203.0.113.10"
)

// Publish two servers so an ownership check cannot pass just because the
// provider refused to remove the last address.
type ownershipFleet struct {
	*testStand
	route revision.PublishRoute
	first store.CloudflareRecord
	token string
}

func liveFleet(t *testing.T, kind string, backend store.Backend) *ownershipFleet {
	t.Helper()
	return liveFleetOn(t, kind, backend, []string{"one", "two"})
}

func liveFleetOn(t *testing.T, kind string, backend store.Backend, servers []string) *ownershipFleet {
	t.Helper()
	s := newDNSStand(t, map[string]publish.Facts{
		"three": {Name: "three", Public: []netip.Addr{netip.MustParseAddr("203.0.113.12")}},
		"one":   {Name: "one", Public: []netip.Addr{netip.MustParseAddr(ownerIP)}},
		"two":   {Name: "two", Public: []netip.Addr{netip.MustParseAddr("203.0.113.11")}},
	}, backend)
	token := testCFToken
	if kind == dnsprovider.Hetzner {
		token = testHZToken
	}
	s.saveProvider(t, "dnp_web", kind, kind, token, []string{ownerZone})
	r := revision.PublishRoute{
		ID: "rte_web", Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "web"}, Environment: "env_1", Project: "prj_1",
		Servers: servers,
		After: &resourcev1.Route{
			Domain: ownerName, Fleet: &resourcev1.RouteFleet{},
			Publish: &resourcev1.RoutePublish{Provider: kind, Way: resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS},
		},
	}
	ctx := t.Context()
	plan, err := s.pub.Plan(ctx, "chg_start", []revision.PublishRoute{r}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range plan[r.Ref] {
		step := &plan[r.Ref][i]
		if _, err := s.pub.Apply(ctx, "chg_start", r, *step.Provider); err != nil {
			t.Fatal(err)
		}
	}
	f := &ownershipFleet{testStand: s, route: r, token: token}
	receipts := f.rows(t)
	for i := range receipts {
		row := &receipts[i]
		if err := s.pub.PutBack(ctx, row.ID); err != nil {
			t.Fatal(err)
		}
	}
	rows := f.rows(t)
	for i := range rows {
		if rows[i].Content == ownerIP {
			f.first = rows[i]
		}
	}
	if len(rows) != len(servers) || f.first.State != store.CloudflarePublished {
		t.Fatalf("initial fleet: %+v", rows)
	}
	return f
}

func (f *ownershipFleet) rows(t *testing.T) []store.CloudflareRecord {
	t.Helper()
	var rows []store.CloudflareRecord
	if err := f.db.View(t.Context(), func(tx *store.Tx) error {
		var err error
		rows, err = tx.CloudflareRecordsOf(t.Context(), f.route.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f *ownershipFleet) cfRecord(t *testing.T, id string) cftest.Record {
	t.Helper()
	for _, r := range f.cf.Records(ownerZone) {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("missing Cloudflare record %s in %+v", id, f.cf.Records(ownerZone))
	return cftest.Record{}
}

func (f *ownershipFleet) preserved(t *testing.T, want cftest.Record) {
	t.Helper()
	if got := f.cf.Records(ownerZone); !slices.Contains(got, want) {
		t.Fatalf("owner's record %+v was removed or rewritten, remaining records: %+v", want, got)
	}
}

func TestDNSOwnershipWithdrawal(t *testing.T) {
	for _, edit := range []string{"value", "proxy", "comment", "id"} {
		t.Run(edit, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			r := f.cfRecord(t, f.first.ID)
			switch edit {
			case "id":
				f.cf.Remove(ownerZone, r.ID)
				r.ID = f.cf.Put(ownerZone, r)
			case "value":
				r.Content = "192.0.2.99"
			case "proxy":
				r.Proxied, r.TTL = true, 1
			case "comment":
				r.Comment = "maintained by owner"
			}
			f.cf.EditInPlace(ownerZone, r.ID, func(x *cftest.Record) { *x = r })
			if err := f.pub.Withdraw(t.Context(), f.first.ID); err != nil && !errors.Is(err, dnsproviders.ErrOwnershipChanged) && !errors.Is(err, dnsproviders.ErrNotOurs) {
				t.Fatal(err)
			}
			f.preserved(t, r)
			assertChanged := func() {
				t.Helper()
				if !slices.ContainsFunc(f.rows(t), func(row store.CloudflareRecord) bool {
					return row.ID == f.first.ID && row.State == store.CloudflareChanged
				}) {
					t.Fatalf("missing changed receipt: %+v", f.rows(t))
				}
			}
			assertChanged()
			if err := f.pub.Sync(t.Context(), dnsprovider.Cloudflare); err != nil {
				t.Fatal(err)
			}
			assertChanged()
		})
	}
}

func TestDNSOwnershipLastAddress(t *testing.T) {
	for _, kind := range []string{dnsprovider.Cloudflare, dnsprovider.Hetzner} {
		for _, reason := range []string{"ordinary", "compromised"} {
			t.Run(kind+"/"+reason, func(t *testing.T) {
				f := liveFleet(t, kind, store.SQLite)
				ctx := t.Context()
				if err := f.pub.Withdraw(ctx, f.first.ID); err != nil {
					t.Fatal(err)
				}
				var last store.CloudflareRecord
				receipts := f.rows(t)
				for i := range receipts {
					row := &receipts[i]
					if row.State == store.CloudflarePublished {
						last = *row
					}
				}
				if last.ID == "" {
					t.Fatal("no remaining receipt")
				}
				if reason == "compromised" {
					if err := f.pub.WithdrawCompromised(ctx, last.ID); err != nil {
						t.Fatal(err)
					}
					if len(f.cf.Records(ownerZone))+len(f.hz.RRSets(ownerZone)) != 0 {
						t.Fatal("compromised server still in DNS")
					}
					return
				}
				err := f.pub.Withdraw(ctx, last.ID)
				if !errors.Is(err, dnsproviders.ErrLastLiveRecord) || len(f.cf.Records(ownerZone))+len(f.hz.RRSets(ownerZone)) != 1 {
					t.Fatalf("ordinary withdrawal of last address: %v, Cloudflare %+v, Hetzner %+v", err, f.cf.Records(ownerZone), f.hz.RRSets(ownerZone))
				}
			})
		}
	}
}

func TestDNSOwnershipPutBack(t *testing.T) {
	for _, edit := range []string{"new-id", "new-id-and-proxy", "different-comment"} {
		t.Run(edit, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			r := f.cfRecord(t, f.first.ID)
			if err := f.pub.Withdraw(t.Context(), r.ID); err != nil {
				t.Fatal(err)
			}
			if edit == "new-id-and-proxy" {
				r.Proxied, r.TTL = true, 1
			}
			if edit == "different-comment" {
				r.Comment = "owner"
			}
			r.ID = f.cf.Put(ownerZone, r)
			if err := f.pub.PutBack(t.Context(), f.first.ID); !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
				t.Fatalf("restoration over a replacement: %v", err)
			}
			if slices.ContainsFunc(f.rows(t), func(row store.CloudflareRecord) bool { return row.ID == r.ID }) {
				t.Fatal("adopted the replacement")
			}
			f.preserved(t, r)
		})
	}
}

func TestDNSOwnershipReplacement(t *testing.T) {
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	// A change to a single-server route moves it to another server.
	// The owner repoints its existing record after the plan is reviewed.
	ctx := t.Context()
	r := f.route
	r.ID, r.Ref.Name, r.Server, r.Servers = "rte_site", "site", "one", nil
	r.After = &resourcev1.Route{Domain: "site.example.com", Publish: r.After.Publish}
	plan := func(change string) resource.ProviderStep {
		t.Helper()
		steps, err := f.pub.Plan(ctx, change, []revision.PublishRoute{r}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(steps[r.Ref]) != 1 || steps[r.Ref][0].Provider == nil {
			t.Fatalf("unexpected plan: %+v", steps)
		}
		return *steps[r.Ref][0].Provider
	}
	if _, err := f.pub.Apply(ctx, "chg_site", r, plan("chg_site")); err != nil {
		t.Fatal(err)
	}
	r.Before, r.Server = r.After, "two"
	step := plan("chg_switch")
	if step.Action != resource.ProviderReplaceRecord {
		t.Fatalf("expected replacement, got %+v", step)
	}
	original := f.cfRecord(t, step.Record.ID)
	for _, edit := range []string{"value", "comment", "proxy", "ttl", "new-id"} {
		t.Run(edit, func(t *testing.T) {
			want := original
			switch edit {
			case "value":
				want.Content = "192.0.2.99"
			case "comment":
				want.Comment = "owner"
			case "proxy":
				want.Proxied = true
			case "ttl":
				want.TTL = 300
			case "new-id":
				f.cf.Remove(ownerZone, want.ID)
				want.ID = f.cf.Put(ownerZone, want)
			}
			f.cf.EditInPlace(ownerZone, want.ID, func(x *cftest.Record) { *x = want })
			if _, err := f.pub.Apply(ctx, "chg_switch", r, step); err == nil || !strings.Contains(err.Error(), "plan again") {
				t.Fatalf("stale replacement: %v", err)
			}
			f.preserved(t, want)
		})
	}
}

func TestDNSOwnershipMoveConflictDeletion(t *testing.T) {
	for _, edit := range []string{"comment", "value"} {
		t.Run(edit, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			old := cftest.Record{Name: ownerName, Type: "A", Content: "192.0.2.88", Comment: "retire", TTL: 300}
			old.ID = f.cf.Put(ownerZone, old)
			step := resource.ProviderStep{
				Provider: dnsprovider.Cloudflare, Action: resource.ProviderDeleteRecord, Mode: "dns_move_remove_conflict", Name: ownerName, ZoneID: f.first.ZoneID,
				Record: &resource.ProviderRecord{ID: old.ID, Name: old.Name, Type: old.Type, Content: old.Content, Comment: old.Comment, TTL: old.TTL},
			}
			f.cf.EditInPlace(ownerZone, old.ID, func(x *cftest.Record) {
				if edit == "comment" {
					x.Comment = "keep for maintenance"
				} else {
					x.Content = "192.0.2.99"
				}
			})
			want := f.cfRecord(t, old.ID)
			if _, err := f.pub.Apply(t.Context(), "chg_move", f.route, step); err == nil || !strings.Contains(err.Error(), "plan again") {
				t.Fatalf("stale move consent: %v", err)
			}
			f.preserved(t, want)
		})
	}
}

func TestDNSOwnershipCloudEntryCreation(t *testing.T) {
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	a := store.CloudAsset{Name: ownerName, Marker: "lb", IPv4: "192.0.2.50"}
	// A separate operator record is outside the cutover plan.
	other := cftest.Record{Name: ownerName, Type: "A", Content: a.IPv4, Comment: "owner", TTL: 300}
	other.ID = f.cf.Put(ownerZone, other)
	if err := f.pub.EntryDNS(t.Context(), a, true, nil); err == nil {
		t.Fatal("unexpected cutover over a foreign record")
	}
	f.preserved(t, other)
	f.preserved(t, cftest.Record{ID: f.first.ID, Name: ownerName, Type: "A", Content: ownerIP, Comment: f.first.Comment, TTL: f.first.TTL})
}

// On a retry, the entry IP has been recreated by its owner under a
// different ID, retaining the label. Follow the receipt through removal.
func TestDNSOwnershipCloudEntryCreationRetry(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		f := liveFleet(t, dnsprovider.Cloudflare, b)
		ctx := t.Context()
		a := store.CloudAsset{Name: ownerName, Marker: "lb", IPv4: "192.0.2.50"}
		if err := f.pub.EntryDNS(ctx, a, true, nil); err != nil {
			t.Fatal(err)
		}
		records := f.cf.Records(ownerZone)
		if len(records) != 1 || records[0].Content != a.IPv4 {
			t.Fatalf("entry: %+v", records)
		}
		owner := records[0]
		f.cf.Remove(ownerZone, owner.ID)
		owner.ID = f.cf.Put(ownerZone, owner)
		if err := f.pub.EntryDNS(ctx, a, true, nil); !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			t.Fatalf("cutover over replacement: %v", err)
		}
		if err := f.pub.EntryDNS(ctx, a, false, func(string) bool { return true }); err != nil {
			t.Fatal(err)
		}
		f.preserved(t, owner)
	})
}

func TestDNSOwnershipCloudEntryFallback(t *testing.T) {
	for _, kind := range []string{dnsprovider.Cloudflare, dnsprovider.Hetzner} {
		t.Run(kind, func(t *testing.T) {
			f := liveFleet(t, kind, store.SQLite)
			a := store.CloudAsset{Name: ownerName, Marker: "lb", IPv4: "192.0.2.50"}
			if err := f.pub.EntryDNS(t.Context(), a, true, nil); err != nil {
				t.Fatal(err)
			}
			var entry store.CloudflareRecord
			receipts := f.rows(t)
			for i := range receipts {
				row := &receipts[i]
				if row.Content == a.IPv4 {
					entry = *row
				}
			}
			if entry.ID == "" {
				t.Fatal("missing entry receipt")
			}
			// The owner copies the entry's comment to a second address.
			other := cftest.Record{Name: ownerName, Type: "A", Content: "192.0.2.99", Comment: entry.Comment, TTL: entry.TTL}
			if kind == dnsprovider.Cloudflare {
				other.ID = f.cf.Put(ownerZone, other)
			} else {
				f.hz.AddRecord(ownerZone, "web", "A", other.Content, other.Comment, other.TTL)
			}
			if _, err := f.pub.FallbackEntryDNS(t.Context(), a, publish.EntryFallback{}, func(store.CloudflareRecord) bool { return true }); err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(f.rows(t), func(row store.CloudflareRecord) bool { return row.ID == entry.ID }) {
				t.Fatal("entry receipt survived fallback")
			}
			if kind == dnsprovider.Cloudflare {
				if slices.ContainsFunc(f.cf.Records(ownerZone), func(row cftest.Record) bool { return row.ID == entry.ID }) {
					t.Fatal("managed entry survived fallback")
				}
			} else {
				for _, set := range f.hz.RRSets(ownerZone) {
					for _, r := range set.Records {
						if r.Value == a.IPv4 {
							t.Fatal("managed entry survived fallback")
						}
					}
				}
			}
			if kind == dnsprovider.Cloudflare {
				f.preserved(t, other)
			} else {
				f.hzPreserved(t, other.Content, other.Comment, other.TTL)
			}
		})
	}
}

func (f *ownershipFleet) hzPreserved(t *testing.T, value, comment string, ttl int) {
	t.Helper()
	sets := f.hz.RRSets(ownerZone)
	for _, set := range sets {
		if set.Name == "web" && set.Type == "A" && set.TTL == ttl {
			for _, r := range set.Records {
				if r.Value == value && r.Comment == comment {
					return
				}
			}
		}
	}
	t.Fatalf("expected %s (%s, TTL %d) to survive, got %+v", value, comment, ttl, sets)
}

// After the dashboard edit the old identity no longer authorizes a write.
func TestDNSOwnershipHetznerMutation(t *testing.T) {
	for _, action := range []string{"ttl", "comment", "withdrawal"} {
		t.Run(action, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
			api := f.provs.Hetzner(testHZToken).(*dnsproviders.Hetzner)
			zone := dnsproviders.Zone{ID: f.first.ZoneID, Name: ownerZone}
			old, err := api.RecordByID(t.Context(), zone, f.first.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.hz.ReplaceRecordComment(ownerZone, "web", "A", ownerIP, "owner")
			switch action {
			case "ttl":
				_, err = api.ChangeTTL(t.Context(), zone, old, 300)
			case "comment":
				_, err = api.ChangeRecordComment(t.Context(), zone, old, "managed")
			case "withdrawal":
				err = f.pub.Withdraw(t.Context(), f.first.ID)
			}
			if err != nil && !errors.Is(err, dnsproviders.ErrOwnershipChanged) && !errors.Is(err, dnsproviders.ErrNotOurs) {
				t.Fatal(err)
			}
			f.hzPreserved(t, ownerIP, "owner", old.TTL)
		})
	}
}

// An unowned sibling can arrive while a server is out. Adding the server
// back must not reset the TTL of the owner's entire RRSet.
func TestDNSOwnershipHetznerPutBackSharedTTL(t *testing.T) {
	f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
	if err := f.pub.Withdraw(t.Context(), f.first.ID); err != nil {
		t.Fatal(err)
	}
	f.hz.RemoveRecordValue(ownerZone, "web", "A", "203.0.113.11")
	f.hz.AddRecord(ownerZone, "web", "A", "192.0.2.90", "owner", 300)
	f.hzPreserved(t, "192.0.2.90", "owner", 300)
	if err := f.pub.PutBack(t.Context(), f.first.ID); err != nil {
		t.Fatal(err)
	}
	f.hzPreserved(t, ownerIP, f.first.Comment, 300)
	f.hzPreserved(t, "192.0.2.90", "owner", 300)
}

func TestDNSOwnershipCloudflareMutation(t *testing.T) {
	for _, action := range []string{"ttl", "comment"} {
		t.Run(action, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			api := f.provs.Cloudflare(testCFToken).(*dnsproviders.Cloudflare)
			zone := dnsproviders.Zone{ID: f.first.ZoneID, Name: ownerZone}
			old, err := api.RecordByID(t.Context(), zone, f.first.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.cf.EditInPlace(ownerZone, old.ID, func(x *cftest.Record) { x.Content = "192.0.2.99"; x.Comment = "owner" })
			want := f.cfRecord(t, old.ID)
			if action == "ttl" {
				_, err = api.SetRecordTTL(t.Context(), zone, old, 300)
			} else {
				_, err = api.ChangeRecordComment(t.Context(), zone, old, "managed")
			}
			if err != nil {
				t.Log(err)
			}
			f.preserved(t, want)
		})
	}
}

// Both shipped providers can mark a commentless import. Finishing the
// move must also respect a comment added by the owner after import.
func TestDNSOwnershipFinishMoveWithoutComment(t *testing.T) {
	for _, kind := range []string{dnsprovider.Cloudflare, dnsprovider.Hetzner} {
		for _, edit := range []bool{false, true} {
			path := "unchanged"
			if edit {
				path = "edited"
			}
			t.Run(kind+"/"+path, func(t *testing.T) {
				f := liveFleet(t, kind, store.SQLite)
				ctx := t.Context()
				zone := dnsproviders.Zone{ID: f.first.ZoneID, Name: ownerZone}
				api, err := f.provs.APIFor(kind, f.token)
				if err != nil {
					t.Fatal(err)
				}
				dns := api.(dnsproviders.RecordAPI)
				const name = "import.example.com"
				r := f.route
				r.ID = "rte_import"
				r.After = &resourcev1.Route{Domain: name, Fleet: &resourcev1.RouteFleet{}, Publish: r.After.Publish}
				if kind == dnsprovider.Cloudflare {
					f.cf.Put(ownerZone, cftest.Record{Name: name, Type: "A", Content: ownerIP, TTL: 60})
				} else {
					f.hz.AddRecord(ownerZone, "import", "A", ownerIP, "", 60)
				}
				read := func() dnsproviders.Record {
					t.Helper()
					got, err := dns.RecordsAt(ctx, zone, name)
					if err != nil || len(got) != 1 {
						t.Fatalf("import: %+v, %v", got, err)
					}
					return got[0]
				}
				old := read()
				step := resource.ProviderStep{
					Action: resource.ProviderTakeOnRecord, Provider: kind, Name: name, ZoneID: zone.ID, Mode: "dns_move_take_on", ImportTTL: old.TTL,
					Record: &resource.ProviderRecord{ID: old.ID, Name: name, Type: "A", Content: ownerIP, Server: "one", TTL: old.TTL},
				}
				if _, err := f.pub.Apply(ctx, "chg_import", r, step); err != nil {
					t.Fatal(err)
				}
				if edit {
					if kind == dnsprovider.Cloudflare {
						f.cf.EditInPlace(ownerZone, old.ID, func(x *cftest.Record) { x.Comment = "owner" })
					} else {
						f.hz.ReplaceRecordComment(ownerZone, "import", "A", ownerIP, "owner")
					}
				}
				want := read()
				step.Mode = "dns_move_retain"
				step.Record.Comment = f.pub.Comment(r.ID)
				if _, err := f.pub.Apply(ctx, "chg_finish", r, step); err != nil {
					t.Fatal(err)
				}
				got := read()
				if edit {
					if got != want {
						t.Fatalf("owner's edit %+v became %+v", want, got)
					}
				} else if got.Comment != step.Record.Comment || got.Content != ownerIP || got.TTL != old.TTL {
					t.Fatalf("finish: %+v", got)
				}
			})
		}
	}
}

func TestDNSOwnershipHetznerPutBackCopiedIdentity(t *testing.T) {
	f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
	if err := f.pub.Withdraw(t.Context(), f.first.ID); err != nil {
		t.Fatal(err)
	}
	// Recreating the exact same wire value and comment recreates the ID.
	f.hz.AddRecord(ownerZone, "web", "A", ownerIP, f.first.Comment, f.first.TTL)
	if err := f.pub.PutBack(t.Context(), f.first.ID); !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		t.Fatalf("restoration over a replacement: %v", err)
	}
	if err := f.pub.Sync(t.Context(), dnsprovider.Hetzner); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(f.rows(t), func(row store.CloudflareRecord) bool {
		return row.ID == f.first.ID && row.State == store.CloudflareChanged
	}) {
		t.Fatalf("drift re-adopted the replacement: %+v", f.rows(t))
	}
	f.hzPreserved(t, ownerIP, f.first.Comment, f.first.TTL)
}

func TestEditedFleetRecordCanBeReviewedBesideOwnedSibling(t *testing.T) {
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	first := f.cf.Records(ownerZone)[0]
	f.cf.EditInPlace(ownerZone, first.ID, func(r *cftest.Record) { r.Content = "192.0.2.99" })
	check, err := f.pub.Check(t.Context(), publish.CheckAsk{Server: "one", Project: "prj_1", Name: ownerName, Admin: true})
	if err != nil || check == nil || check.State != dockwellv1.CloudflareName_CLOUDFLARE_NAME_TAKEN || check.RecordId != first.ID {
		t.Fatalf("takeover check: %+v, %v", check, err)
	}
}
