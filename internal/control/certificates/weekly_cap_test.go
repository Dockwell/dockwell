// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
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

func TestPreCAFailuresDoNotBlockRenewal(t *testing.T) {
	const healthy = "healthy.example.com"
	m, now, requests := weeklyCapManager(t, healthy, false)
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
	if requests.Load() != 0 {
		t.Fatalf("broken connections sent %d ACME new-order requests", requests.Load())
	}
	readStates := func() map[string]*held {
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
	all := readStates()
	for name := range wanted {
		if name == healthy {
			continue
		}
		s := all[name]
		if s.Failures != maxTriesPerHour || len(s.RecentOrders) != maxTriesPerHour || !s.Next.Equal(now.Add(backoff(maxTriesPerHour))) {
			t.Errorf("%s: want five attempts with backoff, got %+v", name, s)
		}
	}
	*now = stored[healthy].RenewAt
	tickWeeklyCap(t, m, wanted)
	if s := readStates()[healthy]; requests.Load() != 1 || s.Gen != 2 {
		t.Fatalf("healthy renewal sent %d requests, status %+v", requests.Load(), s)
	}
}

func TestNewOrderRefusalsUseWeeklyCap(t *testing.T) {
	m, now, requests := weeklyCapManager(t, "blocked.example.com", true)
	wanted := map[Holder]*want{}
	for i := range weeklyCap {
		name := fmt.Sprintf("asked-%02d.example.com", i)
		wanted[name] = weeklyCapWant(name, "working")
	}
	tickWeeklyCap(t, m, wanted)
	const blocked = "blocked.example.com"
	tickWeeklyCap(t, m, map[Holder]*want{blocked: weeklyCapWant(blocked, "working")})
	var status *held
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		all, err := states(t.Context(), tx)
		status = all[blocked]
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != weeklyCap || status == nil || status.WeeklyWait == nil || !strings.Contains(status.WeeklyWait.Message(true), "asked-00.example.com") ||
		!strings.Contains(status.WeeklyWait.Message(true), "asked-19.example.com") || !status.WeeklyWait.RetryAt.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("got %d requests and blocked status %+v", requests.Load(), status)
	}
}

func TestWeeklyLedgerPreservesUnattributedOrders(t *testing.T) {
	m := newManager(t)
	ctx := t.Context()
	at := time.Date(2026, 11, 1, 12, 0, 0, 0, time.FixedZone("test offset", 4200))
	if err := m.DB.Update(ctx, func(tx *store.Tx) error {
		if err := saveOrders(ctx, tx, map[string][]countedOrder{
			"example.com": {{At: at, Names: []string{"known.example.com"}}},
		}); err != nil {
			return err
		}
		// An older binary can track more orders at the same instant, with no names.
		return putJSON(ctx, tx, ordersSetting, map[string][]time.Time{"example.com": {at, at}})
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		ordered, err := orders(ctx, tx)
		if err != nil {
			return err
		}
		if got := ordered["example.com"]; len(got) != 2 || len(got[0].Names) != 1 || len(got[1].Names) != 0 {
			t.Errorf("orders after rollback: %+v", got)
		}
		return nil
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

func weeklyCapManager(t *testing.T, name string, refuse bool) (*Manager, *time.Time, *atomic.Int32) {
	t.Helper()
	m := newManager(t)
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	m.Now = func() time.Time { return now }
	m.ProviderAPI = func(_ context.Context, provider string) (dnsproviders.API, error) {
		if provider == "broken" {
			return nil, errors.New("can't read the DNS connection")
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
	mux.HandleFunc("POST /new-order", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if refuse {
			reply(w, 400, "", map[string]string{"type": "urn:ietf:params:acme:error:rejectedIdentifier"})
			return
		}
		reply(w, 201, "/order/1", order)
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
