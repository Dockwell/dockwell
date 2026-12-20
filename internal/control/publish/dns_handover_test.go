// SPDX-License-Identifier: AGPL-3.0-only

package publish_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/cftest"
	"github.com/dockwell/dockwell/internal/control/dnswork"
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
	return f.releaseWithContext(t.Context(), t)
}

func (f *ownershipFleet) releaseWithContext(ctx context.Context, t *testing.T) error {
	t.Helper()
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

func TestReleaseWaitsForDNSLease(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := liveFleet(t, dnsprovider.Cloudflare, backend)
		ctx := t.Context()
		l := store.DNSLease{Provider: f.first.ProviderKind, ZoneID: f.first.ZoneID, Name: f.first.Name, Type: f.first.Type, Holder: "keeper"}
		if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.TakeDNSLease(ctx, &l) }); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		start := time.Now()
		time.AfterFunc(300*time.Millisecond, func() {
			done <- f.db.Update(ctx, func(tx *store.Tx) error { return tx.FenceDNSLease(ctx, l, true) })
		})
		err := f.release(t)
		elapsed := time.Since(start)
		if writerErr := <-done; writerErr != nil {
			t.Fatal(writerErr)
		}
		if err != nil || elapsed < 300*time.Millisecond {
			t.Fatalf("release after %s: %v", elapsed, err)
		}
	})
}

