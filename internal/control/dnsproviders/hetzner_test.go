// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnsproviders/hztest"
)

const (
	hzRWToken = "hz-rw-token-0123456789abcdefghijklmnopqrstuvwxyz"
	hzROToken = "hz-ro-token-0123456789abcdefghijklmnopqrstuvwxyz"
)

func newHetznerTest(t *testing.T, zones ...string) (*hztest.API, *dnsproviders.Hetzner) {
	t.Helper()
	fake := hztest.New(hzRWToken, zones...)
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	client := &dnsproviders.Hetzner{
		Token:        hzRWToken,
		Base:         srv.URL + "/v1",
		Client:       srv.Client(),
		PollInterval: time.Millisecond,
	}
	return fake, client
}

func TestHetznerCheckAndTokenRights(t *testing.T) {
	t.Parallel()
	fake, rw := newHetznerTest(t, "example.com", "example.org")
	fake.Tokens[hzROToken] = hztest.Token{Write: false}
	fake.AddZone("secondary.example.net", "secondary", 3600)

	// Read-only list without zones returns all reachable zones.
	res := dnsproviders.Check(t.Context(), rw, nil)
	if res.State != dnsproviders.Reaches {
		t.Fatalf("Check(no zones) = %+v, want Reaches", res)
	}
	if !slices.Equal(res.Reaches, []string{"example.com", "example.org", "secondary.example.net"}) {
		t.Fatalf("Reaches = %v", res.Reaches)
	}

	// Write check writes a TXT probe and cleans it up.
	res = dnsproviders.Check(t.Context(), rw, []string{"example.com"})
	if res.State != dnsproviders.Writes {
		t.Fatalf("Check(example.com) = %+v, want Writes", res)
	}
	if left := fake.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("probe TXT left behind: %v", left)
	}

	// Token without DNS write rights is refused with a fix naming Hetzner Console.
	ro := &dnsproviders.Hetzner{Token: hzROToken, Base: rw.Base, Client: rw.Client, PollInterval: time.Millisecond}
	res = dnsproviders.Check(t.Context(), ro, []string{"example.com"})
	if res.State != dnsproviders.CantWrite {
		t.Fatalf("read-only Check = %+v, want CantWrite", res)
	}
	if len(res.Zones) != 1 || res.Zones[0].Writes || !strings.Contains(res.Zones[0].Detail, "Read & Write") {
		t.Fatalf("read-only zone detail = %+v, want Read & Write fix", res.Zones)
	}
	if left := fake.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("read-only check left records: %v", left)
	}

	// Secondary zone is refused before attempting a write.
	res = dnsproviders.Check(t.Context(), rw, []string{"secondary.example.net"})
	if res.State != dnsproviders.CantWrite {
		t.Fatalf("secondary zone Check = %+v, want CantWrite", res)
	}
	if len(res.Zones) != 1 || !strings.Contains(res.Zones[0].Detail, "secondary zone") {
		t.Fatalf("secondary zone detail = %+v", res.Zones)
	}

	// Wrong token is refused.
	bad := &dnsproviders.Hetzner{Token: "wrong-token", Base: rw.Base, Client: rw.Client, PollInterval: time.Millisecond}
	res = dnsproviders.Check(t.Context(), bad, []string{"example.com"})
	if res.State != dnsproviders.Refused {
		t.Fatalf("wrong token Check = %+v, want Refused", res)
	}

	// Missing zone reports zone not found.
	res = dnsproviders.Check(t.Context(), rw, []string{"missing.example.net"})
	if res.State != dnsproviders.CantWrite || len(res.Zones) != 1 || !strings.Contains(res.Zones[0].Detail, "doesn't reach") {
		t.Fatalf("missing zone Check = %+v", res)
	}

	// Rate-limited token returns Unreachable with rate-limit detail.
	fake.TooMany = func(string) bool { return true }
	res = dnsproviders.Check(t.Context(), rw, []string{"example.com"})
	if res.State != dnsproviders.Unreachable || !strings.Contains(res.Detail, "Too many requests") {
		t.Fatalf("rate-limited Check = %+v", res)
	}
}

