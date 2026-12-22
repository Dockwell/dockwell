// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
	"github.com/dockwell/dockwell/internal/ticket"
)

const doToken = "synthetic-digitalocean-credential-for-tests"

// fakeDO answers as DigitalOcean's API v2 does, by its OpenAPI description
// (github.com/digitalocean/openapi, read 2026-12-20), inside httptest only.
type fakeDO struct {
	reserved *fakeReserved
	mu       sync.Mutex
	failure  string
	ident    *identity.Authority
	csr      []byte
	droplets map[int64]*fakeDroplet
	next     int64
	calls    []string
	posts    int
	// hide answers this many tag searches with nothing, as tags arrive late.
	hide    int
	lacks   string
	ticket  string
	tokenID string
	created map[string]any
	err     error
	// revoked is a token DigitalOcean no longer takes; bigSize offers a second,
	// dearer size.
	revoked string
	bigSize bool
	// ipRefused and ignoreTag are Vultr's hooks (serveVultr); otherID answers a
	// read of one server with another's.
	ipRefused, ignoreTag, otherID bool
	// hold, when set, holds a create's answer until it's closed; searchHold
	// holds a tag search's the same way.
	hold, searchHold chan struct{}
	// readHold and deleteHold hold Vultr's read of one instance, and its
	// delete, once each sends on reached.
	readHold, deleteHold, reached chan struct{}
	// createStatus and deleteStatus answer creates and deletes with that status
	// instead; limitOnce answers the first create with a 429 and Retry-After.
	createStatus, deleteStatus int
	limitOnce                  bool
}

type fakeDroplet struct {
	id        int64
	name      string
	status    string
	tags      []string
	v4, v6    string
	created   time.Time
	backups   []int64
	snapshots int
	gets      int
	join      bool
}

func (f *fakeDO) droplet(d *fakeDroplet) map[string]any {
	return map[string]any{
		"id": d.id, "name": d.name, "status": d.status, "tags": d.tags, "created_at": d.created.Format(time.RFC3339),
		"backup_ids": d.backups, "region": map[string]string{"slug": "fra1"},
		"networks": map[string]any{
			"v4": []map[string]string{{"ip_address": "10.110.0.2", "type": "private"}, {"ip_address": d.v4, "type": "public"}},
			"v6": []map[string]string{{"ip_address": d.v6, "type": "public"}},
		},
	}
}

