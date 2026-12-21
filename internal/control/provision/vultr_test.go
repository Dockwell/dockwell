// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
	"github.com/dockwell/dockwell/internal/ticket"
)

const (
	vultrKey      = "synthetic-vultr-key-for-tests"
	vultrPassword = "synthetic-root-password-never-kept"
)

// vid is a fake instance's ID as Vultr writes them, a UUID.
func vid(n int64) string { return fmt.Sprintf("cb676a46-66fd-4dfb-b839-%012d", n) }

func vnum(id string) int64 {
	n, _ := strconv.ParseInt(strings.TrimLeft(id[strings.LastIndex(id, "-")+1:], "0"), 10, 64)
	return n
}

// serveVultr answers as Vultr's API v2 does, as govultr describes it (read
// 2026-12-20), on the same fake state and hooks as fakeDO, inside httptest only.
// Its extra hooks: ipRefused answers every call as from an address the key's
// access control doesn't allow, and ignoreTag lists every instance, two to a
// page, whatever filter is asked for.
func (f *fakeDO) serveVultr(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		call += "?" + r.URL.RawQuery
	}
	f.calls = append(f.calls, call)
	w.Header().Set("Content-Type", "application/json")
	out := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	auth := r.Header.Get("Authorization")
	switch {
	case f.ipRefused:
		out(http.StatusUnauthorized, map[string]any{"error": "Unauthorized IP address: 198.51.100.200", "status": 401})
		return
	case !strings.HasPrefix(auth, "Bearer "+vultrKey) || f.revoked != "" && auth == "Bearer "+f.revoked:
		out(http.StatusUnauthorized, map[string]any{"error": "Invalid API token.", "status": 401})
		return
	}
	path, q := strings.TrimPrefix(r.URL.Path, "/v2"), r.URL.Query()
	meta := map[string]any{"total": 0, "links": map[string]string{"next": "", "prev": ""}}
	switch {
	case r.Method == http.MethodGet && path == "/account":
		name := "Ops"
		if strings.HasSuffix(auth, "-other") {
			name = "Elsewhere"
		}
		out(http.StatusOK, map[string]any{"account": map[string]any{"name": name, "email": "ops@example.com", "balance": -10, "acls": []string{"manage_servers"}}})
	case r.Method == http.MethodGet && path == "/regions":
		out(http.StatusOK, map[string]any{"regions": []any{map[string]any{"id": "fra", "city": "Frankfurt", "country": "DE"}}, "meta": meta})
	case r.Method == http.MethodGet && path == "/plans":
		out(http.StatusOK, map[string]any{"plans": []any{
			map[string]any{"id": "vc2-1c-1gb", "vcpu_count": 1, "ram": 1024, "disk": 25, "monthly_cost": 5, "locations": []string{"fra"}},
			map[string]any{"id": "vc2-2c-4gb", "vcpu_count": 2, "ram": 4096, "disk": 80, "monthly_cost": 20, "locations": []string{"fra"}},
		}, "meta": meta})
	case r.Method == http.MethodGet && path == "/os":
		out(http.StatusOK, map[string]any{"os": []any{
			map[string]any{"id": 2284, "name": "Ubuntu 24.04 LTS x64", "arch": "x64", "family": "ubuntu"},
			map[string]any{"id": 2136, "name": "Fedora 41 x64", "arch": "x64", "family": "fedora"},
		}, "meta": meta})
	case r.Method == http.MethodGet && path == "/ssh-keys":
		out(http.StatusOK, map[string]any{"ssh_keys": []any{map[string]any{"id": "541b4960-f23b-4a62-93cb-ee8fdc5d8a70", "name": "laptop"}}, "meta": meta})
	case r.Method == http.MethodGet && path == "/instances":
		tag, label := q.Get("tag"), q.Get("label")
		if tag != "" && f.hide > 0 {
			f.hide--
			out(http.StatusOK, map[string]any{"instances": []any{}, "meta": meta})
			return
		}
		if hold := f.searchHold; hold != nil && tag != "" {
			f.mu.Unlock()
			<-hold
			f.mu.Lock()
		}
		var rows []any
		for _, id := range f.ids() {
			d := f.droplets[id]
			if !f.ignoreTag && (tag != "" && !slices.Contains(d.tags, tag) || label != "" && d.name != label) {
				continue
			}
			rows = append(rows, f.instance(d))
		}
		page := len(rows)
		if f.ignoreTag {
			page = 2
		}
		start, _ := strconv.Atoi(q.Get("cursor"))
		end := min(start+page, len(rows))
		if start < end && end < len(rows) {
			meta["links"] = map[string]string{"next": strconv.Itoa(end), "prev": ""}
		}
		if rows == nil {
			rows = []any{}
		}
		out(http.StatusOK, map[string]any{"instances": rows[min(start, len(rows)):end], "meta": meta})
	case r.Method == http.MethodPost && path == "/instances":
		f.posts++
		if f.createStatus != 0 {
			out(f.createStatus, map[string]any{"error": "status", "status": f.createStatus})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["region"] == nil || body["plan"] == nil {
			f.err = errors.New("a create lacked region or plan")
			out(http.StatusBadRequest, map[string]any{"error": "bad", "status": 400})
			return
		}
		f.created = body
		encoded, _ := body["user_data"].(string)
		data, err := base64.StdEncoding.DecodeString(encoded)
		fields := regexp.MustCompile(`DOCKWELL_JOIN='([^']+)'`).FindStringSubmatch(string(data))
		if err != nil || len(fields) != 2 {
			f.err = errors.New("no join ticket in the base64 user data")
			out(http.StatusBadRequest, map[string]any{"error": "bad", "status": 400})
			return
		}
		f.ticket = fields[1]
		if jt, err := ticket.Decode(fields[1]); err == nil {
			f.tokenID = jt.GetTokenId()
		}
		if f.failure == "refused" {
			out(http.StatusBadRequest, map[string]any{"error": string(data), "status": 400})
			return
		}
		var tags []string
		for _, tag := range body["tags"].([]any) {
			tags = append(tags, tag.(string))
		}
		f.next++
		d := &fakeDroplet{
			id: f.next, name: body["label"].(string), status: "new", tags: tags, created: time.Now().UTC().Truncate(time.Second),
			v4: fmt.Sprintf("198.51.100.%d", 20+f.next%100), v6: fmt.Sprintf("2001:db8:%d::1", f.next),
			join: f.failure != "no-join" && f.failure != "lost",
		}
		f.droplets[d.id] = d
		if f.failure == "lost" {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		instance := f.instance(d)
		// Vultr answers a create with the root password, which Dockwell must never keep.
		instance["default_password"] = vultrPassword
		out(http.StatusAccepted, map[string]any{"instance": instance})
	case strings.HasPrefix(path, "/instances/"):
		d := f.droplets[vnum(strings.TrimPrefix(path, "/instances/"))]
		if d == nil {
			out(http.StatusNotFound, map[string]any{"error": "Invalid instance-id.", "status": 404})
			return
		}
		hold := f.readHold
		if r.Method == http.MethodDelete {
			hold = f.deleteHold
		}
		if hold != nil {
			f.mu.Unlock()
			f.reached <- struct{}{}
			<-hold
			f.mu.Lock()
		}
		switch r.Method {
		case http.MethodGet:
			d.gets++
			if d.status == "new" && d.gets > 1 {
				d.status = "active"
				if f.failure == "boot" {
					d.status = "suspended"
				}
			}
			if d.status == "active" && d.join {
				d.join = false
				f.joinFrom(r.Context(), d.v4+":42530")
			}
			if f.otherID {
				other := *d
				other.id = 999
				d = &other
			}
			out(http.StatusOK, map[string]any{"instance": f.instance(d)})
		case http.MethodDelete:
			if f.deleteStatus != 0 {
				if f.deleteStatus >= 300 && f.deleteStatus < 400 {
					w.Header().Set("Location", r.URL.Path)
				}
				w.WriteHeader(f.deleteStatus)
				return
			}
			if f.failure == "delete-refused" || f.failure == "boot" {
				out(http.StatusForbidden, map[string]any{"error": "Forbidden", "status": 403})
				return
			}
			delete(f.droplets, d.id)
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		f.err = fmt.Errorf("unexpected request %s", call)
		out(http.StatusNotFound, map[string]any{"error": "not found", "status": 404})
	}
}

func (f *fakeDO) instance(d *fakeDroplet) map[string]any {
	status, power, ip, ip6 := "pending", "stopped", "0.0.0.0", ""
	if d.status == "active" || d.status == "suspended" {
		status, power, ip, ip6 = d.status, "running", d.v4, d.v6
	}
	return map[string]any{
		"id": vid(d.id), "label": d.name, "hostname": d.name, "status": status, "power_status": power, "server_status": "ok",
		"main_ip": ip, "v6_main_ip": ip6, "region": "fra", "plan": "vc2-2c-4gb", "tags": d.tags,
		"date_created": d.created.Format("2006-01-02T15:04:05+00:00"),
	}
}

func vultrFixture(t *testing.T, backend store.Backend, failure string) (*Manager, *fakeDO) {
	t.Helper()
	m, hz := fixture(t, backend, "")
	f := &fakeDO{failure: failure, ident: hz.ident, csr: hz.csr, droplets: map[int64]*fakeDroplet{}, next: 500}
	srv := httptest.NewServer(http.HandlerFunc(f.serveVultr))
	t.Cleanup(srv.Close)
	m.Servers = func(provider, key string) Servers {
		if provider != Vultr {
			t.Errorf("a client for %s", provider)
		}
		v := newVultr(key, srv.URL+"/v2", &vultrBudget{spacing: time.Millisecond}, []string{"203.0.113.1", "2001:db8::1"})
		v.client.Transport, v.interval = srv.Client().Transport, time.Millisecond
		return v
	}
	m.Engine.CheckCloudResolve(m.CheckResolve)
	// As the control plane wires it: a connection's commit is checked again.
	m.Engine.CheckCloudProject(m.CheckProjectCommit)
	t.Cleanup(func() {
		if err := f.failed(); err != nil {
			t.Error(err)
		}
	})
	return m, f
}

func connectVultr(t *testing.T, m *Manager) *revision.Plan {
	t.Helper()
	plan, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(plan); err != nil || bytes.Contains(raw, []byte(vultrKey)) {
		t.Fatal("the key reached the connection plan")
	}
	if err := m.Engine.Apply(t.Context(), plan.Change); err != nil {
		t.Fatal(err)
	}
	row, _, err := m.projectAt(t.Context(), Vultr, true)
	if err != nil || !secrets.Sealed(row.Spec) || bytes.Contains(row.Spec, []byte(vultrKey)) {
		t.Fatal("the key was not sealed")
	}
	return plan
}

func planInstance(t *testing.T, m *Manager) *revision.Plan {
	t.Helper()
	plan, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Provider: Vultr, Name: "web-4", Pool: "edge"}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func onlyVultr(t *testing.T, m *Manager) store.CloudAsset {
	t.Helper()
	assets, err := m.assetsAt(t.Context(), Vultr)
	if err != nil || len(assets) != 1 {
		t.Fatalf("receipts = %+v, %v", assets, err)
	}
	return assets[0]
}

// The connection reads alone, shows the account's name and email to confirm
// while nothing binds it, and an instance is created once: base64 user data
// with its ticket, the marker as a tag, backups and the activation email off,
// IPv6 on. Its price is the month Vultr lists, with no hourly derived.
func TestAnInstanceIsCreatedAtVultrWithTheRecordsRequest(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		connect := connectVultr(t, m)
		if notes := notesOf(connect); !strings.Contains(notes, "Vultr gives no account ID") || !strings.Contains(notes, "Check it's Ops, ops@example.com.") {
			t.Fatalf("connection notes = %s", notes)
		}
		if writes := append(fake.saw("POST"), fake.saw("DELETE")...); len(writes) > 0 {
			t.Fatalf("the check wrote: %v", writes)
		}
		catalog, err := m.CatalogAt(t.Context(), Vultr)
		if err != nil {
			t.Fatal(err)
		}
		if s := catalog.GetSizes(); len(s) != 1 || s[0].GetName() != "vc2-2c-4gb" || s[0].GetPrices()[0].GetMonthly() != "20" || s[0].GetPrices()[0].GetHourly() != "" {
			t.Fatalf("sizes = %v", s)
		}
		if i := catalog.GetImages(); len(i) != 1 || i[0].GetName() != "2284" {
			t.Fatalf("images = %v", i)
		}
		plan := planInstance(t, m)
		if notes := notesOf(plan); !strings.Contains(notes, "Vultr lists this plan at $20 a month. It's billed from when web-4 is created until it's deleted, stopped or not.") ||
			strings.Contains(notes, "an hour") || strings.Contains(notes, "at most") {
			t.Fatalf("plan notes = %s", notes)
		}
		if plan.Summary != "Create web-4 on Vultr" {
			t.Errorf("summary = %q", plan.Summary)
		}
		if err := m.Engine.Apply(t.Context(), plan.Change); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		body, posts := fake.created, fake.posts
		fake.mu.Unlock()
		a := onlyVultr(t, m)
		if posts != 1 || a.State != stateReady || a.ProviderKey != vid(501) || a.ProviderClaim != a.ProviderKey || !strings.HasSuffix(a.IPv6, "/128") {
			t.Fatalf("after %d creates the receipt is %+v", posts, a)
		}
		if body["backups"] != "disabled" || body["activation_email"] != false || body["enable_ipv6"] != true || body["os_id"] != float64(2284) {
			t.Errorf("create = %v", body)
		}
		if tags := body["tags"].([]any); len(tags) != 1 || tags[0] != ownerTag(a.Marker) {
			t.Errorf("tags = %v", tags)
		}
		review, err := m.Review(t.Context(), Vultr)
		if err != nil {
			t.Fatal(err)
		}
		if s := review.GetServers(); len(s) != 1 || s[0].GetMonthly() != "USD 20" || s[0].GetHourly() != "" {
			t.Fatalf("review servers = %v", s)
		}
	})
}