func TestHetznerRecordsTTLMultiValueAndAsync(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	fake.AsyncActions = true

	zones, err := client.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %v, %v", zones, err)
	}
	z := zones[0]

	// Create two A records at app.example.com with 60 s fleet TTL.
	r1, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "app.example.com", Content: "203.0.113.10", TTL: 60, Comment: "dockwell inst rte_1",
	})
	if err != nil {
		t.Fatalf("CreateRecord r1: %v", err)
	}
	r2, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "app.example.com", Content: "203.0.113.11", TTL: 60, Comment: "dockwell inst rte_1",
	})
	if err != nil {
		t.Fatalf("CreateRecord r2: %v", err)
	}
	if r1.TTL != 60 || r2.TTL != 60 {
		t.Fatalf("TTLs = %d, %d, want 60", r1.TTL, r2.TTL)
	}

	// Verify RRSet on Hetzner carries TTL 60 and both addresses.
	rrsets := fake.RRSets("example.com")
	if len(rrsets) != 1 || rrsets[0].TTL != 60 || len(rrsets[0].Records) != 2 {
		t.Fatalf("fake RRSets = %+v", rrsets)
	}

	// Verify RecordsAt, ZoneRecords, RecordsCommented, RecordByID.
	at, err := client.RecordsAt(t.Context(), z, "app.example.com")
	if err != nil || len(at) != 2 {
		t.Fatalf("RecordsAt = %v, %v", at, err)
	}
	commented, err := client.RecordsCommented(t.Context(), z, "dockwell inst ")
	if err != nil || len(commented) != 2 {
		t.Fatalf("RecordsCommented = %v, %v", commented, err)
	}
	got, err := client.RecordByID(t.Context(), z, r1.ID)
	if err != nil || got.Content != "203.0.113.10" || got.TTL != 60 {
		t.Fatalf("RecordByID = %+v, %v", got, err)
	}

	// Deleting r1 removes ONLY r1 and leaves r2 intact on the RRSet.
	if err := client.Delete(t.Context(), z, r1.ID); err != nil {
		t.Fatalf("Delete r1: %v", err)
	}
	remaining, err := client.RecordsAt(t.Context(), z, "app.example.com")
	if err != nil || len(remaining) != 1 || remaining[0].Content != "203.0.113.11" {
		t.Fatalf("after deleting r1, remaining = %+v, %v", remaining, err)
	}

	// TTL below 60 s is clamped to Hetzner's 60 s minimum.
	clamped, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "AAAA", Name: "app.example.com", Content: "2001:db8::10", TTL: 30, Comment: "dockwell inst rte_1",
	})
	if err != nil || clamped.TTL != 60 {
		t.Fatalf("clamped TTL = %+v, %v", clamped, err)
	}

	// Protected RRSet refuses modification with Protected() (423, not Denied()).
	fake.AddRecord("example.com", "locked", "A", "198.51.100.1", "", 300)
	fake.Protect("example.com", "locked", "A", true)
	_, err = client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "locked.example.com", Content: "203.0.113.20", TTL: 60,
	})
	var apiErr *dnsproviders.APIError
	if !errors.As(err, &apiErr) || !apiErr.Protected() || apiErr.Denied() {
		t.Fatalf("protected RRSet err = %v, want Protected (and not Denied) APIError", err)
	}
}

func TestHetznerTXTDNS01QuotingAndCleanup(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")

	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z := zones[0]

	// Append two TXT tokens at _acme-challenge.example.com (wildcard + apex order).
	id1, err := client.AppendTXT(t.Context(), z, "_acme-challenge.example.com", "token-apex-1234567890")
	if err != nil {
		t.Fatalf("AppendTXT 1: %v", err)
	}
	id2, err := client.AppendTXT(t.Context(), z, "_acme-challenge.example.com", "token-wild-0987654321")
	if err != nil {
		t.Fatalf("AppendTXT 2: %v", err)
	}
	// Verify Hetzner wire format has quoted TXT values.
	rrsets := fake.RRSets("example.com")
	if len(rrsets) != 1 || len(rrsets[0].Records) != 2 || !strings.HasPrefix(rrsets[0].Records[0].Value, `"`) {
		t.Fatalf("wire TXT rrsets = %+v", rrsets)
	}

	// TXTAt returns unquoted clean values.
	txts, err := client.TXTAt(t.Context(), z, "_acme-challenge.example.com")
	if err != nil || len(txts) != 2 {
		t.Fatalf("TXTAt = %v, %v", txts, err)
	}
	var vals []string
	for _, tx := range txts {
		vals = append(vals, tx.Value)
	}
	slices.Sort(vals)
	if !slices.Equal(vals, []string{"token-apex-1234567890", "token-wild-0987654321"}) {
		t.Fatalf("TXTAt values = %v", vals)
	}

	// Clean up both TXT records and verify nothing remains.
	if err := client.Delete(t.Context(), z, id1); err != nil {
		t.Fatalf("Delete id1: %v", err)
	}
	if err := client.Delete(t.Context(), z, id2); err != nil {
		t.Fatalf("Delete id2: %v", err)
	}
	if left := fake.RRSets("example.com"); len(left) != 0 {
		t.Fatalf("TXT cleanup left records behind: %v", left)
	}
}

