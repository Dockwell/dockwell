// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/store"
)

func TestTXTWriteFailuresDoNotBlockRenewal(t *testing.T) {
	const healthy = "healthy.example.com"
	m, now, requests := weeklyCapManager(t, healthy)
	stored := storeIssued(t, m, healthy, healthy)
	*now = stored[healthy].RenewAt.Add(-2 * time.Hour)
	wanted := map[Holder]*want{healthy: weeklyCapWant(healthy, "working")}
	for i := range 4 {
		name := fmt.Sprintf("broken-%d.example.com", i)
		wanted[name] = weeklyCapWant(name, "broken")
	}
	for _, advance := range []time.Duration{0, time.Minute, time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute} {
		*now = now.Add(advance)
		tickWeeklyCap(t, m, wanted)
	}
	if requests.Load() != 4*maxTriesPerHour {
		t.Errorf("broken names sent %d ACME new-order requests", requests.Load())
	}
	all := readWeeklyStates(t, m)
	for name := range wanted {
		if name == healthy {
			continue
		}
		s := all[name]
		if !strings.Contains(s.Message, "refused the TXT record") || s.Failures != maxTriesPerHour || len(s.RecentOrders) != maxTriesPerHour || !s.Next.Equal(now.Add(backoff(maxTriesPerHour))) {
			t.Errorf("%s: want five attempts with backoff, got %+v", name, s)
		}
	}
	*now = stored[healthy].RenewAt
	tickWeeklyCap(t, m, wanted)
	if s := readWeeklyStates(t, m)[healthy]; requests.Load() <= 4*maxTriesPerHour || s.Gen != 2 {
		t.Fatalf("healthy renewal sent %d requests, status %+v", requests.Load(), s)
	}
}

func TestIssuedCertificatesUseWeeklyCap(t *testing.T) {
	const blocked = "blocked.example.com"
	m, now, requests := weeklyCapManager(t, blocked)
	wanted := map[Holder]*want{}
	for i := range weeklyCap {
		name := fmt.Sprintf("a-%02d.example.com", i)
		wanted[name] = weeklyCapWant(name, "working")
	}
	tickWeeklyCap(t, m, wanted)
	wanted[blocked] = weeklyCapWant(blocked, "working")
	tickWeeklyCap(t, m, wanted)
	all := readWeeklyStates(t, m)
	for name := range wanted {
		if name != blocked && all[name].Gen != 1 {
			t.Errorf("%s: expected a successful issuance, got %+v", name, all[name])
		}
	}
	wait := all[blocked].WeeklyWait
	if requests.Load() != weeklyCap || all[blocked].Gen != 0 || wait == nil ||
		!strings.Contains(wait.Message(true), "20 certificates issued for example.com this week") ||
		!strings.Contains(wait.Message(true), "a-00.example.com") ||
		!strings.Contains(wait.Message(true), "a-19.example.com") || !wait.RetryAt.Equal(now.Add(orderWeek)) {
		t.Fatalf("got %d requests and blocked status %+v", requests.Load(), all[blocked])
	}
	*now = now.Add(orderWeek)
	tickWeeklyCap(t, m, wanted)
	if s := readWeeklyStates(t, m)[blocked]; requests.Load() != weeklyCap+1 || s.Gen != 1 || s.WeeklyWait != nil {
		t.Fatalf("cap expiry left %d requests and status %+v", requests.Load(), s)
	}
}

func TestTXTWriteFailuresStillUseHourlyLimit(t *testing.T) {
	const name = "broken.example.com"
	m, now, requests := weeklyCapManager(t, name)
	wanted := map[Holder]*want{name: weeklyCapWant(name, "broken")}
	start := *now
	for i := range maxTriesPerHour {
		tickWeeklyCap(t, m, wanted)
		*now = now.Add(backoff(i + 1))
	}
	*now = start.Add(time.Hour - time.Minute)
	m.queueRenewHolders([]Holder{name}, m.nextRenewRequest())
	tickWeeklyCap(t, m, wanted)
	if s := readWeeklyStates(t, m)[name]; requests.Load() != maxTriesPerHour || len(s.RecentOrders) != maxTriesPerHour ||
		s.Failures != maxTriesPerHour || !strings.Contains(s.Message, "refused the TXT record") {
		t.Fatalf("got %d requests and status %+v inside the hour", requests.Load(), s)
	}
	*now = start.Add(time.Hour)
	tickWeeklyCap(t, m, wanted)
	if requests.Load() != maxTriesPerHour+1 {
		t.Fatalf("got %d requests once an hourly slot reopened", requests.Load())
	}
}