func (f *fakeDO) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		call += "?" + r.URL.RawQuery
	}
	f.calls = append(f.calls, call)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ratelimit-limit", "5000")
	w.Header().Set("ratelimit-remaining", "4999")
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer "+doToken) || f.revoked != "" && auth == "Bearer "+f.revoked {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"id":"unauthorized","message":"Unable to authenticate you."}`))
		return
	}
	out := func(status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	path := strings.TrimPrefix(r.URL.Path, "/v2")
	if f.lacks != "" && strings.HasPrefix(path, f.lacks) && r.Method == http.MethodGet {
		out(http.StatusForbidden, map[string]string{"id": "forbidden", "message": "You do not have access for the attempted action."})
		return
	}
	q := r.URL.Query()
	if f.reserved != nil && f.reserved.serve(w, r, path, out) {
		return
	}
	switch {
	case r.Method == http.MethodGet && (path == "/reserved_ips" || path == "/reserved_ipv6" || path == "/byoip_prefixes"):
		out(http.StatusOK, map[string]any{"reserved_ips": []any{}, "reserved_ipv6s": []any{}, "byoip_prefixes": []any{}})
	case r.Method == http.MethodGet && path == "/account":
		team := "team-1"
		if strings.HasSuffix(auth, "-other") {
			team = "team-2"
		}
		out(http.StatusOK, map[string]any{"account": map[string]any{"uuid": "user-1", "email": "ops@example.com", "team": map[string]string{"uuid": team, "name": "Ops"}}})
	case r.Method == http.MethodGet && path == "/regions":
		out(http.StatusOK, map[string]any{"regions": []any{map[string]any{"slug": "fra1", "name": "Frankfurt 1", "available": true}}, "links": map[string]any{}})
	case r.Method == http.MethodGet && path == "/sizes":
		out(http.StatusOK, map[string]any{"sizes": []any{
			map[string]any{"slug": "s-1vcpu-1gb", "memory": 1024, "vcpus": 1, "disk": 25, "price_monthly": 6, "price_hourly": 0.00893, "regions": []string{"fra1"}, "available": true},
			map[string]any{"slug": "s-2vcpu-2gb", "memory": 2048, "vcpus": 2, "disk": 60, "price_monthly": 18, "price_hourly": 0.02679, "regions": []string{"fra1"}, "available": true},
			map[string]any{"slug": "s-2vcpu-4gb", "memory": 4096, "vcpus": 2, "disk": 80, "price_monthly": 36, "price_hourly": 0.05357, "regions": []string{"fra1"}, "available": f.bigSize},
		}, "links": map[string]any{}})
	case r.Method == http.MethodGet && path == "/images":
		out(http.StatusOK, map[string]any{"images": []any{
			map[string]any{"slug": "ubuntu-24-04-x64", "name": "24.04 (LTS) x64", "distribution": "Ubuntu", "status": "available", "regions": []string{"fra1"}},
			map[string]any{"slug": "fedora-41-x64", "name": "41 x64", "distribution": "Fedora", "status": "available", "regions": []string{"fra1"}},
		}, "links": map[string]any{}})
	case r.Method == http.MethodGet && path == "/actions":
		out(http.StatusOK, map[string]any{"actions": []any{}, "links": map[string]any{}})
	case r.Method == http.MethodGet && path == "/account/keys":
		out(http.StatusOK, map[string]any{"ssh_keys": []any{map[string]any{"id": 1, "name": "laptop", "fingerprint": "3b:16:bf:e4:8b:00:8b:b8:59:8c:a9:d3:f0:19:45:fa"}}, "links": map[string]any{}})
	case r.Method == http.MethodGet && path == "/droplets":
		rows := []any{}
		tag, name := q.Get("tag_name"), q.Get("name")
		if hold := f.searchHold; hold != nil && strings.HasPrefix(tag, "dockwell-owner:") {
			f.mu.Unlock()
			<-hold
			f.mu.Lock()
		}
		if tag != "" && f.hide > 0 {
			f.hide--
			out(http.StatusOK, map[string]any{"droplets": rows, "links": map[string]any{}})
			return
		}
		for _, id := range f.ids() {
			d := f.droplets[id]
			if tag != "" && !slices.Contains(d.tags, tag) || name != "" && d.name != name {
				continue
			}
			rows = append(rows, f.droplet(d))
		}
		out(http.StatusOK, map[string]any{"droplets": rows, "links": map[string]any{}})
	case r.Method == http.MethodPost && path == "/droplets":
		f.posts++
		if f.limitOnce {
			f.limitOnce = false
			w.Header().Set("retry-after", "1")
			out(http.StatusTooManyRequests, map[string]string{"id": "too_many_requests"})
			return
		}
		if f.createStatus != 0 {
			out(f.createStatus, map[string]string{"id": "status"})
			return
		}
		if hold := f.hold; hold != nil {
			f.mu.Unlock()
			<-hold
			f.mu.Lock()
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] == nil || body["size"] == nil || body["image"] == nil {
			f.err = errors.New("a create lacked name, size or image")
			out(http.StatusUnprocessableEntity, map[string]string{"id": "unprocessable_entity"})
			return
		}
		f.created = body
		data, _ := body["user_data"].(string)
		fields := regexp.MustCompile(`DOCKWELL_JOIN='([^']+)'`).FindStringSubmatch(data)
		if len(fields) != 2 {
			f.err = errors.New("no join ticket in cloud-init")
			out(http.StatusUnprocessableEntity, map[string]string{"id": "unprocessable_entity"})
			return
		}
		f.ticket = fields[1]
		if jt, err := ticket.Decode(fields[1]); err == nil {
			f.tokenID = jt.GetTokenId()
		}
		if f.failure == "refused" {
			out(http.StatusUnprocessableEntity, map[string]string{"id": "unprocessable_entity", "message": data})
			return
		}
		var tags []string
		for _, tag := range body["tags"].([]any) {
			tags = append(tags, tag.(string))
		}
		f.next++
		d := &fakeDroplet{
			id: f.next, name: body["name"].(string), status: "new", tags: tags, created: time.Now().UTC().Truncate(time.Second),
			v4: fmt.Sprintf("198.51.100.%d", 20+f.next%100), v6: fmt.Sprintf("2001:db8:%d::1", f.next), backups: []int64{11, 12}, snapshots: 1,
			// A lost answer's server never gets addresses, so its agent can't join.
			join: f.failure != "no-join" && f.failure != "lost",
		}
		f.droplets[d.id] = d
		if f.failure == "lost" {
			// The droplet is made, and the answer never arrives.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		out(http.StatusAccepted, map[string]any{"droplet": f.droplet(d), "links": map[string]any{"actions": []any{map[string]any{"id": 900, "rel": "create"}}}})
	case r.Method == http.MethodGet && path == "/actions/900":
		out(http.StatusOK, map[string]any{"action": map[string]any{"id": 900, "status": "completed"}})
	case r.Method == http.MethodDelete && path == "/droplets":
		f.err = errors.New("Dockwell deleted Droplets by tag")
		out(http.StatusNoContent, nil)
	case strings.HasPrefix(path, "/droplets/"):
		rest := strings.TrimPrefix(path, "/droplets/")
		idText, sub, _ := strings.Cut(rest, "/")
		id, _ := strconv.ParseInt(idText, 10, 64)
		d := f.droplets[id]
		if d == nil {
			out(http.StatusNotFound, map[string]string{"id": "not_found", "message": "The resource you were accessing could not be found."})
			return
		}
		switch {
		case r.Method == http.MethodGet && sub == "snapshots":
			rows := []any{}
			for i := range d.snapshots {
				rows = append(rows, map[string]any{"id": 7000 + i})
			}
			out(http.StatusOK, map[string]any{"snapshots": rows, "links": map[string]any{}})
		case r.Method == http.MethodGet && sub == "":
			d.gets++
			if d.status == "new" && d.gets > 1 {
				d.status = "active"
				if f.failure == "boot" {
					d.status = "off"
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
			out(http.StatusOK, map[string]any{"droplet": f.droplet(d)})
		case r.Method == http.MethodDelete && sub == "":
			if f.deleteStatus != 0 {
				if f.deleteStatus >= 300 && f.deleteStatus < 400 {
					w.Header().Set("Location", "/v2/droplets/"+idText)
				}
				w.WriteHeader(f.deleteStatus)
				return
			}
			if f.failure == "delete-refused" || f.failure == "boot" {
				out(http.StatusForbidden, map[string]string{"id": "forbidden", "message": "You do not have access for the attempted action."})
				return
			}
			delete(f.droplets, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			f.err = fmt.Errorf("unexpected request %s", call)
			out(http.StatusNotFound, map[string]string{"id": "not_found"})
		}
	default:
		f.err = fmt.Errorf("unexpected request %s", call)
		out(http.StatusNotFound, map[string]string{"id": "not_found"})
	}
}

func (f *fakeDO) ids() []int64 {
	var ids []int64
	for id := range f.droplets {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// joinFrom spends the create's ticket as its agent would, from peer.
func (f *fakeDO) joinFrom(ctx context.Context, peer string) {
	jt, err := ticket.Decode(f.ticket)
	if err != nil {
		f.err = err
		return
	}
	go func() {
		if _, err := f.ident.Join(context.WithoutCancel(ctx), jt.GetTokenId(), jt.GetSecret(), f.csr, "web-4", peer); err != nil {
			f.mu.Lock()
			f.err = fmt.Errorf("the agent couldn't join from %s: %w", peer, err)
			f.mu.Unlock()
		}
	}()
}

func (f *fakeDO) saw(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeDO) stranger(tag string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	f.droplets[f.next] = &fakeDroplet{id: f.next, name: "someone-else", status: "active", tags: []string{tag}, v4: "203.0.113.50", v6: "2001:db8:50::1", created: time.Now().UTC()}
	return f.next
}

func (f *fakeDO) failed() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func doFixture(t *testing.T, backend store.Backend, failure string) (*Manager, *fakeDO) {
	t.Helper()
	m, hz := fixture(t, backend, "")
	f := &fakeDO{failure: failure, ident: hz.ident, csr: hz.csr, droplets: map[int64]*fakeDroplet{}, next: 500}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	m.Servers = func(provider, token string) Servers {
		if provider != DigitalOcean {
			t.Errorf("a client for %s", provider)
		}
		d := newDigitalOcean(token, srv.URL+"/v2", &doBudget{})
		d.client.Transport, d.interval = srv.Client().Transport, time.Millisecond
		return d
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

func connectDO(t *testing.T, m *Manager) *revision.Plan {
	t.Helper()
	token := doToken
	plan, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: token}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan)
	if err != nil || bytes.Contains(raw, []byte(token)) {
		t.Fatal("the token reached the connection plan")
	}
	if err := m.Engine.Apply(t.Context(), plan.Change); err != nil {
		t.Fatal(err)
	}
	row, project, err := m.projectAt(t.Context(), DigitalOcean, true)
	if err != nil || !secrets.Sealed(row.Spec) || bytes.Contains(row.Spec, []byte(token)) {
		t.Fatal("the token was not sealed")
	}
	if project.GetAccountId() != "team-1" && !strings.HasSuffix(token, "-other") {
		t.Fatalf("the connection is bound to %q, not the team", project.GetAccountId())
	}
	return plan
}

func planDroplet(t *testing.T, m *Manager) *revision.Plan {
	t.Helper()
	plan, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Provider: DigitalOcean, Name: "web-4", Pool: "edge"}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func notesOf(plan *revision.Plan) string {
	var out []string
	for i := range plan.Notes {
		out = append(out, plan.Notes[i].Message)
	}
	return strings.Join(out, "\n")
}

func onlyAsset(t *testing.T, m *Manager) store.CloudAsset {
	t.Helper()
	assets, err := m.assetsAt(t.Context(), DigitalOcean)
	if err != nil || len(assets) != 1 {
		t.Fatalf("receipts = %+v, %v", assets, err)
	}
	return assets[0]
}

// The check reads, proves what reads can, says the rest isn't checked, and a
// token that lacks a read is refused; nothing is created and the token stays
// sealed.
func TestDigitalOceanConnectionChecksScopesWithReadsAlone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		plan := connectDO(t, m)
		if notes := notesOf(plan); !strings.Contains(notes, "the DigitalOcean account Ops") || !strings.Contains(notes, "can't check that this token may delete servers") {
			t.Fatalf("connection notes = %q", notes)
		}
		if writes := append(fake.saw("POST"), fake.saw("DELETE")...); len(writes) > 0 {
			t.Fatalf("the check wrote: %v", writes)
		}
		catalog, err := m.CatalogAt(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		states := map[string]api.CloudCheck_State{}
		for _, c := range catalog.GetChecks() {
			states[c.GetScope()] = c.GetState()
		}
		for _, scope := range []string{"droplet:read", "tag:read", "regions:read", "sizes:read", "image:read", "actions:read", "account:read", "ssh_key:read", "reserved_ip:read", "byoip_prefix:read"} {
			if states[scope] != api.CloudCheck_STATE_HAS {
				t.Errorf("%s = %v, want proven", scope, states[scope])
			}
		}
		for _, scope := range []string{"droplet:create", "droplet:delete", "tag:create", "reserved_ip:create", "reserved_ip:update", "reserved_ip:delete"} {
			if states[scope] != api.CloudCheck_STATE_UNKNOWN {
				t.Errorf("%s = %v, want not checked", scope, states[scope])
			}
		}
		if len(states) != len(DigitalOceanScopes) {
			t.Errorf("checks = %v, want all scopes", states)
		}
		if sizes := catalog.GetSizes(); len(sizes) != 1 || sizes[0].GetName() != "s-2vcpu-2gb" || sizes[0].GetPrices()[0].GetHourly() != "0.02679" {
			t.Errorf("sizes = %v, want the one with 2 vCPUs and its own prices", sizes)
		}
		if images := catalog.GetImages(); len(images) != 1 || images[0].GetName() != "ubuntu-24-04-x64" {
			t.Errorf("images = %v, want Ubuntu alone", images)
		}
		for _, path := range []string{"/reserved_ips", "/reserved_ipv6", "/byoip_prefixes"} {
			fake.mu.Lock()
			fake.lacks = path
			fake.mu.Unlock()
			check, err := m.checkAccount(t.Context(), DigitalOcean, doToken+"-rotated", nil)
			scope := "reserved_ip:read"
			if path == "/byoip_prefixes" {
				scope = "byoip_prefix:read"
			}
			if err != nil || !slices.ContainsFunc(check.Scopes, func(s Scope) bool { return s.Name == scope && s.State == ScopeLacks }) {
				t.Fatal(path, check, err)
			}
		}
		fake.mu.Lock()
		fake.lacks = "/sizes"
		fake.mu.Unlock()
		_, err = m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken + "-rotated"}, byAdmin)
		if err == nil || !strings.Contains(err.Error(), "lacks sizes:read") {
			t.Fatalf("a token without sizes:read = %v", err)
		}
	})
}

// A Droplet is created once, with its marker as a tag, its ticket in the user
// data and DigitalOcean's own agent off; the answer's ID is kept before
// anything else runs; the agent joins from its address; removal deletes it by
// that ID and says what's lost.
func TestADropletIsCreatedJoinedAndDeletedByItsRecordedID(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		stranger := fake.stranger("unrelated")
		plan := planDroplet(t, m)
		notes := notesOf(plan)
		for _, want := range []string{"DigitalOcean bills web-4 from when it's created until it's deleted: $0.02679 an hour, and it lists $18 a month, billed hourly. Stopping it doesn't stop billing.", "can't check that this token may delete servers"} {
			if !strings.Contains(notes, want) {
				t.Errorf("plan notes lack %q: %s", want, notes)
			}
		}
		if steps := plan.Steps(); len(steps) != 2 || steps[0].Provider.ProviderKind != DigitalOcean {
			t.Fatalf("steps = %+v", steps)
		}
		if err := m.Engine.Apply(t.Context(), plan.Change); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		body, posts := fake.created, fake.posts
		fake.mu.Unlock()
		a := onlyAsset(t, m)
		if posts != 1 || a.State != stateReady || a.ProviderKey == "" || a.ProviderClaim != a.ProviderKey || a.ServerID == "" {
			t.Fatalf("after %d creates the receipt is %+v", posts, a)
		}
		if tags := body["tags"].([]any); len(tags) != 1 || tags[0] != "dockwell-owner:"+a.Marker {
			t.Errorf("tags = %v", tags)
		}
		if body["with_droplet_agent"] != false || body["ipv6"] != true || body["backups"] != false || body["monitoring"] != false {
			t.Errorf("create = %v", body)
		}
		if _, ok := body["vpc_uuid"]; ok {
			t.Error("the create named a VPC")
		}
		if !strings.HasSuffix(a.IPv6, "/128") {
			t.Errorf("the receipt's IPv6 is %q, not one address", a.IPv6)
		}
		summary, err := m.Accounts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if do := summary.GetProviders()[1]; !do.GetConnected() || do.GetServers() != 1 || do.GetNeedsReview() != 0 {
			t.Errorf("summary = %v", do)
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if s := review.GetServers(); len(s) != 1 || s[0].GetMonthly() != "USD 18" || s[0].GetHourly() != "USD 0.02679" || s[0].GetProviderId() != a.ProviderKey {
			t.Errorf("review servers = %v", s)
		}
		hetzner, err := m.Options(t.Context(), false)
		if err != nil || len(hetzner.GetServers()) != 0 {
			t.Fatalf("Hetzner's options list %v, %v", hetzner.GetServers(), err)
		}
		edit, removal, err := m.Removal(t.Context(), a.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		var said []string
		for _, n := range removal {
			said = append(said, n.Message)
		}
		for _, want := range []string{
			"Permanently delete web-4 at DigitalOcean and lose its local disks and backups stored only on them.",
			"DigitalOcean lists 2 backups of its own for web-4",
			"1 snapshots made from web-4 stay at DigitalOcean, and are still billed.",
		} {
			if !strings.Contains(strings.Join(said, "\n"), want) {
				t.Errorf("removal notes lack %q: %v", want, said)
			}
		}
		remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, Notes: removal}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
			t.Fatal(err)
		}
		if deletes := fake.saw("DELETE"); len(deletes) != 1 || deletes[0] != "DELETE /v2/droplets/"+a.ProviderKey {
			t.Fatalf("deletes = %v", deletes)
		}
		fake.mu.Lock()
		_, kept := fake.droplets[stranger]
		fake.mu.Unlock()
		if !kept {
			t.Fatal("removal deleted a Droplet Dockwell didn't make")
		}
	})
}