func TestDNSOwnershipReleaseDuringWithdrawal(t *testing.T) {
	f := liveFleet(t, dnsprovider.Cloudflare, store.SQLite)
	want := f.cfRecord(t, f.first.ID)
	base := f.provs.Cloudflare
	var attempted bool
	var releaseErr error
	f.provs.Cloudflare = func(token string) dnsproviders.API {
		return interleavedCloudflare{Cloudflare: base(token).(*dnsproviders.Cloudflare), beforeDelete: func() {
			attempted = true
			start := time.Now()
			releaseErr = f.release(t)
			if elapsed := time.Since(start); elapsed < 10*time.Second || elapsed > 15*time.Second {
				t.Fatalf("expected a bounded lease wait, got %s", elapsed)
			}
		}}
	}
	err := f.pub.Withdraw(t.Context(), f.first.ID)
	if !attempted {
		t.Fatalf("withdrawal never reached provider: %v", err)
	}
	if !errors.Is(releaseErr, store.ErrDNSLease) {
		f.preserved(t, want)
		t.Fatalf("release did not report the active writer: %v", releaseErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := f.release(t); err != nil {
		t.Fatalf("release after withdrawal: %v", err)
	}
}

func TestDNSOwnershipOrphanCleanup(t *testing.T) {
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
			wait, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			if err := f.releaseWithContext(wait, t); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("release during create should respect the caller's deadline: %v", err)
			}
			// Simulate the receipt being removed independently of release.
			// Cleanup must still re-read the returned ID after the response.
			if err := f.db.Update(t.Context(), func(tx *store.Tx) error { return tx.DeleteCloudflareRecord(t.Context(), f.first.ID) }); err != nil {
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
	checkPendingRemoval(t, "release")
}

func TestHetznerTimeoutBeforeDomainRemoval(t *testing.T) {
	checkPendingRemoval(t, "remove")
}

func TestHetznerEmergencyBypassesPendingRemoval(t *testing.T) {
	checkPendingRemoval(t, "emergency")
}

func TestHetznerRetriesUnknownRemovalAfterWindow(t *testing.T) {
	checkPendingRemoval(t, "retry")
}

func checkPendingRemoval(t *testing.T, ending string) {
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
			// This transport accepts the POST but delays delivery. Unlike a
			// failed dial it has written the complete request.
			httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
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
	if err := f.pub.Sync(t.Context(), dnsprovider.Hetzner); err != nil {
		t.Fatal(err)
	}
	firstRequest := pending
	if err := f.pub.Withdraw(t.Context(), f.first.ID); err == nil || pending != firstRequest {
		t.Fatalf("keeper retried an unsettled removal: %v", err)
	}
	if ending == "emergency" || ending == "retry" {
		f.provs.Hetzner = base
		var err error
		if ending == "retry" {
			f.now = f.now.Add(3 * time.Minute)
			err = f.pub.Withdraw(t.Context(), f.first.ID)
		} else {
			err = f.pub.WithdrawCompromised(t.Context(), f.first.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, set := range f.hz.RRSets(ownerZone) {
			for _, r := range set.Records {
				if r.Value == ownerIP {
					t.Fatal("address still live")
				}
			}
		}
		return
	}
	finish := func() error {
		if ending == "release" {
			return f.release(t)
		}
		r := f.first
		_, err := f.pub.Apply(t.Context(), "chg_remove", f.route, resource.ProviderStep{
			Action: resource.ProviderDeleteRecord, Provider: r.Provider, ProviderKind: dnsprovider.Hetzner, ZoneID: r.ZoneID, Name: r.Name,
			Record: &resource.ProviderRecord{ID: r.ID, Name: r.Name, Type: r.Type, Content: r.Content, Comment: r.Comment, TTL: r.TTL},
		})
		return err
	}
	releaseErr := finish()
	if !errors.Is(releaseErr, dnswork.ErrRemovalPending) || pending != firstRequest {
		t.Fatalf("%s bypassed the pending removal: %v", ending, releaseErr)
	}
	resp, err := transport.RoundTrip(pending)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.Status)
	}
	if err := finish(); err != nil {
		t.Fatalf("%s after confirmed removal: %v", ending, err)
	}
	if slices.ContainsFunc(f.rows(t), func(row store.CloudflareRecord) bool { return row.ID == f.first.ID }) {
		t.Fatal("finished removal retained the receipt")
	}
}

func TestDNSOwnershipRestoreOlderSnapshot(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, kind := range []string{dnsprovider.Cloudflare, dnsprovider.Hetzner} {
			t.Run(kind, func(t *testing.T) {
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
				if err := p.Withdraw(ctx, f.first.ID); !errors.Is(err, store.ErrDNSHeld) {
					t.Fatal(err)
				}
				if kind == dnsprovider.Cloudflare {
					f.preserved(t, cftest.Record{ID: f.first.ID, Name: ownerName, Type: "A", Content: ownerIP, Comment: f.first.Comment, TTL: f.first.TTL})
				} else {
					f.hzPreserved(t, ownerIP, f.first.Comment, f.first.TTL)
				}
				if err := db.Update(ctx, func(tx *store.Tx) error { return tx.ResumeDNSWork(ctx) }); err != nil {
					t.Fatal(err)
				}
				if err := p.Withdraw(ctx, f.first.ID); err != nil {
					t.Fatalf("withdraw after resume: %v", err)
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

func TestDNSRestoreHoldAllowsOnlyEmergencyWithdrawal(t *testing.T) {
	for _, kind := range []string{dnsprovider.Cloudflare, dnsprovider.Hetzner} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			f := liveFleet(t, kind, store.SQLite)
			if err := f.pub.Withdraw(ctx, f.first.ID); err != nil {
				t.Fatal(err)
			}
			var last store.CloudflareRecord
			for _, r := range f.rows(t) {
				if r.ID != f.first.ID {
					last = r
				}
			}
			if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "dns_guarded_held", []byte("1")) }); err != nil {
				t.Fatal(err)
			}
			for _, err := range []error{
				f.pub.PutBack(ctx, f.first.ID),
				f.pub.Readdress(ctx, last.ID, "192.0.2.90"),
				f.pub.EntryDNS(ctx, store.CloudAsset{Name: ownerName, Marker: "entry", IPv4: "192.0.2.91"}, true, nil),
				f.release(t),
			} {
				if !errors.Is(err, store.ErrDNSHeld) {
					t.Fatalf("expected a held write: %v", err)
				}
			}
			if err := f.pub.WithdrawCompromised(ctx, last.ID); err != nil {
				t.Fatal(err)
			}
			if len(f.cf.Records(ownerZone))+len(f.hz.RRSets(ownerZone)) != 0 {
				t.Fatal("last compromised address still live")
			}
		})
	}
}

func TestHetznerResumesRemovalByActionID(t *testing.T) {
	f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
	f.hz.AsyncActions = true
	base := f.provs.Hetzner
	var polls, posts int
	f.provs.Hetzner = func(token string) dnsproviders.API {
		h := base(token).(*dnsproviders.Hetzner)
		client := *h.Client.(*http.Client)
		rt := client.Transport
		client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.HasSuffix(req.URL.Path, "/actions/remove_records") {
				posts++
			}
			if strings.HasPrefix(req.URL.Path, "/v1/actions/") {
				polls++
				if polls == 1 {
					return nil, context.DeadlineExceeded
				}
			}
			return rt.RoundTrip(req)
		})
		h.Client = &client
		return h
	}
	if err := f.pub.Withdraw(t.Context(), f.first.ID); !errors.Is(err, dnswork.ErrRemovalPending) {
		t.Fatalf("lost poll: %v", err)
	}
	read := func() store.CloudflareRecord {
		for _, row := range f.rows(t) {
			if row.ID == f.first.ID {
				return row
			}
		}
		t.Fatal("lost receipt")
		return store.CloudflareRecord{}
	}
	if got := read(); got.WithdrawalActionID == 0 || got.State != store.CloudflareWithdrawing || got.AttemptUntil == nil || !got.AttemptUntil.Equal(f.now.Add(2*time.Minute)) {
		t.Fatalf("pending: %+v", got)
	}
	if err := f.pub.Sync(t.Context(), dnsprovider.Hetzner); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.WithdrawalActionID != 0 || got.State != store.CloudflareWithdrawn || polls != 2 || posts != 1 {
		t.Fatalf("final: %+v, polls %d posts %d", got, polls, posts)
	}
}

