// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders_test

import (
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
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

	// Protected RRSet refuses modification with Denied().
	fake.AddRecord("example.com", "locked", "A", "198.51.100.1", "", 300)
	fake.Protect("example.com", "locked", "A", true)
	_, err = client.CreateRecord(t.Context(), z, dnsproviders.Record{
		Type: "A", Name: "locked.example.com", Content: "203.0.113.20", TTL: 60,
	})
	var apiErr *dnsproviders.APIError
	if !errors.As(err, &apiErr) || !apiErr.Denied() {
		t.Fatalf("protected RRSet err = %v, want Denied APIError", err)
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