// A create whose answer is lost is never sent again; every Droplet with its
// marker, a copied one included, stays quarantined; its ticket can't be spent
// from a candidate's address, which the review shows; and the review and the
// summary say it needs an admin.
func TestALostCreateIsQuarantinedAndNeverSentAgain(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		plan := planDroplet(t, m)
		err := m.Engine.Apply(t.Context(), plan.Change)
		if !errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "won't send the create again") {
			t.Fatalf("a lost answer = %v", err)
		}
		a := onlyAsset(t, m)
		if a.State != stateUnsure || a.ProviderKey != "" || a.AttemptedAt.IsZero() {
			t.Fatalf("receipt = %+v", a)
		}
		stranger := fake.stranger("dockwell-owner:" + a.Marker)
		row, _, err := m.connectedAt(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		s := &spec.CloudServerSpec{Provider: DigitalOcean, Location: "fra1", ServerType: "s-2vcpu-2gb", Image: "ubuntu-24-04-x64", ConnectionRevision: int32(row.Revision)}
		edit := revision.CloudEdit{ID: a.ResourceID, Ref: plan.Resources[0].Ref, After: s}
		for range 2 {
			if err := m.ApplyCloud(t.Context(), store.Change{ID: a.ChangeID}, edit, resource.ProviderStep{Action: resource.ProviderCreateServer}); err == nil {
				t.Fatal("a lost create ran again")
			}
		}
		m.reconcile(t.Context(), time.Now())
		fake.mu.Lock()
		posts, secret, ours := fake.posts, fake.ticket, fake.droplets[501]
		fake.mu.Unlock()
		if posts != 1 {
			t.Fatalf("the create was sent %d times", posts)
		}
		jt, err := ticket.Decode(secret)
		if err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
		_, err = m.Identity.Join(short, jt.GetTokenId(), jt.GetSecret(), fake.csr, "web-4", ours.v4+":42530")
		cancel()
		if err == nil {
			t.Fatal("a candidate joined with a lost create's ticket")
		}
		review, err := m.Review(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		if len(review.GetUnresolved()) != 1 {
			t.Fatalf("unresolved = %v", review.GetUnresolved())
		}
		u := review.GetUnresolved()[0]
		var ids []string
		for _, c := range u.GetCandidates() {
			ids = append(ids, c.GetId())
		}
		if !slices.Equal(ids, []string{"501", strconv.FormatInt(stranger, 10)}) {
			t.Errorf("candidates = %v", ids)
		}
		if !slices.Equal(u.GetJoinAttempts(), []string{ours.v4}) {
			t.Errorf("join attempts = %v", u.GetJoinAttempts())
		}
		if a := onlyAsset(t, m); a.State != stateUnsure || a.ProviderKey != "" || a.Configured != "501,"+strconv.FormatInt(stranger, 10) {
			t.Errorf("after the search the receipt is %+v", a)
		}
		if deletes := fake.saw("DELETE"); len(deletes) != 0 {
			t.Fatalf("a quarantined candidate was deleted: %v", deletes)
		}
		summary, err := m.Accounts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if do := summary.GetProviders()[1]; do.GetServers() != 0 || do.GetNeedsReview() != 1 {
			t.Errorf("summary = %v", do)
		}
		if _, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Provider: DigitalOcean, Name: "web-4"}, byAdmin); err == nil {
			t.Error("the same server could be planned again while its create is unresolved")
		}
	})
}