// The create answer's root password is never decoded: the type has no field
// for it, and it reaches no receipt, plan, event or error.
func TestVultrsRootPasswordIsNeverKept(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		typ := reflect.TypeFor[vultrInstance]()
		for i := range typ.NumField() {
			field := typ.Field(i)
			if strings.Contains(strings.ToLower(field.Name+field.Tag.Get("json")), "password") {
				t.Fatalf("vultrInstance has a field %s for the password", field.Name)
			}
		}
		m, _ := vultrFixture(t, backend, "")
		connectVultr(t, m)
		plan := planInstance(t, m)
		if err := m.Engine.Apply(t.Context(), plan.Change); err != nil {
			t.Fatal(err)
		}
		a := onlyVultr(t, m)
		raw, _ := json.Marshal(a)
		var events []store.Event
		if err := m.DB.View(t.Context(), func(tx *store.Tx) (err error) {
			events, err = tx.EventsSince(t.Context(), "cloud_server.create", time.Time{}, 100)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		said, _ := json.Marshal(events)
		review, _ := m.Review(t.Context(), Vultr)
		shown, _ := json.Marshal(review)
		for what, b := range map[string][]byte{"the receipt": raw, "the events": said, "the review": shown} {
			if bytes.Contains(b, []byte(vultrPassword)) {
				t.Errorf("%s holds the root password", what)
			}
		}
	})
}