func TestHetznerCapabilities(t *testing.T) {
	t.Parallel()
	_, client := newHetznerTest(t, "example.com")

	caps := client.CheckCapabilitiesForZones(t.Context(), []dnsproviders.Zone{{ID: "1", Name: "example.com"}}, true)
	if caps.DNS != dnsproviders.Has || caps.MakesTokens || caps.SupportsTunnels || caps.SupportsZoneSettings || caps.SupportsOwnRights {
		t.Fatalf("CheckCapabilitiesForZones(writes=true) = %+v", caps)
	}
	capsUnknown := client.CheckCapabilitiesForZones(t.Context(), []dnsproviders.Zone{{ID: "1", Name: "example.com"}}, false)
	if capsUnknown.DNS != dnsproviders.Unknown || capsUnknown.DNSDetail == "" || capsUnknown.FixURL == "" {
		t.Fatalf("CheckCapabilitiesForZones(writes=false) = %+v", capsUnknown)
	}
}

// H2: An operator replacing a Dockwell-managed A record with the same IP under
// another comment gets a distinct ID and Delete refuses to remove it.
func TestHetznerOwnershipCommentAndExactWireTXT(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z := zones[0]

	ours, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "app.example.com", Content: "203.0.113.10", TTL: 60, Comment: "dockwell inst rte_1",
	})
	if err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	// Operator replaces our record with the exact same IP under a manual comment.
	fake.ReplaceRecordComment("example.com", "app", "A", "203.0.113.10", "managed by hand")

	live, err := client.RecordsAt(t.Context(), z, "app.example.com")
	if err != nil || len(live) != 1 {
		t.Fatalf("RecordsAt = %+v, %v", live, err)
	}
	if live[0].ID == ours.ID {
		t.Fatalf("operator replacement collided with Dockwell record ID %q", ours.ID)
	}
	if err := client.Delete(t.Context(), z, ours.ID); !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		t.Fatalf("Delete on operator replacement = %v, want ErrOwnershipChanged", err)
	}
	// Operator's record must still be live at Hetzner.
	if rrsets := fake.RRSets("example.com"); len(rrsets) != 1 || len(rrsets[0].Records) != 1 || rrsets[0].Records[0].Comment != "managed by hand" {
		t.Fatalf("operator replacement was modified or deleted: %+v", rrsets)
	}

	// Exact TXT wire representation: multi-chunk `"foo" "bar"` and `"foobar"` get distinct IDs.
	fake.AddRecord("example.com", "txt", "TXT", `"foo" "bar"`, "", 300)
	fake.AddRecord("example.com", "txt", "TXT", `"foobar"`, "", 300)
	txts, err := client.TXTAt(t.Context(), z, "txt.example.com")
	if err != nil || len(txts) != 2 {
		t.Fatalf("TXTAt = %+v, %v", txts, err)
	}
	if txts[0].ID == txts[1].ID {
		t.Fatalf("distinct TXT wire forms collided on ID %q", txts[0].ID)
	}
	if err := client.Delete(t.Context(), z, txts[0].ID); err != nil {
		t.Fatalf("Delete first TXT wire form: %v", err)
	}
	after, err := client.TXTAt(t.Context(), z, "txt.example.com")
	if err != nil || len(after) != 1 || after[0].ID != txts[1].ID {
		t.Fatalf("after deleting first TXT wire form, got %+v, %v", after, err)
	}
}