// Tags arrive after a Droplet exists, so empty searches prove nothing: a
// candidate found later is quarantined too.
func TestACandidateTaggedLateIsFoundAndQuarantined(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		fake.mu.Lock()
		fake.hide = 2
		fake.mu.Unlock()
		plan := planDroplet(t, m)
		if err := m.Engine.Apply(t.Context(), plan.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		m.reconcile(t.Context(), time.Now())
		m.reconcile(t.Context(), time.Now())
		if a := onlyAsset(t, m); a.Configured != "" {
			t.Fatalf("hidden searches found %q", a.Configured)
		}
		m.reconcile(t.Context(), time.Now())
		if a := onlyAsset(t, m); a.State != stateUnsure || a.Configured != "501" {
			t.Fatalf("the late candidate wasn't recorded: %+v", a)
		}
		if deletes := fake.saw("DELETE"); len(deletes) != 0 {
			t.Fatalf("deletes = %v", deletes)
		}
		// A day after the create, the search stops.
		a := onlyAsset(t, m)
		before := len(fake.saw("GET /v2/droplets?tag_name=dockwell-owner"))
		m.reconcile(t.Context(), a.AttemptedAt.Add(searchFor+time.Minute))
		if after := len(fake.saw("GET /v2/droplets?tag_name=dockwell-owner")); after != before {
			t.Fatal("the search went on after a day")
		}
	})
}