// A key used from an address its access control doesn't allow is refused,
// saying which address Vultr saw and which to allow.
func TestARefusedAddressSaysWhichToAllow(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		fake.mu.Lock()
		fake.ipRefused = true
		fake.mu.Unlock()
		_, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey}, byAdmin)
		if err == nil || !strings.Contains(err.Error(), "Vultr refused the key from 198.51.100.200") ||
			!strings.Contains(err.Error(), "Allow 203.0.113.1 and 2001:db8::1 under API access control at Vultr") {
			t.Fatalf("a refused address = %v", err)
		}
	})
}

// A new key must read every instance Dockwell recorded there by its ID, and a
// key is refused while a create is unresolved and nothing binds the account.
func TestAVultrKeyMustReadEveryRecordedInstance(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Run("recorded", func(t *testing.T) {
			m, fake := vultrFixture(t, backend, "")
			connectVultr(t, m)
			if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			hidden := fake.droplets[501]
			delete(fake.droplets, 501)
			fake.mu.Unlock()
			if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-other"}, byAdmin); err == nil ||
				!strings.Contains(err.Error(), "can't see web-4 at Vultr") {
				t.Fatalf("a key that can't read a recorded instance = %v", err)
			}
			fake.mu.Lock()
			fake.droplets[501] = hidden
			fake.mu.Unlock()
			replace, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-rotated"}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			if replace.Summary != "Replace the Vultr API key" || strings.Contains(notesOf(replace), "gives no account ID") {
				t.Errorf("a bound replacement = %q: %s", replace.Summary, notesOf(replace))
			}
		})
		t.Run("unresolved", func(t *testing.T) {
			m, _ := vultrFixture(t, backend, "lost")
			connectVultr(t, m)
			if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); !errors.Is(err, revision.ErrCloudCleanup) {
				t.Fatal(err)
			}
			if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-rotated"}, byAdmin); err == nil ||
				!strings.Contains(err.Error(), "can't tell which account the new key reaches") {
				t.Fatalf("a rotation with only an unresolved create = %v", err)
			}
		})
	})
}

