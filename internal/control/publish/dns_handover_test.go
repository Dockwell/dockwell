// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// Model a release after Start committed but before any destination writes.
// Use the same receipt transaction as the reviewed release step.
func (f *ownershipFleet) release(t *testing.T) error {
	t.Helper()
	ctx := t.Context()
	r := f.route
	to := dnsprovider.Hetzner
	if f.first.Provider == to {
		to = dnsprovider.Cloudflare
	}
	r.Before = &resourcev1.Route{Domain: ownerName, Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
		Provider: f.first.Provider, Way: r.After.Publish.Way, Move: &resourcev1.RouteDnsMove{Provider: to, Way: r.After.Publish.Way},
	}}
	r.After = &resourcev1.Route{Domain: ownerName, Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{
		Way: resourcev1.RouteWay_ROUTE_WAY_FRONT, ReleaseDnsMove: true,
	}}
	if err := f.db.Update(ctx, func(tx *store.Tx) error { return f.pub.PrepareDNSRelease(ctx, tx, "chg_release", r) }); err != nil {
		t.Fatal(err)
	}
	_, err := f.pub.Apply(ctx, "chg_release", r, resource.ProviderStep{Action: resource.ProviderReleaseDNS, Name: ownerName, Pending: "chg_release"})
	if err == nil && len(f.rows(t)) != 0 {
		t.Fatal("release left managed receipts")
	}
	return err
}

// Stop at the provider boundary, after the keeper picked the receipt. Run
// the overlapping operation synchronously so the ordering needs no sleeps.
type interleavedCloudflare struct {
	*dnsproviders.Cloudflare
	beforeDelete func()
	afterCreate  func(dnsproviders.Record)
}

func (a interleavedCloudflare) Delete(ctx context.Context, zone dnsproviders.Zone, id string) error {
	if a.beforeDelete != nil {
		a.beforeDelete()
	}
	return a.Cloudflare.Delete(ctx, zone, id)
}

func (a interleavedCloudflare) CreateRecord(ctx context.Context, zone dnsproviders.Zone, r dnsproviders.Record) (dnsproviders.Record, error) {
	got, err := a.Cloudflare.CreateRecord(ctx, zone, r)
	if err == nil && a.afterCreate != nil {
		a.afterCreate(got)
	}
	return got, err
}

func TestDNSOwnershipReleaseDuringWithdrawal(t *testing.T) {
	t.Skip("reproduces #1258: Cloudflare withdrawal after release")
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	want := f.cfRecord(t, f.first.ID)
	base := f.provs.Cloudflare
	var attempted bool
	var releaseErr error
	f.provs.Cloudflare = func(token string) dnsproviders.API {
		return interleavedCloudflare{Cloudflare: base(token).(*dnsproviders.Cloudflare), beforeDelete: func() {
			attempted = true
			releaseErr = f.release(t)
		}}
	}
	err := f.pub.Withdraw(t.Context(), f.first.ID)
	if !attempted {
		t.Fatalf("withdrawal never reached provider: %v", err)
	}
	if releaseErr != nil {
		t.Logf("handover blocked: %v", releaseErr)
		return
	}
	f.preserved(t, want)
}

func TestDNSOwnershipOrphanCleanup(t *testing.T) {
	t.Skip("reproduces #1258: Cloudflare orphan cleanup after an edit")
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	if err := f.pub.Withdraw(t.Context(), f.first.ID); err != nil {
		t.Fatal(err)
	}
	base := f.provs.Cloudflare
	var want cftest.Record
	f.provs.Cloudflare = func(token string) dnsproviders.API {
		return interleavedCloudflare{Cloudflare: base(token).(*dnsproviders.Cloudflare), afterCreate: func(got dnsproviders.Record) {
			// The response is still on its way back. The operator now
			// controls this address, and repoints it before cleanup.
			if err := f.release(t); err != nil {
				t.Fatal(err)
			}
			f.cf.EditInPlace(ownerZone, got.ID, func(r *cftest.Record) { r.Content = "192.0.2.99" })
			want = f.cfRecord(t, got.ID)
		}}
	}
	err := f.pub.PutBack(t.Context(), f.first.ID)
	if want.ID == "" {
		t.Fatalf("put-back never reached the create: %v", err)
	}
	f.preserved(t, want)
}

func TestDNSOwnershipHetznerTimeoutBeforeRelease(t *testing.T) {
	t.Skip("reproduces #1258: Hetzner removal settling after release")
	f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
	// Keep the exact remove_records request in flight. The client sees a
	// timeout, then hztest processes that request only after the release.
	base := f.provs.Hetzner
	var pending *http.Request
	var transport http.RoundTripper
	f.provs.Hetzner = func(token string) dnsproviders.API {
		h := base(token).(*dnsproviders.Hetzner)
		client := *h.Client.(*http.Client)
		transport = client.Transport
		client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(req.URL.Path, "/actions/remove_records") {
				return transport.RoundTrip(req)
			}
			defer req.Body.Close()
			pending = req.Clone(t.Context())
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			pending.Body = body
			return nil, context.DeadlineExceeded
		})
		h.Client = &client
		return h
	}
	if err := f.pub.Withdraw(t.Context(), f.first.ID); err == nil || pending == nil {
		t.Fatalf("expected timeout during removal, got %v", err)
	}
	f.hzPreserved(t, ownerIP, f.first.Comment, f.first.TTL)
	releaseErr := f.release(t)
	if releaseErr == nil {
		f.hz.ReplaceRecordComment(ownerZone, "web", "A", ownerIP, "owner")
	}
	resp, err := transport.RoundTrip(pending)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.Status)
	}
	if releaseErr != nil {
		t.Logf("handover blocked: %v", releaseErr)
		return
	}
	f.hzPreserved(t, ownerIP, "owner", f.first.TTL)
}