// An admin's resolution deletes only the candidate it names, by ID, revokes the
// create's ticket in the commit itself, and closes the receipt; a resolution
// planned before another one committed is refused.
func TestAResolutionDeletesWhatItNamesAndRevokesTheTicketAsItCommits(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "lost")
		connectDO(t, m)
		plan := planDroplet(t, m)
		if err := m.Engine.Apply(t.Context(), plan.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		a := onlyAsset(t, m)
		stranger := fake.stranger("dockwell-owner:" + a.Marker)
		if _, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID, DeleteIds: []string{"999"}}, byAdmin); err == nil {
			t.Fatal("a resolution named a server without the tag")
		}
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID, DeleteIds: []string{"501"}}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if notes := notesOf(resolve); !strings.Contains(notes, "Delete DigitalOcean server 501") || !strings.Contains(notes, "1 servers with web-4's tag stay at DigitalOcean, kept as you leave them, and are still billed until you delete them there.") {
			t.Errorf("resolution notes = %s", notes)
		}
		if !resolve.CloudChange() {
			t.Fatal("a resolution isn't a cloud change, so no passkey would be asked")
		}
		closeOnly, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), resolve.Change); err != nil {
			t.Fatal(err)
		}
		if deletes := fake.saw("DELETE"); !slices.Equal(deletes, []string{"DELETE /v2/droplets/501"}) {
			t.Fatalf("deletes = %v", deletes)
		}
		fake.mu.Lock()
		_, kept := fake.droplets[stranger]
		fake.mu.Unlock()
		if !kept {
			t.Fatal("the resolution deleted a candidate it didn't name")
		}
		closed := onlyAsset(t, m)
		if closed.State != stateClosed || closed.TokenID != a.TokenID {
			t.Fatalf("receipt after resolving = %+v", closed)
		}
		assertTicket(t, m, a.TokenID, true)
		if err := m.Engine.Apply(t.Context(), closeOnly.Change); err == nil {
			t.Fatal("a stale resolution applied")
		}
		if deletes := fake.saw("DELETE"); len(deletes) != 1 {
			t.Fatalf("the stale resolution deleted: %v", deletes)
		}
	})
}