// H3 + M1: Existing RRSet with different explicit TTL accepts AppendTXT (preserving
// existing TTL) and CreateRecord (reconciling TTL in place via change_ttl), and
// ChangeTTL updates TTL without deleting the record.
func TestHetznerExistingRRSetTTLAndChangeTTL(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z := zones[0]

	// Pre-existing 3600 s _acme-challenge TXT RRSet (M1).
	fake.AddRecord("example.com", "_acme-challenge", "TXT", `"existing-token"`, "", 3600)
	id, err := client.AppendTXT(t.Context(), z, "_acme-challenge.example.com", "new-acme-token")
	if err != nil {
		t.Fatalf("AppendTXT on existing 3600 s RRSet failed: %v", err)
	}
	rrs := fake.RRSets("example.com")
	if len(rrs) != 1 || rrs[0].TTL != 3600 || len(rrs[0].Records) != 2 {
		t.Fatalf("existing TXT RRSet TTL not preserved: %+v", rrs)
	}
	if err := client.Delete(t.Context(), z, id); err != nil {
		t.Fatalf("Delete new TXT: %v", err)
	}

	// Pre-existing 3600 s A RRSet: adding a fleet 60 s A record must not fail with
	// invalid_input and must reconcile TTL to 60 s.
	fake.AddRecord("example.com", "fleet", "A", "203.0.113.10", "dockwell inst rte_1", 3600)
	r2, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "fleet.example.com", Content: "203.0.113.11", TTL: 60, Comment: "dockwell inst rte_1",
	})
	if err != nil {
		t.Fatalf("CreateRecord on existing 3600 s A RRSet failed: %v", err)
	}
	if r2.TTL != 60 {
		t.Fatalf("r2.TTL = %d, want 60", r2.TTL)
	}

	// ChangeTTL updates TTL in place without removing records (H3).
	updated, err := client.ChangeTTL(t.Context(), z, r2, 120)
	if err != nil {
		t.Fatalf("ChangeTTL: %v", err)
	}
	if updated.ID != r2.ID || updated.TTL != 120 {
		t.Fatalf("ChangeTTL = %+v, want same ID %q and TTL 120", updated, r2.ID)
	}
	for _, a := range fake.Asked {
		if strings.Contains(a, "/rrsets/fleet/A/actions/remove_records") {
			t.Fatalf("ChangeTTL called remove_records: %v", fake.Asked)
		}
	}
}

// H8: Hetzner distinguishes a missing RRSet in a reachable pinned zone from a
// missing/deleted zone.
func TestHetznerMissingRRSetVsMissingZone(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z := zones[0]

	rec, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "gone.example.com", Content: "203.0.113.10", TTL: 60, Comment: "dockwell inst rte_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.RemoveRecordValue("example.com", "gone", "A", "203.0.113.10")

	// Missing RRSet inside existing pinned zone -> NotFound() == true.
	_, err = client.RecordByID(t.Context(), z, rec.ID)
	var apiErr *dnsproviders.APIError
	if !errors.As(err, &apiErr) || !apiErr.NotFound() {
		t.Fatalf("missing RRSet in existing zone = %v, want NotFound() == true", err)
	}

	// Deleted/missing pinned zone -> NotFound() == false (must not look like record already gone).
	fake.DeleteZone("example.com")
	_, err = client.RecordByID(t.Context(), z, rec.ID)
	if !errors.As(err, &apiErr) || apiErr.NotFound() {
		t.Fatalf("missing pinned zone = %v, want APIError with NotFound() == false", err)
	}
	if err := client.Delete(t.Context(), z, rec.ID); !errors.As(err, &apiErr) || apiErr.NotFound() {
		t.Fatalf("Delete on missing pinned zone = %v, want APIError with NotFound() == false", err)
	}
}