func TestDNSOwnershipRestoreOlderSnapshot(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, kind := range []string{dnsprovider.Cloudflare, dnsprovider.Hetzner} {
			t.Run(kind, func(t *testing.T) {
				t.Skip("reproduces #1258: withdrawal from a restored snapshot")
				f := liveFleet(t, kind, b)
				ctx := t.Context()
				path := filepath.Join(t.TempDir(), "backup.db")
				if _, err := f.db.SnapshotControl(ctx, path); err != nil {
					t.Fatal(err)
				}
				if err := f.release(t); err != nil {
					t.Fatal(err)
				}
				// As in controlbackup.Extract, hold DNS work in the staged
				// copy. The original plane has since handed these records off.
				if err := store.HoldDNSInSnapshot(ctx, path, f.now); err != nil {
					t.Fatal(err)
				}
				db, err := store.OpenExisting(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				providers := dnsproviders.New(db, secretstest.Keeper(db, resource.NewRegistry(dnsprovider.Type{})))
				providers.Cloudflare, providers.Hetzner = f.provs.Cloudflare, f.provs.Hetzner
				p := &publish.Publisher{DB: db, Providers: providers, Install: f.pub.Install}
				if err := p.Withdraw(ctx, f.first.ID); err != nil && !errors.Is(err, store.ErrDNSHeld) {
					t.Fatal(err)
				}
				if kind == dnsprovider.Cloudflare {
					f.preserved(t, cftest.Record{ID: f.first.ID, Name: ownerName, Type: "A", Content: ownerIP, Comment: f.first.Comment, TTL: f.first.TTL})
				} else {
					f.hzPreserved(t, ownerIP, f.first.Comment, f.first.TTL)
				}
			})
		}
	})
}

func TestDNSOwnershipReleasedTakeBack(t *testing.T) {
	for _, path := range []string{"original", "imported", "legacy", "new-id", "edited-comment", "same-comment-recovery"} {
		t.Run(path, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
			want := f.cfRecord(t, f.first.ID)
			if path == "imported" {
				// A reviewed import can already carry this route's comment.
				// Releasing it must not erase its provenance.
				row := f.first
				row.TakenOnAt = &row.CreatedAt
				if err := f.db.Update(t.Context(), func(tx *store.Tx) error { return tx.PutCloudflareRecord(t.Context(), row) }); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.release(t); err != nil {
				t.Fatal(err)
			}
			r := f.route
			r.Before = &resourcev1.Route{Domain: ownerName, Fleet: &resourcev1.RouteFleet{}, Publish: &resourcev1.RoutePublish{Way: resourcev1.RouteWay_ROUTE_WAY_FRONT}}
			switch path {
			case "legacy":
				ctx := t.Context()
				if err := f.db.Update(ctx, func(tx *store.Tx) error {
					rows, err := tx.ReleasedDNSRecordsOf(ctx, r.ID)
					if err != nil {
						return err
					}
					for _, row := range rows {
						if row.RecordID == want.ID {
							row.RecordID = ""
							return tx.PutReleasedDNSRecord(ctx, r.ID, row)
						}
					}
					return store.ErrNotFound
				}); err != nil {
					t.Fatal(err)
				}
			case "new-id":
				f.cf.Remove(ownerZone, want.ID)
				want.ID = f.cf.Put(ownerZone, want)
			case "edited-comment":
				f.cf.EditInPlace(ownerZone, want.ID, func(x *cftest.Record) { x.Comment = "owner" })
			case "same-comment-recovery":
				// While DNS was manual the first server changed IP. Its
				// operator updated the record, leaving the old comment.
				f.cf.EditInPlace(ownerZone, want.ID, func(x *cftest.Record) { x.Content = "192.0.2.99" })
				server := f.pub.Server
				f.pub.Server = func(ctx context.Context, id string) (publish.Facts, error) {
					if id == "one" {
						return publish.Facts{Name: "one", Public: []netip.Addr{netip.MustParseAddr("192.0.2.99")}}, nil
					}
					return server(ctx, id)
				}
			}
			want = f.cfRecord(t, want.ID)
			ctx := t.Context()
			plan, err := f.pub.Plan(ctx, "chg_reconnect", []revision.PublishRoute{r}, nil)
			if path == "same-comment-recovery" {
				if err == nil || !strings.Contains(err.Error(), "An admin can replace it") {
					t.Fatalf("reclaiming changed address: %v", err)
				}
				f.preserved(t, want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			access := resource.AccessCloudflareTakeover
			if path == "original" || path == "imported" {
				access = resource.AccessDNSTakeBack
			}
			reviewed := false
			for i := range plan[r.Ref] {
				step := &plan[r.Ref][i]
				if step.Provider == nil {
					continue
				}
				if step.Provider.Record != nil && step.Provider.Record.ID == want.ID {
					if path == "legacy" && !strings.Contains(step.Provider.Routing, "Released before this version") {
						t.Errorf("legacy release wording: %s", step.Provider.Routing)
					}
					reviewed = step.Provider.Action == resource.ProviderTakeOnRecord && len(step.HostAccess) == 1 && step.HostAccess[0].Kind == access
				}
				if _, err := f.pub.Apply(ctx, "chg_reconnect", r, *step.Provider); err != nil {
					t.Fatal(err)
				}
			}
			if !reviewed {
				t.Fatalf("missing reviewed adoption: %+v", plan[r.Ref])
			}
			receipts := f.rows(t)
			if !slices.ContainsFunc(receipts, func(row store.CloudflareRecord) bool {
				return row.ID == want.ID && (row.TakenOnAt == nil) == (path == "original")
			}) {
				t.Fatalf("wrong adoption state: %+v", receipts)
			}
			f.preserved(t, want)
		})
	}
}