// A resolution reviewed before the create's ticket was spent is refused as it
// commits, and closes nothing.
func TestAResolutionIsRefusedOnceTheTicketWasUsed(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := doFixture(t, backend, "lost")
		connectDO(t, m)
		plan := planDroplet(t, m)
		if err := m.Engine.Apply(t.Context(), plan.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		a := onlyAsset(t, m)
		resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			now := time.Now()
			if err := tx.CreateServer(t.Context(), store.Server{ID: "srv_elsewhere", Name: "elsewhere", CreatedAt: now, CertSerial: "s", CertNotAfter: now}); err != nil {
				return err
			}
			return tx.MarkJoinTokenUsed(t.Context(), a.TokenID, "srv_elsewhere", now)
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), resolve.Change); err == nil || !strings.Contains(err.Error(), "joined with web-4's ticket since review") {
			t.Fatalf("a resolution after the ticket was used = %v", err)
		}
		if a := onlyAsset(t, m); a.State != stateUnsure {
			t.Fatalf("the refused resolution closed the receipt: %+v", a)
		}
	})
}

// A refused create made nothing: no receipt stays and its ticket is revoked.
func TestARefusedCreateLeavesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "refused")
		connectDO(t, m)
		plan := planDroplet(t, m)
		err := m.Engine.Apply(t.Context(), plan.Change)
		if err == nil || errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "made nothing") {
			t.Fatalf("a refused create = %v", err)
		}
		fake.mu.Lock()
		tokenID, secret := fake.tokenID, fake.ticket
		fake.mu.Unlock()
		if strings.Contains(err.Error(), doToken) || strings.Contains(err.Error(), secret) {
			t.Fatal("an error revealed a secret")
		}
		if assets, _ := m.assetsAt(t.Context(), DigitalOcean); len(assets) != 0 {
			t.Fatalf("receipts = %+v", assets)
		}
		assertTicket(t, m, tokenID, true)
	})
}

// A token that may create but not delete leaves a failed server behind, which
// says what it costs and needs review; nothing searches the marker for another.
func TestCreateAllowedButDeleteRefusedLeavesTheServerForReview(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "boot")
		connectDO(t, m)
		plan := planDroplet(t, m)
		err := m.Engine.Apply(t.Context(), plan.Change)
		if !errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "Cleanup at DigitalOcean needs attention for web-4 (DigitalOcean ID 501)") &&
			!strings.Contains(err.Error(), "cleanup at DigitalOcean needs attention for web-4 (DigitalOcean ID 501)") {
			t.Fatalf("a failed boot whose cleanup is refused = %v", err)
		}
		a := onlyAsset(t, m)
		if a.State != stateCleanup || a.ProviderKey != "501" {
			t.Fatalf("receipt = %+v", a)
		}
		if tagged := fake.saw("GET /v2/droplets?tag_name=dockwell-owner"); len(tagged) != 0 {
			t.Fatalf("cleanup searched the marker: %v", tagged)
		}
		summary, err := m.Accounts(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if do := summary.GetProviders()[1]; do.GetNeedsReview() != 1 {
			t.Errorf("summary = %v", do)
		}
		fake.mu.Lock()
		fake.failure = ""
		fake.mu.Unlock()
		retry, err := m.PlanDeleteServer(t.Context(), "web-4", byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), retry.Change); err != nil {
			t.Fatal(err)
		}
		if deletes := fake.saw("DELETE"); deletes[len(deletes)-1] != "DELETE /v2/droplets/501" {
			t.Fatalf("deletes = %v", deletes)
		}
	})
}