// M6: Hetzner error codes (maintenance, quota, locked, protected, conflict,
// secondary reads, RateLimit-Reset) each map to their own outcome and fix.
func TestHetznerDocumentedErrorMappingAndRateLimitHeaders(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	fake.AddZone("sec.example.net", "secondary", 3600)
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var primary, secondary dnsproviders.Zone
	for _, z := range zones {
		if z.Name == "example.com" {
			primary = z
		} else {
			secondary = z
		}
	}

	// Secondary zone RRSet read returns 422 incorrect_zone_mode.
	_, err = client.RecordsAt(t.Context(), secondary, "app.sec.example.net")
	var apiErr *dnsproviders.APIError
	if !errors.As(err, &apiErr) || !apiErr.WrongZoneMode() || apiErr.Denied() {
		t.Fatalf("secondary RecordsAt = %v, want WrongZoneMode (not Denied)", err)
	}

	// 403 maintenance maps to Maintenance(), not Denied().
	fake.Maintenance = func(asked string) bool { return strings.Contains(asked, "add_records") }
	res := dnsproviders.Check(t.Context(), client, []string{"example.com"})
	if res.State != dnsproviders.CantWrite || res.DeniedWrite || !strings.Contains(res.Detail, "maintenance") {
		t.Fatalf("maintenance Check = %+v", res)
	}
	fake.Maintenance = nil

	// 403 resource_limit_exceeded maps to QuotaExceeded(), not Denied().
	fake.QuotaExceeded = func(asked string) bool { return strings.Contains(asked, "add_records") }
	res = dnsproviders.Check(t.Context(), client, []string{"example.com"})
	if res.State != dnsproviders.CantWrite || res.DeniedWrite || !strings.Contains(res.Detail, "record limit") {
		t.Fatalf("quota Check = %+v", res)
	}
	fake.QuotaExceeded = nil

	// 423 locked retries transiently; sustained locked returns Locked(), not Denied().
	fake.Locked = func(asked string) bool { return strings.Contains(asked, "add_records") }
	res = dnsproviders.Check(t.Context(), client, []string{"example.com"})
	if res.State != dnsproviders.CantWrite || res.DeniedWrite || !strings.Contains(res.Detail, "locked") {
		t.Fatalf("locked Check = %+v", res)
	}
	fake.Locked = nil

	// 409 conflict retries transiently; sustained conflict returns ConcurrentConflict(), not Denied().
	fake.Conflict = func(asked string) bool { return strings.Contains(asked, "add_records") }
	res = dnsproviders.Check(t.Context(), client, []string{"example.com"})
	if res.State != dnsproviders.CantWrite || res.DeniedWrite || !strings.Contains(res.Detail, "same time") {
		t.Fatalf("conflict Check = %+v", res)
	}
	fake.Conflict = nil

	// RateLimit-Reset header is parsed onto APIError.
	reset := time.Now().Add(45 * time.Second).Unix()
	fake.RateLimitReset = reset
	fake.TooMany = func(string) bool { return true }
	_, err = client.RecordsAt(t.Context(), primary, "app.example.com")
	if !errors.As(err, &apiErr) || !apiErr.RateLimited() || apiErr.ResetAt.Unix() != reset || apiErr.RetryAfter <= 0 {
		t.Fatalf("429 with RateLimit-Reset = %+v, want ResetAt %d and RetryAfter > 0", apiErr, reset)
	}
}

// H9: Probe cleanup failure retries automatically, never tells the person to
// delete it by hand or uses Cloudflare's DNS:Edit wording for Hetzner, and
// queues exact value-scoped cleanup for DrainProbeCleanups.
func TestHetznerProbeCleanupRetryAndWording(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	// Fail remove_records with 429 so immediate retries exhaust and queue cleanup.
	fake.TooMany = func(asked string) bool { return strings.Contains(asked, "remove_records") }

	res := dnsproviders.Check(t.Context(), client, []string{"example.com"})
	if res.State != dnsproviders.CantWrite {
		t.Fatalf("Check with 429 on cleanup = %+v, want CantWrite", res)
	}
	if strings.Contains(res.Detail, "DNS:Edit") || strings.Contains(strings.ToLower(res.Detail), "delete it at the provider") {
		t.Fatalf("probe cleanup detail leaked Cloudflare or manual-delete wording: %q", res.Detail)
	}
	if len(res.PendingCleanups) != 1 {
		t.Fatalf("PendingCleanups = %+v, want 1 queued probe cleanup", res.PendingCleanups)
	}
	// Seed an unrelated TXT value at the exact same probe name to prove cleanup
	// removes ONLY Dockwell's generated value.
	probeRRName := strings.TrimSuffix(res.PendingCleanups[0].Name, ".example.com")
	fake.AddRecord("example.com", probeRRName, "TXT", `"keep-unrelated-value"`, "", 60)

	// Once rate limit clears, DrainProbeCleanups deletes ONLY our probe value.
	fake.TooMany = nil
	provs := &dnsproviders.Providers{}
	provs.QueueProbeCleanups("team-hz", "hetzner", res.PendingCleanups)
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// C9: A different connection of the same kind must NOT drain team-hz's queued probe.
	provs.DrainProbeCleanups(t.Context(), "other-hz", "hetzner", client, zones)
	if left := provs.PendingProbeCleanups(); len(left) != 1 {
		t.Fatalf("other connection drained team-hz's probe! left = %+v", left)
	}
	provs.DrainProbeCleanups(t.Context(), "team-hz", "hetzner", client, zones)
	if left := provs.PendingProbeCleanups(); len(left) != 0 {
		t.Fatalf("pending cleanups still queued after drain: %+v", left)
	}
	txts, err := client.TXTAt(t.Context(), zones[0], res.PendingCleanups[0].Name)
	if err != nil || len(txts) != 1 || txts[0].Value != "keep-unrelated-value" {
		t.Fatalf("after probe cleanup drain, TXT records = %+v, %v; want only keep-unrelated-value", txts, err)
	}
}