// A create Vultr answers 503, or not at all, is unsure and never sent again;
// only Vultr's documented refusals made nothing; a delete is done only at 204
// or 404.
func TestVultrTakesOnlyDocumentedAnswers(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		connectVultr(t, m)
		fake.mu.Lock()
		fake.createStatus = http.StatusServiceUnavailable
		fake.mu.Unlock()
		err := m.Engine.Apply(t.Context(), planInstance(t, m).Change)
		if !errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "won't send the create again") {
			t.Fatalf("a create answered 503 = %v", err)
		}
		if posts := fake.saw("POST"); len(posts) != 1 {
			t.Fatalf("creates = %v", posts)
		}
		if a := onlyVultr(t, m); a.State != stateUnsure {
			t.Fatalf("receipt = %+v", a)
		}
		p := m.serversFor(Vultr, vultrKey)
		for _, c := range []struct {
			status  int
			refused bool
		}{{400, true}, {404, true}, {403, true}, {422, false}, {429, false}, {500, false}} {
			fake.mu.Lock()
			fake.createStatus = c.status
			fake.mu.Unlock()
			if _, _, err := p.CreateServer(t.Context(), ServerSpec{Name: "web-9", Owner: "dw-9"}); err == nil || errors.Is(err, ErrRefused) != c.refused {
				t.Errorf("a create answered %d = %v", c.status, err)
			}
		}
		fake.mu.Lock()
		fake.createStatus = 0
		fake.mu.Unlock()
		stranger := vid(fake.stranger("dockwell-owner:dw-9"))
		for _, status := range []int{http.StatusMovedPermanently, http.StatusOK} {
			fake.mu.Lock()
			fake.deleteStatus = status
			fake.mu.Unlock()
			if _, err := p.DeleteServer(t.Context(), stranger); err == nil {
				t.Errorf("a delete answered %d counted as done", status)
			}
		}
		fake.mu.Lock()
		fake.deleteStatus = 0
		fake.mu.Unlock()
		if _, err := p.DeleteServer(t.Context(), stranger); err != nil {
			t.Errorf("a delete answered 204: %v", err)
		}
		if _, err := p.DeleteServer(t.Context(), stranger); !errors.Is(err, ErrMissing) {
			t.Errorf("a delete of one already gone = %v", err)
		}
	})
}