func readWeeklyStates(t *testing.T, m *Manager) map[string]*held {
	t.Helper()
	var all map[string]*held
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		var err error
		all, err = states(t.Context(), tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

func TestWeeklyLedgerIgnoresLegacyAttempts(t *testing.T) {
	m := newManager(t)
	ctx := t.Context()
	now := m.now()
	if err := m.DB.Update(ctx, func(tx *store.Tx) error {
		if err := putJSON(ctx, tx, "certificates.orders", map[string][]time.Time{"example.com": {now}}); err != nil {
			return err
		}
		return putJSON(ctx, tx, "certificates.ca_orders", map[string][]countedIssuance{
			"example.com": {{At: now, Names: []string{"failed.example.com"}}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		issued, err := issuances(ctx, tx)
		if len(issued) != 0 {
			t.Errorf("legacy attempts counted as issuances: %+v", issued)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func weeklyCapWant(name, provider string) *want {
	return &want{Holder: name, Names: []string{name}, Provider: map[string]string{name: provider}}
}

func tickWeeklyCap(t *testing.T, m *Manager, wanted map[Holder]*want) {
	t.Helper()
	if err := m.tick(t.Context(), wanted, nil); err != nil {
		t.Fatal(err)
	}
}

type txtRefusal struct{ challtest }

func (txtRefusal) AppendTXT(context.Context, dnsproviders.Zone, string, string) (string, error) {
	return "", errors.New("the provider refused the TXT record")
}

func weeklyCapManager(t *testing.T, name string) (*Manager, *time.Time, *atomic.Int32) {
	t.Helper()
	m := newManager(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	m.ProviderAPI = func(_ context.Context, provider string) (dnsproviders.API, error) {
		if provider == "broken" {
			return txtRefusal{}, nil
		}
		return challtest{}, nil
	}
	chain := madeCertificate(t, name).Chain
	var requests atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	var nonce atomic.Int32
	reply := func(w http.ResponseWriter, code int, location string, body any) {
		w.Header().Set("Replay-Nonce", strconv.Itoa(int(nonce.Add(1))))
		if location != "" {
			w.Header().Set("Location", srv.URL+location)
		}
		w.WriteHeader(code)
		if body != nil {
			_ = json.NewEncoder(w).Encode(body)
		}
	}
	order := map[string]string{"status": "ready", "finalize": srv.URL + "/finalize"}
	mux.HandleFunc("GET /directory", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, "", map[string]string{"newNonce": srv.URL + "/nonce", "newAccount": srv.URL + "/account", "newOrder": srv.URL + "/new-order"})
	})
	mux.HandleFunc("POST /account", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 201, "/account/1", map[string]string{"status": "valid"})
	})
	mux.HandleFunc("POST /new-order", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var jws struct{ Payload string }
		var requested struct {
			Identifiers []struct{ Value string }
		}
		err := json.NewDecoder(r.Body).Decode(&jws)
		payload, decodeErr := base64.RawURLEncoding.DecodeString(jws.Payload)
		if err != nil || decodeErr != nil || json.Unmarshal(payload, &requested) != nil || len(requested.Identifiers) != 1 {
			t.Error("invalid new-order request")
			reply(w, 400, "", nil)
			return
		}
		domain := requested.Identifiers[0].Value
		if strings.HasPrefix(domain, "broken") {
			reply(w, 201, "/order/1", map[string]any{"status": "pending", "authorizations": []string{srv.URL + "/authorization/" + domain}})
			return
		}
		reply(w, 201, "/order/1", order)
	})
	mux.HandleFunc("POST /authorization/{domain}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, "", map[string]any{
			"status":     "pending",
			"identifier": map[string]string{"type": "dns", "value": r.PathValue("domain")},
			"challenges": []map[string]string{{"type": "dns-01", "url": srv.URL + "/challenge", "token": "challenge"}},
		})
	})
	mux.HandleFunc("POST /order/1", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, "/order/1", order)
	})
	mux.HandleFunc("POST /finalize", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, "/order/1", map[string]string{"status": "valid", "certificate": srv.URL + "/certificate"})
	})
	mux.HandleFunc("POST /certificate", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Replay-Nonce", strconv.Itoa(int(nonce.Add(1))))
		_, _ = fmt.Fprint(w, chain)
	})
	m.Directory, m.HTTP = srv.URL+"/directory", srv.Client()
	return m, &now, &requests
}