func TestHetznerDefiniteRemovalFailureRestoresReceipt(t *testing.T) {
	for _, failure := range []string{"rate limit", "failed action"} {
		t.Run(failure, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
			if failure == "rate limit" {
				f.hz.TooMany = func(path string) bool { return strings.HasSuffix(path, "/actions/remove_records") }
			} else {
				f.hz.AsyncActions = true
				f.hz.ActionErr = func(string) (string, string) { return "failed", "removal failed" }
			}
			if err := f.pub.Withdraw(t.Context(), f.first.ID); err == nil || errors.Is(err, dnswork.ErrRemovalPending) {
				t.Fatalf("definite failure: %v", err)
			}
			if !slices.ContainsFunc(f.rows(t), func(r store.CloudflareRecord) bool {
				return r.ID == f.first.ID && r.State == f.first.State && r.AttemptUntil == nil && r.WithdrawalActionID == 0
			}) {
				t.Fatalf("prior state not restored: %+v", f.rows(t))
			}
		})
	}
}

func TestHetznerActionDeadlineAndMissingAction(t *testing.T) {
	for _, scenario := range []string{"expired", "not_found", "failed polls", "changed zone"} {
		t.Run(scenario, func(t *testing.T) {
			f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
			ctx := t.Context()
			until := f.now.Add(2 * time.Minute)
			const action = 987654
			if err := f.db.Update(ctx, func(tx *store.Tx) error {
				if scenario == "changed zone" {
					old := f.first
					old.ZoneID = "previous-zone"
					if err := tx.PutCloudflareRecord(ctx, old); err != nil {
						return err
					}
				}
				return tx.SetWithdrawal(ctx, f.first.ID, store.CloudflareWithdrawing, action, &until, f.now)
			}); err != nil {
				t.Fatal(err)
			}
			guard := func() error {
				return f.db.Update(ctx, func(tx *store.Tx) error { return f.pub.CheckDNSRemoval(ctx, tx, f.route.ID) })
			}
			if err := guard(); !errors.Is(err, dnswork.ErrRemovalPending) {
				t.Fatalf("guard before deadline: %v", err)
			}
			if scenario == "failed polls" {
				var logs bytes.Buffer
				f.pub.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				f.hz.Maintenance = func(path string) bool { return strings.HasSuffix(path, "/actions/987654") }
				for range 2 {
					if err := f.pub.Sync(ctx, dnsprovider.Hetzner); err != nil {
						t.Fatal(err)
					}
				}
				if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), "maintenance") || !strings.Contains(logs.String(), ownerIP) {
					t.Fatalf("expected one warning with the cause: %s", logs.String())
				}
			}
			if scenario != "not_found" {
				f.now = until
				if err := guard(); err != nil {
					t.Fatalf("guard at deadline: %v", err)
				}
			}
			before := len(f.hz.Calls())
			err := f.pub.Withdraw(ctx, f.first.ID)
			if scenario == "changed zone" {
				if err == nil || errors.Is(err, dnswork.ErrRemovalPending) {
					t.Fatalf("unexpected scope result: %v", err)
				}
				f.hzPreserved(t, ownerIP, f.first.Comment, f.first.TTL)
				if !slices.ContainsFunc(f.rows(t), func(r store.CloudflareRecord) bool {
					return r.ID == f.first.ID && r.State == store.CloudflareUnreadable && r.WithdrawalActionID == 0 && r.AttemptUntil == nil
				}) {
					t.Fatalf("stuck receipt: %+v", f.rows(t))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			calls := f.hz.Calls()[before:]
			if polled := slices.Contains(calls, "GET /v1/actions/987654"); polled != (scenario == "not_found") {
				t.Fatalf("unexpected action polling: %v", calls)
			}
			if !slices.ContainsFunc(calls, func(call string) bool { return strings.HasSuffix(call, "/actions/remove_records") }) {
				t.Fatalf("live address was not withdrawn: %v", calls)
			}
			if err := f.pub.PutBack(ctx, f.first.ID); err != nil {
				t.Fatal(err)
			}
			f.hzPreserved(t, ownerIP, f.first.Comment, f.first.TTL)
		})
	}
}