// C2: DeleteKeepingOne verifies ownership and sibling existence from the same
// final RRSet read, refusing to remove the last live value even if a sibling
// vanished after an earlier list.
func TestHetznerDeleteKeepingOneUsesSameFinalReadAndRefusesLast(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z := zones[0]
	r1, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "fleet.example.com", Content: "203.0.113.10", TTL: 60, Comment: "dockwell ins_1 rte_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "fleet.example.com", Content: "203.0.113.11", TTL: 60, Comment: "dockwell ins_1 rte_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Remove sibling r2 directly at the stand-in right before DeleteKeepingOne.
	fake.RemoveRecordValue("example.com", "fleet", "A", "203.0.113.11")
	_ = r2

	err = client.DeleteKeepingOne(t.Context(), z, r1.ID)
	if !errors.Is(err, dnsproviders.ErrLastLiveRecord) {
		t.Fatalf("DeleteKeepingOne on last live value = %v, want ErrLastLiveRecord", err)
	}
	live, err := client.RecordsAt(t.Context(), z, "fleet.example.com")
	if err != nil || len(live) != 1 || live[0].Content != "203.0.113.10" {
		t.Fatalf("last live A value must remain untouched: %+v, %v", live, err)
	}

	// Re-add sibling; now DeleteKeepingOne removes r1 and leaves the sibling.
	if _, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "fleet.example.com", Content: "203.0.113.11", TTL: 60, Comment: "dockwell ins_1 rte_1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := client.DeleteKeepingOne(t.Context(), z, r1.ID); err != nil {
		t.Fatalf("DeleteKeepingOne with live sibling failed: %v", err)
	}
	live, err = client.RecordsAt(t.Context(), z, "fleet.example.com")
	if err != nil || len(live) != 1 || live[0].Content != "203.0.113.11" {
		t.Fatalf("after DeleteKeepingOne with sibling, live = %+v, %v", live, err)
	}
}

// C4: RecordByID distinguishes a live value whose comment was edited externally
// (ErrOwnershipChanged) from an absent record (NotFound).
func TestHetznerRecordByIDDistinguishesChangedCommentFromAbsence(t *testing.T) {
	t.Parallel()
	fake, client := newHetznerTest(t, "example.com")
	zones, err := client.Zones(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	z := zones[0]
	rec, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "app.example.com", Content: "203.0.113.20", TTL: 60, Comment: "dockwell ins_1 rte_c4",
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.ReplaceRecordComment("example.com", "app", "A", "203.0.113.20", "operator-edited")

	_, err = client.RecordByID(t.Context(), z, rec.ID)
	if !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		t.Fatalf("RecordByID after comment edit = %v, want ErrOwnershipChanged", err)
	}
	var apiErr *dnsproviders.APIError
	if errors.As(err, &apiErr) && apiErr.NotFound() {
		t.Fatalf("RecordByID after comment edit must NOT be NotFound(): %v", err)
	}
}