// A recorded server gone at DigitalOcean is recorded as gone, and Dockwell takes
// no other server in its place; one whose tag was removed isn't deleted.
func TestARecordedServerIsDeletedOnlyByItsIDAndOnlyWithTheTag(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, gone := range []bool{true, false} {
			t.Run(map[bool]string{true: "gone", false: "untagged"}[gone], func(t *testing.T) {
				m, fake := doFixture(t, backend, "")
				connectDO(t, m)
				if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
					t.Fatal(err)
				}
				a := onlyAsset(t, m)
				edit, notes, err := m.Removal(t.Context(), a.ServerID)
				if err != nil {
					t.Fatal(err)
				}
				fake.mu.Lock()
				ours := fake.droplets[501]
				if gone {
					delete(fake.droplets, 501)
				} else {
					ours.tags = nil
				}
				fake.mu.Unlock()
				copied := fake.stranger("dockwell-owner:" + a.Marker)
				remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, Notes: notes}, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				err = m.Engine.Apply(t.Context(), remove.Change)
				if gone && err != nil {
					t.Fatal(err)
				}
				if !gone && (!errors.Is(err, revision.ErrCloudCleanup) || !strings.Contains(err.Error(), "no longer has Dockwell's tag, so Dockwell won't delete it")) {
					t.Fatalf("an untagged server's deletion = %v", err)
				}
				if deletes := fake.saw("DELETE"); len(deletes) != 0 {
					t.Fatalf("deletes = %v", deletes)
				}
				if searches := fake.saw("GET /v2/droplets?tag_name=dockwell-owner"); len(searches) != 0 {
					t.Fatalf("removal searched the marker: %v", searches)
				}
				fake.mu.Lock()
				_, kept := fake.droplets[copied]
				fake.mu.Unlock()
				if !kept {
					t.Fatal("a Droplet with a copied tag was touched")
				}
			})
		}
	})
}

// After a restart, a create that was sent and never answered is unsure, and
// one never sent goes with a fresh ticket, once.
func TestARestartReconcilesCreatesWithoutSendingOneTwice(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		plan := planDroplet(t, m)
		row, _, err := m.connectedAt(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		ref, id := plan.Resources[0].Ref, plan.Resources[0].ID
		change := store.Change{ID: plan.Change, Actor: "cli:test", CreatedAt: time.Now()}
		sent := m.newAsset(change, revision.CloudEdit{ID: "csv_sent", Ref: ref}, "fra1")
		sent.Provider, sent.Name, sent.AttemptedAt = DigitalOcean, "web-9", time.Now().Add(-10*time.Minute)
		if err := m.record(t.Context(), sent); err != nil {
			t.Fatal(err)
		}
		m.reconcile(t.Context(), time.Now())
		if a, err := m.asset(t.Context(), "csv_sent"); err != nil || a.State != stateUnsure {
			t.Fatalf("a create sent before the restart = %+v, %v", a, err)
		}
		old, err := m.Identity.CreateLabeledTicket(t.Context(), "https://203.0.113.1:7443", "cli:test", joinTTL, nil)
		if err != nil {
			t.Fatal(err)
		}
		unsent := m.newAsset(change, revision.CloudEdit{ID: id, Ref: ref}, "fra1")
		unsent.Provider, unsent.TokenID, unsent.ExpiresAt = DigitalOcean, old.TokenID, old.ExpiresAt
		if err := m.record(t.Context(), unsent); err != nil {
			t.Fatal(err)
		}
		s := &spec.CloudServerSpec{Provider: DigitalOcean, Location: "fra1", ServerType: "s-2vcpu-2gb", Image: "ubuntu-24-04-x64", ConnectionRevision: int32(row.Revision)}
		edit := revision.CloudEdit{ID: id, Ref: ref, After: s}
		if err := m.ApplyCloud(t.Context(), change, edit, resource.ProviderStep{Action: resource.ProviderCreateServer}); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		posts := fake.posts
		fake.mu.Unlock()
		if posts != 1 {
			t.Fatalf("creates = %d", posts)
		}
		assertTicket(t, m, old.TokenID, true)
		if a, _ := m.asset(t.Context(), id); a.TokenID == old.TokenID || a.ProviderKey != "501" {
			t.Fatalf("the unsent create = %+v", a)
		}
	})
}

// A plan over an hour old creates nothing: prices and availability move.
func TestAPlanOverAnHourOldCreatesNothing(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := doFixture(t, backend, "")
		connectDO(t, m)
		plan := planDroplet(t, m)
		row, _, err := m.connectedAt(t.Context(), DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		s := &spec.CloudServerSpec{Provider: DigitalOcean, Location: "fra1", ServerType: "s-2vcpu-2gb", Image: "ubuntu-24-04-x64", ConnectionRevision: int32(row.Revision)}
		edit := revision.CloudEdit{ID: plan.Resources[0].ID, Ref: plan.Resources[0].Ref, After: s}
		old := store.Change{ID: plan.Change, CreatedAt: time.Now().Add(-planAge - time.Minute)}
		err = m.ApplyCloud(t.Context(), old, edit, resource.ProviderStep{Action: resource.ProviderCreateServer})
		if err == nil || !strings.Contains(err.Error(), "over an hour old") {
			t.Fatalf("an old plan = %v", err)
		}
		if posts := fake.saw("POST"); len(posts) != 0 {
			t.Fatalf("creates = %v", posts)
		}
	})
}