func TestHetznerSettledDomainRemovalRetiresNonFleetReceipt(t *testing.T) {
	ctx := t.Context()
	f := liveFleet(t, dnsprovider.Hetzner, store.SQLite)
	site := retrySite(f)
	if _, err := f.pub.Apply(ctx, "chg_site", site, singleDNSWrite(t, f, "chg_site", site)); err != nil {
		t.Fatal(err)
	}
	const backup = `{"type":"A","name":"site.example.com","content":"192.0.2.123","ttl":300}`
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(ctx, site.ID)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].Fleet {
			t.Fatalf("expected a non-fleet record: %+v", rows)
		}
		row := rows[0]
		row.Replaced = backup
		if err := tx.PutCloudflareRecord(ctx, row); err != nil {
			return err
		}
		until := f.now.Add(time.Minute)
		return tx.SetWithdrawal(ctx, row.ID, store.CloudflareWithdrawing, 987654, &until, f.now)
	}); err != nil {
		t.Fatal(err)
	}
	f.hz.RemoveRecordValue(ownerZone, "site", "A", ownerIP)
	if err := f.pub.Sync(ctx, dnsprovider.Hetzner); err != nil {
		t.Fatal(err)
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(ctx, site.ID)
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			t.Fatalf("retained a deleted domain: %+v", rows)
		}
		kept, err := tx.CloudflarePendingOf(ctx, site.ID)
		if len(kept) != 1 || kept[0].Replaced != backup {
			t.Fatalf("lost backup: %+v", kept)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