// C7: CreateRecord confirms the wire value Hetzner returned (such as a
// compressed IPv6 spelling) before saving the receipt, and matches addresses
// canonically on RecordByID and Delete.
func TestHetznerSavesReturnedCompressedIPv6AndMatchesCanonically(t *testing.T) {
	t.Parallel()
	type rrRec struct {
		Value   string `json:"value"`
		Comment string `json:"comment"`
	}
	var stored []rrRec
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones/1/rrsets/v6/AAAA":
			if len(stored) == 0 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"rrset not found"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rrset": map[string]any{"id": "v6/AAAA", "name": "v6", "type": "AAAA", "ttl": 60, "records": stored},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones/1":
			_, _ = w.Write([]byte(`{"zone":{"id":1,"name":"example.com","mode":"primary","ttl":3600}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/zones/1/rrsets/v6/AAAA/actions/add_records":
			// Simulate Hetzner compressing the submitted IPv6 wire spelling.
			stored = []rrRec{{Value: "2001:db8::1", Comment: "dockwell ins_1 rte_v6"}}
			_, _ = w.Write([]byte(`{"action":{"id":1,"status":"success"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/zones/1/rrsets/v6/AAAA/actions/remove_records":
			var req struct {
				Records []rrRec `json:"records"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Records) != 1 || req.Records[0].Value != "2001:db8::1" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"value mismatch"}}`))
				return
			}
			stored = nil
			_, _ = w.Write([]byte(`{"action":{"id":2,"status":"success"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client := &dnsproviders.Hetzner{Token: "tok", Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	z := dnsproviders.Zone{ID: "1", Name: "example.com", DefaultTTL: 3600}
	created, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "AAAA", Name: "v6.example.com", Content: "2001:0db8:0000:0000:0000:0000:0000:0001", TTL: 60, Comment: "dockwell ins_1 rte_v6",
	})
	if err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if created.Content != "2001:db8::1" {
		t.Fatalf("created.Content = %q, want returned compressed 2001:db8::1", created.Content)
	}
	if _, err := client.RecordByID(t.Context(), z, created.ID); err != nil {
		t.Fatalf("RecordByID on returned ID: %v", err)
	}
	if err := client.Delete(t.Context(), z, created.ID); err != nil {
		t.Fatalf("Delete on returned ID: %v", err)
	}
}

// C8: A JSON 404 not_found from remove_records while the zone, RRSet, and
// managed value still exist must NOT be classified as RecordMissing / NotFound.
func TestHetznerMissingDeleteEndpointDoesNotMarkRecordGone(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones/1":
			_, _ = w.Write([]byte(`{"zone":{"id":1,"name":"example.com","mode":"primary","ttl":3600}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones/1/rrsets":
			_, _ = w.Write([]byte(`{"rrsets":[{"id":"app/A","name":"app","type":"A","ttl":60,"records":[{"value":"203.0.113.10","comment":"dockwell ins_1 rte_c8"}]}],"meta":{"pagination":{"page":1,"per_page":50,"next_page":null}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones/1/rrsets/app/A":
			_, _ = w.Write([]byte(`{"rrset":{"id":"app/A","name":"app","type":"A","ttl":60,"records":[{"value":"203.0.113.10","comment":"dockwell ins_1 rte_c8"}]}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/zones/1/rrsets/app/A/actions/remove_records":
			// Simulate broken/missing action endpoint while the live record stays intact.
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"unknown action endpoint"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	client := &dnsproviders.Hetzner{Token: "tok", Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	z := dnsproviders.Zone{ID: "1", Name: "example.com", DefaultTTL: 3600}
	recs, err := client.RecordsAt(t.Context(), z, "app.example.com")
	if err != nil || len(recs) != 1 {
		t.Fatalf("RecordsAt = %+v, %v", recs, err)
	}
	err = client.Delete(t.Context(), z, recs[0].ID)
	var apiErr *dnsproviders.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("Delete err = %v, want *APIError", err)
	}
	if apiErr.NotFound() {
		t.Fatalf("missing remove_records endpoint with live record still present was misclassified as NotFound(): %+v", apiErr)
	}
}

// C9: DrainProbeCleanups merges results atomically without overwriting items
// enqueued concurrently, and ambiguous add failures retain cleanup intents.
func TestProbeCleanupQueueMergesConcurrentlyAndRetainsAmbiguousAdd(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	var firstOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones":
			_, _ = w.Write([]byte(`{"zones":[{"id":1,"name":"example.com","mode":"primary","ttl":3600}],"meta":{"pagination":{"page":1,"per_page":50,"next_page":null}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/zones/1":
			_, _ = w.Write([]byte(`{"zone":{"id":1,"name":"example.com","mode":"primary","ttl":3600}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/actions/add_records"):
			// Ambiguous 502 on add_records (record not visible yet on immediate read).
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"code":"server_error","message":"gateway timeout"}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "probe-a"):
			firstOnce.Do(func() {
				close(started)
				<-release
			})
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"rrset not found"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"rrset not found"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	client := &dnsproviders.Hetzner{Token: "tok", Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	z := dnsproviders.Zone{ID: "1", Name: "example.com"}

	// Part 1: Ambiguous add failure retains a pending cleanup intent even when
	// immediate TXTAt saw nothing.
	res := dnsproviders.Check(t.Context(), client, []string{"example.com"})
	if len(res.PendingCleanups) != 1 {
		t.Fatalf("ambiguous add_records 502 left PendingCleanups = %+v, want 1 retained intent", res.PendingCleanups)
	}

	// Part 2: Enqueueing item B while DrainProbeCleanups is mid-flight on item A
	// must never drop item B when the drain completes.
	provs := &dnsproviders.Providers{}
	provs.QueueProbeCleanups("team-hz", "hetzner", []dnsproviders.PendingProbeCleanup{
		{Zone: z, Name: "_dockwell-check-probe-a.example.com", Value: "val-a"},
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		provs.DrainProbeCleanups(t.Context(), "team-hz", "hetzner", client, []dnsproviders.Zone{z})
	}()
	<-started
	provs.QueueProbeCleanups("team-hz", "hetzner", []dnsproviders.PendingProbeCleanup{
		{Zone: z, Name: "_dockwell-check-probe-b.example.com", Value: "val-b"},
	})
	close(release)
	<-done

	left := provs.PendingProbeCleanups()
	if len(left) != 1 || left[0].Value != "val-b" {
		t.Fatalf("concurrent enqueue lost during drain: left = %+v, want [val-b]", left)
	}
}

// D10: Waiting for the per-RRSet lock respects context cancellation so a slow
// RRSet mutation cannot block a keeper withdrawal past its timeout.
func TestHetznerRRSetLockRespectsContextCancellation(t *testing.T) {
	t.Parallel()
	fake := hztest.New("tok-d10", "example.com")
	var blockAdd atomic.Bool
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockAdd.Load() && r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/rrsets/app/A/actions/add_records") {
			close(started)
			<-release
		}
		fake.ServeHTTP(w, r)
	}))
	defer srv.Close()

	client := &dnsproviders.Hetzner{Token: "tok-d10", Base: srv.URL + "/v1", Client: srv.Client(), PollInterval: time.Millisecond}
	zones, err := client.Zones(t.Context())
	if err != nil || len(zones) != 1 {
		t.Fatalf("Zones = %+v, %v", zones, err)
	}
	z := zones[0]
	existing, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "app.example.com", Content: "203.0.113.10", TTL: 60, Comment: "dockwell ins_1 rte_d10",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start a slow CreateRecord on the same (zone, app, A) RRSet.
	blockAdd.Store(true)
	addDone := make(chan error, 1)
	go func() {
		_, err := client.CreateRecord(t.Context(), z, dnsproviders.Record{
			Type: "A", Name: "app.example.com", Content: "198.51.100.20", TTL: 60, Comment: "dockwell ins_1 rte_d10",
		})
		addDone <- err
	}()
	<-started

	// Delete with a short deadline MUST abort promptly with DeadlineExceeded
	// instead of blocking until the slow add finishes.
	shortCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	err = client.Delete(shortCtx, z, existing.ID)
	if !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		if addErr := <-addDone; addErr != nil {
			t.Logf("slow CreateRecord: %v", addErr)
		}
		t.Fatalf("Delete while RRSet lock held = %v, want context.DeadlineExceeded", err)
	}

	// Unblock the slow add and verify the RRSet lock is released cleanly so
	// subsequent operations succeed.
	blockAdd.Store(false)
	close(release)
	if err := <-addDone; err != nil {
		t.Fatalf("slow CreateRecord after release = %v", err)
	}
	if err := client.Delete(t.Context(), z, existing.ID); err != nil {
		t.Fatalf("Delete after RRSet lock released = %v", err)
	}
}