// A new token must reach the same team, when it's planned and again as it
// commits.
func TestARotationMustReachTheSameTeam(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := doFixture(t, backend, "")
		connectDO(t, m)
		if err := m.Engine.Apply(t.Context(), planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken + "-other"}, byAdmin); err == nil ||
			!strings.Contains(err.Error(), "another DigitalOcean account") {
			t.Fatalf("a token of another team = %v", err)
		}
		rotated, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: DigitalOcean, ApiToken: doToken + "-rotated"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if rotated.Summary != "Replace the DigitalOcean token" {
			t.Errorf("summary = %q", rotated.Summary)
		}
		ref, err := m.ref(t.Context(), "cloud.project", DigitalOcean)
		if err != nil {
			t.Fatal(err)
		}
		other := &spec.CloudProject{Provider: DigitalOcean, ApiToken: doToken + "-other", AccountId: "team-1"}
		if _, err := m.CheckProjectCommit(t.Context(), ref, other); err == nil {
			t.Fatal("a token that reaches another team could commit")
		}
		if err := m.Engine.Apply(t.Context(), rotated.Change); err != nil {
			t.Fatal(err)
		}
	})
}

// DigitalOcean's 429 is honoured by its retry-after, a low remaining count holds
// every request off until the reset, and the SSH key list keeps its own window.
func TestDigitalOceanPacing(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	limited := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v2/regions" && limited == 0 {
			limited++
			w.Header().Set("retry-after", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"regions":[],"links":{}}`))
	}))
	defer srv.Close()
	budget := &doBudget{}
	d := newDigitalOcean(doToken, srv.URL+"/v2", budget)
	d.client, d.interval = *srv.Client(), time.Millisecond
	started := time.Now()
	if _, err := doList[struct{ Slug string }](t.Context(), d, "/regions", "regions", nil, false); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(started); waited < time.Second {
		t.Errorf("a 429 with retry-after 1 waited %v", waited)
	}
	if _, _, err := d.CreateServer(t.Context(), ServerSpec{Name: "web-4", Owner: "dw-x"}); !errors.Is(err, ErrRefused) {
		t.Errorf("a create the limit refused = %v, want refused and never sent again", err)
	}
	now := time.Unix(1_800_000_000, 0)
	clock := &doBudget{now: func() time.Time { return now }}
	header := http.Header{}
	header.Set("ratelimit-remaining", "50")
	header.Set("ratelimit-reset", strconv.FormatInt(now.Add(time.Minute).Unix(), 10))
	clock.observe(header)
	if !clock.blocked.Equal(now.Add(time.Minute)) {
		t.Errorf("at 50 left the budget holds until %v", clock.blocked)
	}
	keys := &doBudget{now: func() time.Time { return now }}
	for i := range doKeysLimit {
		keys.next = time.Time{}
		short, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		if err := keys.wait(short, true); err != nil {
			t.Fatalf("key read %d waited: %v", i, err)
		}
		cancel()
	}
	keys.next = time.Time{}
	short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := keys.wait(short, true); err == nil {
		t.Error("an eleventh key read in a minute went straight out")
	}
	keys.next = time.Time{}
	if err := keys.wait(t.Context(), false); err != nil {
		t.Errorf("another read waited behind the key list: %v", err)
	}
}

// The provision package never reads ambient credentials.
func TestProvisionReadsNoEnvironment(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range []string{"os.Getenv", "os.LookupEnv", "os.Environ", "os.UserHomeDir"} {
			if bytes.Contains(src, []byte(call)) {
				t.Errorf("%s calls %s", file, call)
			}
		}
	}
}

// A join from the Droplet's own IPv6 address is accepted, and one from another
// address in its network isn't: the network isn't documented as its alone.
func TestADropletJoinsFromItsOwnIPv6AddressAlone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, from := range []string{"[2001:db8:501::2]:42530", "[2001:db8:501::1]:42530"} {
			t.Run(from, func(t *testing.T) {
				m, _ := doFixture(t, backend, "")
				made, err := m.Identity.CreateLabeledTicket(t.Context(), "https://203.0.113.1:7443", "cli:test", joinTTL, nil)
				if err != nil {
					t.Fatal(err)
				}
				a := store.CloudAsset{
					ResourceID: "csv_six", ChangeID: "chg_six", Marker: "dw-six", Kind: "cloud.server", Name: "web-6", Location: "fra1",
					Provider: DigitalOcean, ProviderKey: "501", ProviderClaim: "501", TokenID: made.TokenID, IPv6: "2001:db8:501::1/128", State: stateCreating,
				}
				if err := m.record(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				jt, err := ticket.Decode(made.Value)
				if err != nil {
					t.Fatal(err)
				}
				_, csr, err := pki.NewServerKey()
				if err != nil {
					t.Fatal(err)
				}
				short, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				_, err = m.Identity.Join(short, jt.GetTokenId(), jt.GetSecret(), csr, "web-6", from)
				if own := strings.HasSuffix(from, "::1]:42530"); (err == nil) != own {
					t.Fatalf("a join from %s = %v", from, err)
				}
			})
		}
	})
}