// Where Vultr ignores the tag filter, every page of instances is read and
// each instance's tags are checked here.
func TestVultrInstancePagesAreReadWholeWithoutATagFilter(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		connectVultr(t, m)
		fake.mu.Lock()
		fake.ignoreTag = true
		fake.mu.Unlock()
		for range 4 {
			fake.stranger("someone-else")
		}
		mine := fake.stranger("dockwell-owner:dw-mine")
		found, err := m.serversFor(Vultr, vultrKey).FindServers(t.Context(), "dw-mine")
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].ID != vid(mine) {
			t.Fatalf("found = %+v", found)
		}
		var pages []string
		for _, c := range fake.saw("GET /v2/instances?") {
			if strings.Contains(c, "tag=") {
				pages = append(pages, c)
			}
		}
		if len(pages) != 3 {
			t.Fatalf("pages read = %v", pages)
		}
	})
}

// Reads Vultr turns away with 429 or 503 are tried again after 1 s, doubling,
// three times; requests are paced 500 ms apart.
func TestVultrPacing(t *testing.T) {
	t.Parallel()
	var answers []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(answers) < 2 {
			answers = append(answers, http.StatusServiceUnavailable)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"regions":[],"meta":{"links":{"next":""}}}`))
	}))
	defer srv.Close()
	v := newVultr(vultrKey, srv.URL+"/v2", &vultrBudget{}, nil)
	v.client.Transport = srv.Client().Transport
	started := time.Now()
	if _, err := vultrList[struct{ ID string }](t.Context(), v, "/regions", "regions", nil); err != nil {
		t.Fatal(err)
	}
	// Waits of 1 s and 2 s, and three requests 500 ms apart at least.
	if waited := time.Since(started); waited < 3*time.Second {
		t.Fatalf("two 503s waited %v", waited)
	}
	b := &vultrBudget{}
	start := time.Now()
	for range 3 {
		if err := b.wait(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if spent := time.Since(start); spent < time.Second {
		t.Fatalf("three requests went out in %v", spent)
	}
}

// Slice 1's rules hold at Vultr: a lost create is quarantined and never sent
// again; a resolution pinned to the receipt's version is refused after a
// discovery; its deletions stay in review until Vultr confirms them; a
// disconnect waits for open receipts; and removal says what's lost.
func TestSliceOnesReceiptRulesHoldAtVultr(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "lost")
		connectVultr(t, m)
		fake.mu.Lock()
		fake.hide = 1 << 20
		fake.mu.Unlock()
		if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		m.reconcile(t.Context(), time.Now())
		a := onlyVultr(t, m)
		if a.State != stateUnsure || a.Account != "" {
			t.Fatalf("receipt = %+v", a)
		}
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, Disconnect: true}, byAdmin); err == nil {
			t.Error("Vultr was disconnected with a create unresolved")
		}
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		show(fake)
		m.reconcile(t.Context(), time.Now())
		if err := m.Engine.Apply(t.Context(), closing.Change); err == nil || !strings.Contains(err.Error(), "since review") {
			t.Fatalf("a resolution from before the discovery = %v", err)
		}
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID, DeleteIds: []string{vid(501)}}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if resolve.Summary != "Resolve web-4's create at Vultr" {
			t.Errorf("summary = %q", resolve.Summary)
		}
		fake.mu.Lock()
		fake.failure = "delete-refused"
		fake.mu.Unlock()
		if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatalf("a refused delete = %v", err)
		}
		if left := onlyVultr(t, m); left.State != stateDeleting || left.PendingDelete != vid(501) || left.FailedAt.IsZero() {
			t.Fatalf("receipt = %+v", left)
		}
		fake.mu.Lock()
		fake.failure = ""
		fake.mu.Unlock()
		m.reconcile(t.Context(), time.Now())
		if closed := onlyVultr(t, m); closed.State != stateClosed {
			t.Fatalf("after Vultr deleted it: %+v", closed)
		}
		if deletes := fake.saw("DELETE"); deletes[len(deletes)-1] != "DELETE /v2/instances/"+vid(501) {
			t.Fatalf("deletes = %v", deletes)
		}
	})
}

// Removing an instance at Vultr deletes it by its ID, and its plan says the
// snapshots made at Vultr stay and are billed.
func TestRemovingAVultrInstanceSaysSnapshotsStay(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		connectVultr(t, m)
		if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); err != nil {
			t.Fatal(err)
		}
		a := onlyVultr(t, m)
		edit, notes, err := m.Removal(t.Context(), a.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		var said []string
		for _, n := range notes {
			said = append(said, n.Message)
		}
		if !slices.Contains(said, "Snapshots made at Vultr stay, and are still billed.") ||
			!slices.Contains(said, "Permanently delete web-4 at Vultr and lose its local disks and backups stored only on them.") {
			t.Fatalf("removal notes = %v", said)
		}
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "Vultr", Notes: notes}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
			t.Fatal(err)
		}
		if deletes := fake.saw("DELETE"); !slices.Equal(deletes, []string{"DELETE /v2/instances/" + vid(501)}) {
			t.Fatalf("deletes = %v", deletes)
		}
	})
}

// Slice 1's other rules at Vultr: a server kept outside the fleet says, and
// shows, that it's billed by the month; a refused deletion keeps its first
// failure time; and after a restore, recovered deletions wait to be resumed.
func TestKeptFailureAndRestoreRulesHoldAtVultr(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Run("kept", func(t *testing.T) {
			m, _ := vultrFixture(t, backend, "")
			m.Fleet = func() []*api.Server {
				return []*api.Server{{
					Id: "srv_control", Name: "control", ControlServer: true,
					Network:   &api.ServerNetwork{Ipv4: &api.PublicAddress{Address: "203.0.113.1"}},
					Inventory: &api.ServerInventory{OutboundAddress: "198.51.100.1"},
				}}
			}
			if got := m.WaysOut(); !slices.Equal(got, []string{"203.0.113.1", "198.51.100.1"}) {
				t.Fatalf("ways out = %v", got)
			}
			connectVultr(t, m)
			if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); err != nil {
				t.Fatal(err)
			}
			a := onlyVultr(t, m)
			kept := m.KeptNotes(t.Context(), a.ServerID)
			if len(kept) != 1 || !strings.Contains(kept[0].Message, "web-4 stays at Vultr and is billed there, USD 20 a month, until you delete it.") {
				t.Fatalf("kept notes = %+v", kept)
			}
			remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, Notes: kept}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
				t.Fatal(err)
			}
			summary, err := m.Accounts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if v := summary.GetProviders()[2]; v.GetProvider() != Vultr || v.GetKept() != 1 || len(v.GetAllowFrom()) != 2 {
				t.Fatalf("summary = %v", v)
			}
		})
		t.Run("failure and restore", func(t *testing.T) {
			m, fake := vultrFixture(t, backend, "lost")
			connectVultr(t, m)
			if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); !errors.Is(err, revision.ErrCloudCleanup) {
				t.Fatal(err)
			}
			a := onlyVultr(t, m)
			resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID, DeleteIds: []string{vid(501)}}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.failure = "delete-refused"
			fake.mu.Unlock()
			if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) {
				t.Fatal(err)
			}
			first := onlyVultr(t, m)
			first.FailedAt = time.Now().Add(-59 * time.Minute).UTC().Truncate(time.Millisecond)
			if err := m.record(t.Context(), first); err != nil {
				t.Fatal(err)
			}
			m.reconcile(t.Context(), time.Now())
			if again := onlyVultr(t, m); !again.FailedAt.Equal(first.FailedAt) {
				t.Fatalf("failed at %v, want %v", again.FailedAt, first.FailedAt)
			}
			if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
				return tx.PutSetting(t.Context(), "dns_guarded_held", []byte("1"))
			}); err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.failure = ""
			fake.mu.Unlock()
			before := len(fake.saw("DELETE"))
			m.reconcile(t.Context(), time.Now())
			if len(fake.saw("DELETE")) != before {
				t.Fatal("a restored plane retried a Vultr deletion before it was resumed")
			}
			if err := m.DB.Update(t.Context(), func(tx *store.Tx) error { return tx.ResumeDNSWork(t.Context()) }); err != nil {
				t.Fatal(err)
			}
			m.reconcile(t.Context(), time.Now())
			if closed := onlyVultr(t, m); closed.State != stateClosed {
				t.Fatalf("after resuming: %+v", closed)
			}
		})
	})
}
