// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	svcres "github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
	"github.com/dockwell/dockwell/internal/ticket"
)

const fakeToken = "synthetic-hetzner-credential-for-tests"

// Shapes from https://docs.hetzner.cloud/reference/cloud. The server runs only
// inside httptest, and enrolls directly through the authority.
type fakeCloud struct {
	mu             sync.Mutex
	failure        string
	ident          *identity.Authority
	csr            []byte
	create         map[string]any
	server         bool
	entry          bool
	floating       bool
	owner          string
	entryMark      string
	targets        []int64
	calls          []string
	ticket         string
	tokenID        string
	joined         bool
	rateLimited    bool
	entryDeletedAt time.Time
	err            error
}

func (f *fakeCloud) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	if auth := r.Header.Get("Authorization"); auth != "Bearer "+fakeToken && auth != "Bearer "+fakeToken+"-rotated" {
		http.Error(w, fakeToken, http.StatusUnauthorized)
		return
	}
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	request := r.Method + " " + r.URL.Path
	body, err := hetznerRequest(r)
	if err != nil {
		f.err = err
		http.Error(w, "invalid Hetzner request", http.StatusUnprocessableEntity)
		return
	}
	switch request {
	case "GET /servers":
		if f.server && (r.URL.Query().Get("name") == "edge-1" || strings.Contains(r.URL.Query().Get("label_selector"), f.owner)) {
			out(map[string]any{"servers": []any{f.node()}})
		} else {
			out(map[string]any{"servers": []any{}})
		}
	case "GET /pricing":
		_, _ = io.WriteString(w, `{"pricing":{"currency":"EUR","floating_ips":[{"type":"ipv4","prices":[{"location":"fsn1","price_monthly":{"gross":"3.00"}}]}],"primary_ips":[{"type":"ipv4","prices":[{"location":"fsn1","price_monthly":{"gross":"0.60"},"price_hourly":{"gross":"0.001"}}]}]}}`)
	case "GET /locations":
		_, _ = io.WriteString(w, `{"locations":[{"id":1,"name":"fsn1","description":"Falkenstein DC Park 1","city":"Falkenstein"}]}`)
	case "GET /server_types":
		_, _ = io.WriteString(w, `{"server_types":[{"name":"cx23","description":"2 vCPU, 4 GB","cores":2,"memory":4,"disk":40,"architecture":"x86","locations":[{"name":"fsn1","available":true}],"prices":[{"location":"fsn1","price_hourly":{"gross":"0.01"},"price_monthly":{"gross":"4.00"}}]},{"name":"cx-old","description":"Deprecated","cores":2,"memory":4,"disk":40,"architecture":"x86","deprecation":{"unavailable_after":"2026-09-01T00:00:00Z","announced":"2026-06-01T00:00:00Z"}}]}`)
	case "GET /images":
		_, _ = io.WriteString(w, `{"images":[{"name":"ubuntu-24.04","status":"available","type":"system","architecture":"x86"},{"name":"ubuntu-22.04","status":"available","type":"system","architecture":"x86","deprecation":{"unavailable_after":"2026-09-01T00:00:00Z","announced":"2026-06-01T00:00:00Z"}}]}`)
	case "GET /ssh_keys":
		_, _ = io.WriteString(w, `{"ssh_keys":[{"name":"example-key","id":22}]}`)
	case "GET /load_balancer_types":
		_, _ = io.WriteString(w, `{"load_balancer_types":[{"name":"lb11","prices":[{"location":"fsn1","price_hourly":{"gross":"0.02"},"price_monthly":{"gross":"6.00"}}]},{"name":"lb-old","deprecation":{"unavailable_after":"2026-09-01T00:00:00Z","announced":"2026-06-01T00:00:00Z"}}]}`)
	case "POST /servers":
		f.create = body
		got, _ := f.create["user_data"].(string)
		fields := regexp.MustCompile(`DOCKWELL_JOIN='([^']+)'`).FindStringSubmatch(got)
		if len(fields) != 2 {
			f.err = errors.New("no join ticket in cloud-init")
			http.Error(w, "bad user data", http.StatusBadRequest)
			return
		}
		f.ticket = fields[1]
		jt, err := ticket.Decode(fields[1])
		if err != nil {
			f.err = errors.New("did not decode the join ticket")
			http.Error(w, "bad ticket", http.StatusBadRequest)
			return
		}
		f.tokenID = jt.GetTokenId()
		if f.failure == "create" {
			http.Error(w, got+" "+fakeToken, http.StatusUnprocessableEntity)
			return
		}
		labels, _ := f.create["labels"].(map[string]any)
		f.owner, _ = labels[ownerLabel].(string)
		f.server = true
		if f.failure == "lost-response" {
			_, _ = io.WriteString(w, `{"server":`)
			return
		}

		out(map[string]any{"server": f.node(), "action": map[string]any{"id": 12, "status": "running"}})
	case "GET /actions/12":
		if f.failure == "rate" && !f.rateLimited {
			f.rateLimited = true
			w.Header().Set("RateLimit-Remaining", "0")
			w.Header().Set("RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if (f.failure == "" || f.failure == "rate") && !f.joined {
			f.joined = true
			jt, err := ticket.Decode(f.ticket)
			if err != nil {
				f.err = err
			} else {
				if _, err := f.ident.Join(r.Context(), jt.GetTokenId(), jt.GetSecret(), f.csr, "edge-1", "198.51.100.9:42530"); !errors.Is(err, identity.ErrTicketRejected) {
					f.err = errors.New("a different source spent the provisioning ticket")
				}
				peer := "198.51.100.7:42530"
				if f.failure == "rate" {
					peer = "[2001:db8:7::2]:42530"
				}
				if _, err := f.ident.Join(r.Context(), jt.GetTokenId(), jt.GetSecret(), f.csr, "edge-1", peer); err != nil {
					f.err = err
				}
				if _, err := f.ident.Join(r.Context(), jt.GetTokenId(), jt.GetSecret(), f.csr, "edge-2", peer); !errors.Is(err, identity.ErrTicketRejected) {
					f.err = errors.New("the provisioning ticket was reusable")
				}
			}
		}
		status := "success"
		if f.failure == "action" || f.failure == "cleanup" {
			status = "error"
		}
		out(map[string]any{"action": map[string]any{"id": 12, "status": status}})
	case "GET /actions/13":
		_, _ = io.WriteString(w, `{"action":{"id":13,"status":"success"}}`)
	case "GET /servers/7":
		if !f.server {
			http.NotFound(w, r)
			return
		}
		out(map[string]any{"server": f.node()})
	case "DELETE /servers/7":
		if f.failure == "cleanup" || f.failure == "final-delete" {
			http.Error(w, f.ticket+" "+fakeToken, http.StatusBadGateway)
			return
		}
		f.server = false
		f.targets = slices.DeleteFunc(f.targets, func(id int64) bool { return id == 7 })
		_, _ = io.WriteString(w, `{"action":{"id":13,"status":"running"}}`)
	case "GET /load_balancers", "GET /floating_ips":
		kind := strings.TrimPrefix(r.URL.Path, "/")
		items := []any{}
		if f.entry && strings.Contains(r.URL.Query().Get("label_selector"), f.entryMark) {
			items = append(items, f.edge())
		}
		out(map[string]any{kind: items})
	case "POST /load_balancers", "POST /floating_ips":
		labels, _ := body["labels"].(map[string]any)
		marker, _ := labels[ownerLabel].(string)
		f.entry, f.floating, f.entryMark = true, r.URL.Path == "/floating_ips", marker
		out(map[string]any{f.entryKey(): f.edge(), "action": map[string]any{"id": 13, "status": "running"}})
	case "GET /load_balancers/8", "GET /floating_ips/8":
		if !f.entry {
			http.NotFound(w, r)
			return
		}
		out(map[string]any{f.entryKey(): f.edge()})
	case "POST /load_balancers/8/actions/add_target", "POST /load_balancers/8/actions/remove_target",
		"POST /floating_ips/8/actions/assign", "POST /floating_ips/8/actions/unassign":
		switch {
		case strings.HasSuffix(r.URL.Path, "/unassign"):
			f.targets = nil
		case strings.HasSuffix(r.URL.Path, "/assign"):
			f.targets = []int64{int64(body["server"].(float64))}
		default:
			id := int64(body["server"].(map[string]any)["id"].(float64))
			if strings.HasSuffix(r.URL.Path, "/add_target") {
				f.targets = append(f.targets, id)
			} else {
				f.targets = slices.DeleteFunc(f.targets, func(target int64) bool { return target == id })
			}
		}
		_, _ = io.WriteString(w, `{"action":{"id":13,"status":"running"}}`)
	case "DELETE /load_balancers/8", "DELETE /floating_ips/8":
		f.entry = false
		f.entryDeletedAt = time.Now()
		w.WriteHeader(http.StatusNoContent)
	default:
		f.err = fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}
}

// hetznerRequest checks the published request-body requirements for the operations
// this fixture serves (Hetzner Cloud OpenAPI 1.0.0, cloud.spec.json). GET and DELETE
// only take path and query parameters. The handler checks their concrete paths.
func hetznerRequest(r *http.Request) (map[string]any, error) {
	bad := func() (map[string]any, error) {
		return nil, fmt.Errorf("missing or invalid required fields for %s %s", r.Method, r.URL.Path)
	}
	if r.Method != http.MethodPost || strings.HasSuffix(r.URL.Path, "/unassign") {
		return nil, nil
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return bad()
	}
	has := func(row map[string]any, names ...string) bool {
		return !slices.ContainsFunc(names, func(field string) bool { return row[field] == nil })
	}
	numeric := func(row map[string]any, field string, minimum float64) bool {
		n, ok := row[field].(float64)
		return ok && n >= minimum
	}
	switch r.URL.Path {
	case "/servers":
		if !has(body, "name", "server_type", "image") {
			return bad()
		}
	case "/load_balancers":
		algorithm, _ := body["algorithm"].(map[string]any)
		services, _ := body["services"].([]any)
		if !has(body, "name", "load_balancer_type") || !has(algorithm, "type") || len(services) != 2 {
			return bad()
		}
		for _, raw := range services {
			service, _ := raw.(map[string]any)
			health, _ := service["health_check"].(map[string]any)
			if service["protocol"] != "tcp" || service["proxyprotocol"] != true || !has(service, "listen_port", "destination_port") ||
				health["protocol"] != "tcp" || !numeric(health, "port", 1) || !numeric(health, "interval", 3) ||
				!numeric(health, "timeout", 1) || !numeric(health, "retries", 1) {
				return bad()
			}
		}
	case "/floating_ips":
		if body["type"] != "ipv4" || !has(body, "home_location") {
			return bad()
		}
	case "/load_balancers/8/actions/add_target", "/load_balancers/8/actions/remove_target":
		server, _ := body["server"].(map[string]any)
		if body["type"] != "server" || !numeric(server, "id", 1) {
			return bad()
		}
	case "/floating_ips/8/actions/assign":
		if !numeric(body, "server", 1) {
			return bad()
		}
	}
	return body, nil
}

func (f *fakeCloud) node() map[string]any {
	return map[string]any{
		"id": 7, "name": "edge-1", "status": "running",
		"labels":     map[string]string{ownerLabel: f.owner},
		"public_net": map[string]any{"ipv4": map[string]string{"ip": "198.51.100.7"}, "ipv6": map[string]string{"ip": "2001:db8:7::/64"}},
		"datacenter": map[string]any{"location": map[string]string{"name": "fsn1"}},
	}
}

func (f *fakeCloud) entryKey() string {
	if f.floating {
		return "floating_ip"
	}
	return "load_balancer"
}

func (f *fakeCloud) edge() map[string]any {
	targets := []any{}
	for _, id := range f.targets {
		targets = append(targets, map[string]any{"type": "server", "server": map[string]int64{"id": id}})
	}
	r := map[string]any{
		"id": 8, "labels": map[string]string{ownerLabel: f.entryMark}, "targets": targets,
		"public_net": map[string]any{"ipv4": map[string]string{"ip": "198.51.100.8"}, "ipv6": map[string]string{"ip": "2001:db8::8"}},
	}
	if f.floating {
		delete(r, "public_net")
		r["ip"] = "198.51.100.8"
		if len(f.targets) > 0 {
			r["server"] = f.targets[0]
		}
	}
	return r
}

type noAgents struct{}

func (noAgents) Agent(string) (resource.Agent, bool) { return nil, false }

func fixture(t *testing.T, backend store.Backend, failure string) (*Manager, *fakeCloud) {
	t.Helper()
	db, err := store.Open(t.Context(), storetest.New(t, backend))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	log := slog.New(slog.DiscardHandler)
	ident, err := identity.Bootstrap(t.Context(), db, secretstest.Key(), log)
	if err != nil {
		t.Fatal(err)
	}
	if err := ident.SetAgentURL(t.Context(), "https://203.0.113.1:7443"); err != nil {
		t.Fatal(err)
	}
	if _, err := revision.Setup(t.Context(), db, log); err != nil {
		t.Fatal(err)
	}
	_, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	control, err := ident.EnrollLocal(t.Context(), csr, "control")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCloud{failure: failure, ident: ident, csr: csr}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	kinds := resource.NewRegistry(cloud.Project{}, cloud.Server{}, cloud.Entry{}, dnsprovider.Type{}, &route.Driver{}, &svcres.Driver{}, &volume.Driver{})
	keeper := secretstest.Keeper(db, kinds)
	engine := revision.New(db, kinds, noAgents{}, keeper, log)
	engine.SetControlServer(control.Server.ID)
	m := &Manager{
		DB: db, Secrets: keeper, Engine: engine, Identity: ident,
		Releases: "https://releases.example.com/dockwell", Version: "v1.2.3",
		Factory: func(token string) Provider {
			return &hetzner{token: token, base: srv.URL, client: *srv.Client(), interval: time.Millisecond}
		},
	}
	engine.SetCloudProvider(m)
	return m, f
}

var byAdmin = revision.By{Actor: "cli:test", Via: store.SurfaceCLI}

func connectProject(t *testing.T, m *Manager) {
	t.Helper()
	plan, err := m.PlanProject(t.Context(), &api.PlanHetznerProjectRequest{ApiToken: fakeToken}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan)
	if err != nil || bytes.Contains(raw, []byte(fakeToken)) {
		t.Fatal("the credential reached the integration plan")
	}
	if err := m.Engine.Apply(t.Context(), plan.Change); err != nil {
		t.Fatal(err)
	}
	row, _, err := m.project(t.Context(), false)
	if err != nil || !secrets.Sealed(row.Spec) || bytes.Contains(row.Spec, []byte(fakeToken)) {
		t.Fatal("the credential was not sealed")
	}
}

func TestProvisionWithHetzner(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, failure := range []string{"", "rate", "create", "lost-response", "action", "join", "cleanup"} {
			t.Run(cmp.Or(failure, "success"), func(t *testing.T) {
				m, fake := fixture(t, backend, failure)
				connectProject(t, m)
				if failure == "join" {
					// The provider returned a running server but no agent joined.
					// Only the test's receipt deadline is shortened.
					m.Joined = func(string) bool { return false }
				}
				plan, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Name: "edge-1", Pool: "edge"}, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				if steps := plan.Steps(); len(steps) != 2 {
					t.Fatalf("got %d steps, want create and enroll", len(steps))
				}
				raw, _ := json.Marshal(plan)
				if bytes.Contains(raw, []byte(fakeToken)) {
					t.Fatal("the credential reached the provisioning plan")
				}
				if failure == "join" {
					// Exercise the same operations, expiring the durable ticket
					// between steps rather than waiting 12 minutes.
					testExpiredJoin(t, m, plan, fake)
					return
				}
				err = m.Engine.Apply(t.Context(), plan.Change)
				succeeded := failure == "" || failure == "rate"
				if (err == nil) != succeeded {
					t.Fatalf("apply with %q: %v", failure, err)
				}
				fake.mu.Lock()
				cloudServerExists, fakeError, data, value, tokenID := fake.server, fake.err, fake.create, fake.ticket, fake.tokenID
				fake.mu.Unlock()
				if fakeError != nil {
					t.Fatal(fakeError)
				}
				if err != nil && (strings.Contains(err.Error(), fakeToken) || strings.Contains(err.Error(), value)) {
					t.Fatal("an error revealed a secret")
				}
				if want := succeeded || failure == "cleanup"; cloudServerExists != want {
					t.Fatalf("Hetzner server exists = %t, want %t", cloudServerExists, want)
				}
				if _, ok := data["ssh_keys"]; ok {
					t.Fatal("a default request included an SSH key")
				}
				assertTicket(t, m, tokenID, !succeeded)
				options, err := m.Options(t.Context(), false)
				if err != nil {
					t.Fatal(err)
				}
				if failure == "cleanup" {
					if len(options.GetServers()) != 1 || !options.GetServers()[0].GetCleanupNeeded() {
						t.Fatal("the leftover server has no cleanup action")
					}
					fake.mu.Lock()
					fake.failure = ""
					fake.mu.Unlock()
					remove, err := m.PlanDeleteServer(t.Context(), "edge-1", byAdmin)
					if err != nil {
						t.Fatal(err)
					}
					if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
						t.Fatal(err)
					}
				}
				if succeeded {
					if len(options.GetServers()) != 1 || options.GetServers()[0].GetServerId() == "" {
						t.Fatal("the joined server has no provider identity")
					}
					if _, err := m.PlanDeleteServer(t.Context(), "edge-1", byAdmin); err == nil {
						t.Fatal("an active server could be deleted without evacuation")
					}
					// A plan from before enrollment is also refused at apply.
					stale := revision.CloudEdit{ID: plan.Resources[0].ID, Before: &spec.CloudServerSpec{ConnectionRevision: 1}}
					if err := m.ApplyCloud(t.Context(), store.Change{}, stale, resource.ProviderStep{Action: resource.ProviderDeleteServer}); err == nil {
						t.Fatal("a standalone deletion could apply after the server joined")
					}
					serverID := options.GetServers()[0].GetServerId()
					recordOldPrimaryCopy(t, m, serverID)
					edit, notes, err := m.Removal(t.Context(), serverID)
					if err != nil {
						t.Fatal(err)
					}
					remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{
						Server: options.GetServers()[0].GetServerId(), Apps: revision.AppsStop, CloudDelete: &edit, Notes: notes,
					}, byAdmin)
					if err != nil {
						t.Fatal(err)
					}
					assertOldPrimaryDeletion(t, remove)
					if failure == "rate" {
						fake.mu.Lock()
						fake.failure = "final-delete"
						fake.mu.Unlock()
						if err := m.Engine.Apply(t.Context(), remove.Change); !errors.Is(err, revision.ErrCloudCleanup) {
							t.Fatalf("the failed final deletion did not preserve evacuation: %v", err)
						}
						assertCopyDestroyed(t, m, false)
						retry, err := m.PlanDeleteServer(t.Context(), "edge-1", byAdmin)
						if err != nil {
							t.Fatalf("could not plan a standalone retry: %v", err)
						}
						fake.mu.Lock()
						fake.failure = ""
						fake.mu.Unlock()
						assertOldPrimaryDeletion(t, retry)
						remove = retry
					}
					if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
						t.Fatal(err)
					}
					assertCopyDestroyed(t, m, true)
				}
			})
		}
	})
}

func recordOldPrimaryCopy(t *testing.T, m *Manager, serverID string) {
	t.Helper()
	ctx := t.Context()
	if err := m.DB.Revise(ctx, func(tx *store.RevisionTx) error {
		envs, err := tx.ListKind(ctx, "environment")
		if err != nil {
			return err
		}
		const change, volumeID = "chg_old_primary", "vol_old_primary"
		now := time.Now()
		if err := tx.CreateChange(ctx, store.Change{ID: change, State: store.ChangeApplied, CreatedAt: now, Plan: []byte("{}")}); err != nil {
			return err
		}
		raw, err := proto.Marshal(&spec.Volume{Driver: "local"})
		if err != nil {
			return err
		}
		sealed, err := m.Secrets.Seal(ctx, tx.Tx, store.InRevision(volumeID, string(volume.Kind), 1), raw)
		if err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{
			Kind: string(volume.Kind), Scope: envs[0].ID, Name: "orders-data", ID: volumeID, Number: 1, Change: change, Spec: sealed, At: now,
		}); err != nil {
			return err
		}
		if err := tx.PlaceRevision(ctx, volumeID, 1, []string{serverID}, now); err != nil {
			return err
		}
		return tx.KeepDatabaseRetiredCopy(ctx, store.DatabaseRetiredCopy{
			VolumeID: volumeID, DatabaseID: "svc_orders", DatabaseName: "orders", ServerID: serverID, ServerName: "edge-1", Slot: "dw_rep_old",
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func assertOldPrimaryDeletion(t *testing.T, plan *revision.Plan) {
	t.Helper()
	if !plan.Destructive() || !plan.DeletesDatabaseRetiredCopy() ||
		slices.ContainsFunc(plan.Notes, func(n revision.Note) bool { return n.Reason == "database_retired_copy_kept" }) ||
		!slices.ContainsFunc(plan.Notes, func(n revision.Note) bool {
			return n.Reason == "database_retired_copy_cloud_delete" && n.Ref.Name == "orders-data" &&
				strings.Contains(n.Message, "old primary's copy of orders") && strings.Contains(n.Message, "writes missing") &&
				strings.Contains(n.Message, "Keep the server") && !strings.Contains(n.Message, "Export")
		}) {
		t.Fatalf("Hetzner deletion plan notes = %+v", plan.Notes)
	}
}

func assertCopyDestroyed(t *testing.T, m *Manager, destroyed bool) {
	t.Helper()
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		record, err := tx.DatabaseRetiredCopy(t.Context(), "vol_old_primary")
		if err != nil {
			return err
		}
		if record.Destroyed != destroyed {
			t.Errorf("copy destroyed = %t, want %t", record.Destroyed, destroyed)
		}
		row, err := tx.GetResourceByID(t.Context(), record.VolumeID)
		if err != nil {
			return err
		}
		if (row.Spec == nil) != destroyed {
			t.Errorf("volume %s is deleted = %t, want %t", row.Name, row.Spec == nil, destroyed)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func assertTicket(t *testing.T, m *Manager, id string, expired bool) {
	t.Helper()
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		token, err := tx.GetJoinToken(t.Context(), id)
		if err == nil {
			if token.ExpiresAt.Sub(token.CreatedAt) > joinTTL || token.ExpiresAt.After(time.Now()) == expired {
				t.Error("join ticket did not have the expected short lifetime and cleanup")
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func testExpiredJoin(t *testing.T, m *Manager, plan *revision.Plan, fake *fakeCloud) {
	t.Helper()
	ref := plan.Resources[0].Ref
	id := plan.Resources[0].ID
	row, p, err := m.connected(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c := store.Change{ID: plan.Change, Actor: "cli:test"}
	edit := revision.CloudEdit{ID: id, Ref: ref}
	server := &spec.CloudServerSpec{
		Location: "fsn1", ServerType: "cx23", Image: "ubuntu-24.04",
		ConnectionRevision: int32(row.Revision),
	}
	if err := m.runServer(t.Context(), p, row.Revision, c, edit, resource.ProviderCreateServer, server); err != nil {
		t.Fatal(err)
	}
	a, err := m.asset(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	a.ExpiresAt = time.Now().Add(-time.Second)
	if err := m.record(t.Context(), a); err != nil {
		t.Fatal(err)
	}
	if err := m.runServer(t.Context(), p, row.Revision, c, edit, resource.ProviderWaitForServer, server); err == nil {
		t.Fatal("an expired ticket was accepted")
	}
	assertTicket(t, m, a.TokenID, true)
	if _, err := m.asset(t.Context(), a.ResourceID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the failed join receipt remained: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.err != nil || fake.server {
		t.Fatalf("the fake provider kept the failed server: %v", fake.err)
	}
}

type fakeRoutes struct {
	targets   []Target
	sources   []string
	ip        string
	dns       bool
	failDNS   bool
	offline   bool
	direct    bool
	cutoverAt time.Time
}

func (f *fakeRoutes) Targets(context.Context, string, string, string, bool) ([]Target, error) {
	return slices.Clone(f.targets), nil
}

func (f *fakeRoutes) Configure(_ context.Context, _, _ string, sources []string, ip string) error {
	if f.offline {
		return errors.New("the target's agent is offline")
	}
	f.sources, f.ip = slices.Clone(sources), ip
	return nil
}

func (*fakeRoutes) CheckDNS(context.Context, string) error       { return nil }
func (*fakeRoutes) Probe(context.Context, store.CloudAsset) bool { return true }

func (f *fakeRoutes) DNS(_ context.Context, _ store.CloudAsset, enable bool) error {
	if enable && f.failDNS {
		return errors.New("could not publish the entry address")
	}
	f.dns = enable
	return nil
}

func (f *fakeRoutes) Fallback(_ context.Context, _ store.CloudAsset, _ string, mode FallbackMode) (bool, error) {
	if (mode == ApplyFallback && f.direct) || mode == EmergencyFallback {
		f.dns = false
		f.cutoverAt = time.Now()
	}
	return f.direct, nil
}

func TestHetznerFleetEntry(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, mode := range []string{"load balancer", "floating IP", "failed DNS"} {
			t.Run(mode, func(t *testing.T) {
				m, fake := fixture(t, backend, "")
				connectProject(t, m)
				fake.mu.Lock()
				fake.owner, fake.server = "owner", true
				fake.mu.Unlock()
				if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
					return tx.CreateServer(t.Context(), store.Server{ID: "srv_example", Name: "example", CreatedAt: time.Now()})
				}); err != nil {
					t.Fatal(err)
				}
				routing := &fakeRoutes{
					targets: []Target{{ServerID: "srv_example", Owner: "owner", ProviderID: 7, Healthy: true, Known: true}},
					failDNS: mode == "failed DNS",
				}
				m.EntryRoutes = routing
				if routing.failDNS {
					m.entryDrain = time.Millisecond
				}
				floating := mode == "floating IP"
				req := &api.PlanFleetEntryRequest{Domain: "app.example.com", Pool: "edge", FloatingIp: floating}
				plan, err := m.PlanEntry(t.Context(), req, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				err = m.Engine.Apply(t.Context(), plan.Change)
				if routing.failDNS {
					if _, exists, _ := fake.entryState(); err == nil || routing.dns || exists {
						t.Fatalf("failed cutover left DNS or the provider entry active: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if targets, _, fakeErr := fake.entryState(); !routing.dns || !slices.Equal(targets, []int64{7}) || fakeErr != nil {
					t.Fatalf("entry did not reach its target: %v", fakeErr)
				}
				if floating && routing.ip != "198.51.100.8" || !floating && !slices.Equal(routing.sources, []string{"198.51.100.8", "2001:db8::8"}) {
					t.Fatal("the selected ingress listener was not installed")
				}
				a, err := m.asset(t.Context(), plan.Resources[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				routing.targets[0].Healthy, routing.targets[0].Known = false, false
				m.reconcileEntries(t.Context())
				checkTargetAlert(t, m, a.ResourceID, false)
				routing.targets[0].Healthy, routing.targets[0].Known = true, true
				healthy := slices.Clone(routing.targets)
				for _, condition := range []string{"every server unhealthy", "whole pool cordoned"} {
					t.Run(condition, func(t *testing.T) {
						if condition == "every server unhealthy" {
							routing.targets[0].Healthy = false
						} else {
							routing.targets = nil
						}
						m.reconcileEntries(t.Context())
						if targets, _, _ := fake.entryState(); !slices.Equal(targets, []int64{7}) || len(routing.sources) == 0 && routing.ip == "" {
							t.Fatal("the last target or its listener was removed")
						}
						checkTargetAlert(t, m, a.ResourceID, true)
						routing.targets = slices.Clone(healthy)
						m.reconcileEntries(t.Context())
						checkTargetAlert(t, m, a.ResourceID, false)
					})
				}
				// Simulate the TTL passing after the first removal attempt.
				_, p, err := m.connected(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				s, err := m.entrySpec(t.Context(), a.ResourceID)
				if err != nil {
					t.Fatal(err)
				}
				a, err = m.asset(t.Context(), a.ResourceID)
				if err != nil {
					t.Fatal(err)
				}
				ctx, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
				err = m.deleteEntry(ctx, p, &a, s, false, revision.CloudEdit{})
				stop()
				if _, exists, _ := fake.entryState(); !errors.Is(err, context.DeadlineExceeded) || routing.dns || !exists {
					t.Fatalf("removal did not restore direct DNS first: %v", err)
				}
				a.ExpiresAt = time.Now().Add(-time.Second)
				if err := m.record(t.Context(), a); err != nil {
					t.Fatal(err)
				}
				if entry, err := m.TrafficEntry(t.Context(), req.GetDomain()); err != nil || !entry.GetRemovalPending() || len(entry.GetAddresses()) != 0 {
					t.Fatalf("draining entry still carries traffic in the path: %v, %v", entry, err)
				}
				routing.offline = true
				remove, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: req.GetDomain(), Remove: true}, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
					t.Fatal(err)
				}
				if _, exists, _ := fake.entryState(); exists {
					t.Fatal("an offline target kept the entry allocated")
				}
				rows, err := m.entries(t.Context())
				if err != nil || len(rows) != 1 || !strings.HasPrefix(rows[0].ResourceID, a.ResourceID+"/") {
					t.Fatal(rows, err)
				}
				retiredID := rows[0].ResourceID
				if retired, err := m.asset(t.Context(), retiredID); err != nil || retired.Configured != "srv_example" {
					t.Fatalf("the pending trust cleanup was lost: %+v, %v", retired, err)
				}
				routing.offline = false
				m.reconcileEntries(t.Context())
				if len(routing.sources) != 0 || routing.ip != "" {
					t.Fatal("the returning target still trusted the removed entry")
				}
				if _, err := m.asset(t.Context(), retiredID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("the cleared receipt remained: %v", err)
				}
			})
		}
	})
}

func (f *fakeCloud) entryState() ([]int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.targets), f.entry, f.err
}

func checkTargetAlert(t *testing.T, m *Manager, assetID string, firing bool) {
	t.Helper()
	if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
		_, err := tx.OpenAlertFor(t.Context(), store.CloudEntryTargetsAlert, assetID)
		if firing {
			return err
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return cmp.Or(err, errors.New("the target alert remained open"))
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCloudCleanupFinishesWhenTheAssetIsGoneAfterTokenRotation(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := fixture(t, backend, "cleanup")
		connectProject(t, m)
		plan, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Name: "edge-1"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), plan.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatalf("the fake did not leave a server behind: %v", err)
		}
		fake.mu.Lock()
		fake.server = false
		fake.mu.Unlock()
		rotation, err := m.PlanProject(t.Context(), &api.PlanHetznerProjectRequest{ApiToken: fakeToken + "-rotated"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), rotation.Change); err != nil {
			t.Fatal(err)
		}
		remove, err := m.PlanDeleteServer(t.Context(), "edge-1", byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), remove.Change); err != nil {
			t.Fatal(err)
		}
		options, err := m.Options(t.Context(), false)
		if err != nil || len(options.GetServers()) != 0 {
			t.Fatalf("the missing asset remained: %v, %v", options, err)
		}
	})
}

func TestHetznerCatalogAndNamesAreCheckedBeforeReview(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := fixture(t, backend, "")
		connectProject(t, m)
		options, err := m.Options(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		if len(options.GetServerTypes()) != 1 || len(options.GetImages()) != 1 || len(options.GetLoadBalancerTypes()) != 1 {
			t.Fatalf("the catalog includes deprecated choices: %v", options)
		}
		fake.mu.Lock()
		fake.server = true
		fake.mu.Unlock()
		if _, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Name: "edge-1"}, byAdmin); err == nil || !strings.Contains(err.Error(), "Hetzner already has") {
			t.Fatalf("a name in use at Hetzner was accepted: %v", err)
		}
		m.Fleet = func() []*api.Server { return []*api.Server{{Name: "edge-2"}} }
		if _, err := m.PlanServer(t.Context(), &api.PlanProvisionServerRequest{Name: "edge-2"}, byAdmin); err == nil || !strings.Contains(err.Error(), "already named") {
			t.Fatalf("a name in use in the fleet was accepted: %v", err)
		}
	})
}

func TestRemovalProtectsAHetznerEntrysLastTarget(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		for _, tc := range []struct {
			name                                                                            string
			floating, deleteServer, compromised, direct, refused, otherTarget, lostFallback bool
		}{
			{name: "delete after the DNS wait", deleteServer: true, direct: true},
			{name: "delete stops if the direct fallback was lost after review", deleteServer: true, direct: true, lostFallback: true},
			{name: "keep the last server without an alternate", refused: true},
			{name: "block provider delete without an alternate", deleteServer: true, refused: true},
			{name: "keep the last server after handing back DNS", floating: true, direct: true},
			{name: "compromised target with direct fallback", compromised: true, direct: true},
			{name: "compromised floating owner without fallback", floating: true, compromised: true},
			{name: "compromised target with another attached target", compromised: true, otherTarget: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m, fake := fixture(t, backend, "")
				connectProject(t, m)
				ctx := t.Context()
				provisioned, err := m.PlanServer(ctx, &api.PlanProvisionServerRequest{Name: "edge-1"}, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Engine.Apply(ctx, provisioned.Change); err != nil {
					t.Fatal(err)
				}
				a, err := m.asset(ctx, provisioned.Resources[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				routes := &fakeRoutes{targets: []Target{{ServerID: a.ServerID, Owner: a.Marker, ProviderID: a.ProviderID, Healthy: true, Known: true}}, direct: tc.direct}
				m.EntryRoutes, m.entryDrain = routes, 100*time.Millisecond
				const domain = "app.example.com"
				entryPlan, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: domain, Pool: "edge", FloatingIp: tc.floating}, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Engine.Apply(ctx, entryPlan.Change); err != nil {
					t.Fatal(err)
				}
				if tc.otherTarget {
					fake.mu.Lock()
					fake.targets = append(fake.targets, 9)
					fake.mu.Unlock()
					routes.targets = append(routes.targets, Target{ServerID: "srv_other", ProviderID: 9, Healthy: true, Known: true})
				}
				entryID := entryPlan.Resources[0].ID
				removal := revision.RemoveServer{Server: a.ServerID, Compromised: tc.compromised}
				if tc.deleteServer {
					edit, _, err := m.Removal(ctx, a.ServerID)
					if err != nil {
						t.Fatal(err)
					}
					removal.CloudDelete, removal.Apps = &edit, revision.AppsStop
				}
				plan, err := m.Engine.RemoveServer(ctx, removal, byAdmin)
				if tc.refused {
					if err == nil || !strings.Contains(err.Error(), "Add a server to pool edge or remove the Hetzner Cloud entry first") {
						t.Fatalf("unexpected result for last-target removal: %v", err)
					}
					if targets, exists, _ := fake.entryState(); !routes.dns || !exists || !slices.Equal(targets, []int64{7}) {
						t.Fatal("refused removal changed entry traffic")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if tc.otherTarget {
					if err := m.Engine.Apply(ctx, plan.Change); err != nil {
						t.Fatal(err)
					}
					if targets, exists, err := fake.entryState(); !exists || err != nil || !routes.dns || !slices.Equal(targets, []int64{9}) {
						t.Fatalf("the entry did not keep only its other target: %v, %v, %v", targets, exists, err)
					}
					if entry, err := m.asset(ctx, entryID); err != nil || slices.Contains(configured(entry), a.ServerID) {
						t.Fatalf("the detached target's trust receipt remained: %v, %v", entry.Configured, err)
					}
					return
				}
				if !slices.ContainsFunc(plan.Notes, func(n revision.Note) bool { return strings.Contains(strings.ToLower(n.Message), "direct dns") }) {
					t.Fatal("the plan omitted the DNS fallback")
				}
				if tc.lostFallback {
					routes.direct = false
					if err := m.Engine.Apply(ctx, plan.Change); err == nil || !strings.Contains(err.Error(), "Add a server to pool edge") {
						t.Fatalf("unsafe fallback was not refused at apply: %v", err)
					}
					if targets, exists, _ := fake.entryState(); !routes.dns || !exists || !slices.Equal(targets, []int64{7}) {
						t.Fatal("a failed fallback changed the original entry")
					}
					return
				}
				if err := m.Engine.Apply(ctx, plan.Change); err != nil {
					t.Fatal(err)
				}
				if _, exists, fakeErr := fake.entryState(); exists || fakeErr != nil || routes.dns {
					t.Fatalf("entry or entry DNS was left behind: %v", fakeErr)
				}
				if _, err := m.asset(ctx, entryID); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("entry receipt remained: %v", err)
				}
				fake.mu.Lock()
				calls := slices.Clone(fake.calls)
				serverExists, entryDeletedAt := fake.server, fake.entryDeletedAt
				fake.mu.Unlock()
				if !tc.compromised && (routes.cutoverAt.IsZero() || entryDeletedAt.Sub(routes.cutoverAt) < m.entryDrain) {
					t.Fatal("the entry was deleted before direct DNS had its full TTL")
				}
				if serverExists == tc.deleteServer {
					t.Fatal("provider server disposition differed from the plan")
				}
				if tc.deleteServer && slices.Index(calls, "DELETE /load_balancers/8") > slices.Index(calls, "DELETE /servers/7") {
					t.Fatal("the server was deleted before its entry was withdrawn")
				}
				if tc.compromised && !slices.Contains(calls, "POST /load_balancers/8/actions/remove_target") && !slices.Contains(calls, "POST /floating_ips/8/actions/unassign") {
					t.Fatal("entry removal failed to detach the compromised target first")
				}
				if err := m.DB.View(ctx, func(tx *store.Tx) error {
					server, err := tx.GetServer(ctx, a.ServerID)
					if err != nil {
						return err
					}
					if server.RevokedAt == nil {
						t.Error("the server was not revoked")
					}
					alert, err := tx.OpenAlertFor(ctx, store.CloudEntryUnavailableAlert, domain)
					if !tc.direct && (err != nil || alert.Severity != int32(spec.AlertRule_SEVERITY_CRITICAL)) {
						t.Errorf("expected a critical outage alert: %v, %v", alert, err)
					} else if tc.direct && !errors.Is(err, store.ErrNotFound) {
						t.Errorf("successful direct fallback reported an outage: %v, %v", alert, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

func TestHetznerBudgetRecoversBeforeAnotherClientsFullRefill(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1, 2:
			w.Header().Set("RateLimit-Remaining", "0")
			w.Header().Set("RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
			if calls.Load() == 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
		}
		_, _ = io.WriteString(w, `{"servers":[]}`)
	}))
	defer server.Close()
	var budget requestBudget
	first := &hetzner{token: fakeToken, base: server.URL, interval: time.Second, client: *server.Client(), budget: &budget}
	second := &hetzner{token: fakeToken, base: server.URL, interval: time.Second, client: *server.Client(), budget: &budget}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := first.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := second.Check(ctx); err != nil {
		t.Fatalf("the next caller waited for a full refill: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected a retry after a rate-limited request, got %d calls", calls.Load())
	}
}

func TestPlanEntryMoveGuards(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := fixture(t, backend, "")
		connectProject(t, m)
		fake.mu.Lock()
		fake.owner, fake.server = "owner", true
		fake.mu.Unlock()
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.CreateServer(t.Context(), store.Server{ID: "srv_example", Name: "example", CreatedAt: time.Now()})
		}); err != nil {
			t.Fatal(err)
		}
		m.EntryRoutes = &fakeRoutes{
			targets: []Target{{ServerID: "srv_example", Owner: "owner", ProviderID: 7, Healthy: true, Known: true}},
		}
		m.entryDrain = time.Millisecond
		const domain = "guard-entry.example.com"

		// Plan creation before any DNS move starts, then start a move before apply ->
		// PlanCloud refuses apply (TOCTOU guard).
		createPlan, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: domain, Pool: "edge"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(t.Context(), store.DNSProviderMove{
				Domain: domain, RouteID: "rte_1", Phase: store.DNSMoveDualPublished,
				FromProvider: "cloudflare", ToProvider: "hetzner", StartedAt: time.Now(), UpdatedAt: time.Now(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), createPlan.Change); err == nil || !strings.Contains(err.Error(), "DNS provider move") {
			t.Fatalf("applying entry create during active DNS move = %v, want DNS move refusal", err)
		}

		// Clear move, create the entry cleanly, then verify remove refusal at both
		// plan time and apply time (TOCTOU) once a move starts.
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.DeleteDNSProviderMove(t.Context(), domain)
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), createPlan.Change); err != nil {
			t.Fatalf("apply entry create after move cleared: %v", err)
		}
		removePlan, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: domain, Remove: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutDNSProviderMove(t.Context(), store.DNSProviderMove{
				Domain: domain, RouteID: "rte_1", Phase: store.DNSMoveDualPublished,
				FromProvider: "cloudflare", ToProvider: "hetzner", StartedAt: time.Now(), UpdatedAt: time.Now(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: domain, Remove: true}, byAdmin); err == nil || !strings.Contains(err.Error(), "DNS provider move") {
			t.Fatalf("PlanEntry(remove) during active DNS move = %v, want DNS move refusal", err)
		}
		if err := m.Engine.Apply(t.Context(), removePlan.Change); err == nil || !strings.Contains(err.Error(), "DNS provider move") {
			t.Fatalf("applying entry remove during active DNS move = %v, want DNS move refusal", err)
		}
	})
}

type stubProvisionAgent struct{}

func (stubProvisionAgent) Agent(string) (resource.Agent, bool) { return stubProvisionAgent{}, true }
func (stubProvisionAgent) Plan(_ context.Context, desired []resource.Desired) ([]resource.Step, error) {
	steps := make([]resource.Step, len(desired))
	for i := range desired {
		steps[i] = resource.Step{Ref: desired[i].Ref, Decision: resource.Decision{Action: resource.ActionCreate}}
	}
	return steps, nil
}
func (stubProvisionAgent) Apply(context.Context, resource.Step, proto.Message) error { return nil }
func (stubProvisionAgent) Observe(_ context.Context, refs []resource.Ref) ([]proto.Message, error) {
	return make([]proto.Message, len(refs)), nil
}

// E4, E5, E6, E7:
//   - E4: TrafficEntry reports creating entries as non-nil with empty Addresses so
//     TrafficPath marks PendingCloudEntry and hides Move actions.
//   - E5: Removing a compromised server on a released (manual-DNS) route opens an
//     alert stating DNS is managed outside Dockwell, naming the entry address and
//     listing remaining ingress server addresses (never claiming Dockwell withdrew DNS).
//   - E6/E7: PlanEntry(remove: true) on a released manual-DNS route lists the
//     ingress servers' public addresses in its review note, plans "Delete the entry
//     at Hetzner", and applies cleanly through PlanCloud.
func TestManualDNSRemovalNoteAndCompromisedAlert(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := fixture(t, backend, "")
		connectProject(t, m)
		fake.mu.Lock()
		fake.owner, fake.server = "owner", true
		fake.mu.Unlock()
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			for _, srv := range []store.Server{
				{ID: "srv_1", Name: "edge-1", CreatedAt: time.Now()},
				{ID: "srv_2", Name: "edge-2", CreatedAt: time.Now()},
			} {
				if err := tx.CreateServer(t.Context(), srv); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		m.Fleet = func() []*api.Server {
			return []*api.Server{
				{Id: "srv_1", Name: "edge-1", Network: &api.ServerNetwork{Ipv4: &api.PublicAddress{Address: "203.0.113.10"}}},
				{Id: "srv_2", Name: "edge-2", Network: &api.ServerNetwork{Ipv4: &api.PublicAddress{Address: "198.51.100.20"}}},
			}
		}
		const domain = "manual-lb.example.com"

		var orgID, envID, projectID string
		if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
			org, oerr := tx.Organization(t.Context())
			if oerr != nil {
				return oerr
			}
			orgID = org.ID
			envs, eerr := tx.ListKind(t.Context(), "environment")
			if eerr != nil {
				return eerr
			}
			if len(envs) == 0 {
				return errors.New("no default environment created by revision.Setup")
			}
			envID, projectID = envs[0].ID, envs[0].Scope
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// Commit a DNS provider for certificate proof + a manual-DNS fleet route
		// through internal/revision.
		routeEngine := revision.New(m.DB, resource.NewRegistry(dnsprovider.Type{}, &route.Driver{}, &svcres.Driver{}), stubProvisionAgent{}, m.Secrets, slog.New(slog.DiscardHandler))
		rtPlan, err := routeEngine.Propose(t.Context(), revision.Proposal{
			Summary: "Create manual-DNS fleet route",
			Actor:   byAdmin.Actor,
			Via:     byAdmin.Via,
			Edits: []revision.Edit{
				{
					Ref:        resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cloudflare"},
					MustCreate: true,
					Spec:       &spec.DnsProvider{Provider: "cloudflare", ApiToken: fakeToken, Zones: []string{"example.com"}, Projects: []string{projectID}},
				},
				{
					Ref:        resource.Ref{Kind: svcres.Kind, Scope: envID, Name: "web"},
					MustCreate: true,
					Servers:    []string{"srv_1", "srv_2"},
					Spec:       &spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}}},
				},
				{
					Ref:        resource.Ref{Kind: route.Kind, Scope: envID, Name: "manual-lb"},
					MustCreate: true,
					Servers:    []string{"srv_1", "srv_2"},
					Spec: &spec.Route{
						Domain: domain, Service: "web", Port: 8080,
						Fleet: &spec.RouteFleet{},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("propose manual-DNS route: %v", err)
		}
		if err := routeEngine.Apply(t.Context(), rtPlan.Change); err != nil {
			t.Fatalf("apply manual-DNS route: %v", err)
		}

		routing := &fakeRoutes{
			targets: []Target{{ServerID: "srv_1", Owner: "owner", ProviderID: 7, Healthy: true, Known: true}},
		}
		m.EntryRoutes = routing
		m.entryDrain = time.Millisecond

		// Create the Hetzner Cloud entry.
		createPlan, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: domain, Pool: "edge"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), createPlan.Change); err != nil {
			t.Fatal(err)
		}
		a, err := m.asset(t.Context(), createPlan.Resources[0].ID)
		if err != nil {
			t.Fatal(err)
		}

		// E4: TrafficEntry while creating returns non-nil with empty Addresses.
		creating := a
		creating.State = stateCreating
		if err := m.record(t.Context(), creating); err != nil {
			t.Fatal(err)
		}
		if te, err := m.TrafficEntry(t.Context(), domain); err != nil || te == nil || len(te.GetAddresses()) != 0 || te.GetRemovalPending() {
			t.Fatalf("E4 TrafficEntry(creating) = (%+v, %v), want non-nil empty addresses + RemovalPending=false", te, err)
		}
		if err := m.record(t.Context(), a); err != nil {
			t.Fatal(err)
		}

		// E5 + V2 + V3: Compromised server removal on a manual-DNS route
		// (EntryRoutes.Fallback returns false, nil because Dockwell does not
		// manage DNS).
		// 1. Detach path (entryRemoved=false): the entry stays at Hetzner in
		//    cleanup and keeps billing; title must NOT say "has no ingress
		//    server", variant is cloud_entry_manual_detached, detail names
		//    cleanup/billing, the entry address (198.51.100.8), the remaining
		//    ingress server (198.51.100.20), and how public DNS is checked.
		routing.direct = false
		s := &spec.FleetEntry{Provider: Hetzner, Pool: "edge"}
		if err := m.fallback(t.Context(), &a, s, revision.CloudEdit{RemovedServer: "srv_1", Compromised: true}, false); err != nil {
			t.Fatalf("E5/V2 manual-DNS compromised detach fallback: %v", err)
		}
		var alert store.Alert
		if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
			var aerr error
			alert, aerr = tx.OpenAlertFor(t.Context(), store.CloudEntryUnavailableAlert, domain)
			return aerr
		}); err != nil {
			t.Fatalf("E5/V2 expected open detach unavailable alert: %v", err)
		}
		if strings.Contains(alert.Title, "has no ingress server") ||
			!strings.Contains(alert.Title, "Hetzner Cloud entry with no servers") {
			t.Fatalf("V2 detach alert title = %q", alert.Title)
		}
		if strings.Contains(alert.Detail, "Dockwell withdrew") ||
			strings.Contains(alert.Detail, "and removed the Hetzner Cloud entry") ||
			!strings.Contains(alert.Detail, "keeps billing") ||
			!strings.Contains(alert.Detail, "review entry removal") ||
			!strings.Contains(alert.Detail, "managed outside Dockwell, so its records may still point at") ||
			!strings.Contains(alert.Detail, a.IPv4) ||
			!strings.Contains(alert.Detail, "198.51.100.20") ||
			!strings.Contains(alert.Detail, "1.1.1.1, 8.8.8.8, 9.9.9.9") {
			t.Fatalf("V2/V3 detach alert detail = %q", alert.Detail)
		}
		if !strings.Contains(alert.Facts, `"variant":"cloud_entry_manual_detached"`) ||
			!strings.Contains(alert.Facts, a.IPv4) ||
			!strings.Contains(alert.Facts, "203.0.113.10") {
			t.Fatalf("V2/V3 detach alert facts = %q", alert.Facts)
		}

		// V3: resolveUnavailable reads public DNS for the released route.
		// - Lookup error: stays open (fail-closed).
		// - Still returning entry IP (198.51.100.8): stays open.
		// - Still returning removed server IP (203.0.113.10): stays open.
		// - Returning only remaining ingress server (198.51.100.20): closes!
		assertAlertOpen := func(wantOpen bool, phase string) {
			t.Helper()
			var open bool
			if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
				_, aerr := tx.OpenAlertFor(t.Context(), store.CloudEntryUnavailableAlert, domain)
				if aerr == nil {
					open = true
					return nil
				}
				if errors.Is(aerr, store.ErrNotFound) {
					return nil
				}
				return aerr
			}); err != nil {
				t.Fatal(err)
			}
			if open != wantOpen {
				t.Fatalf("V3 %s: alert open = %v, want %v", phase, open, wantOpen)
			}
		}
		m.LookupPublic = func(context.Context, string) ([]string, error) {
			return nil, errors.New("resolvers unreachable")
		}
		m.resolveUnavailable(t.Context())
		assertAlertOpen(true, "lookup error")

		m.LookupPublic = func(context.Context, string) ([]string, error) {
			return []string{a.IPv4, "198.51.100.20"}, nil
		}
		m.resolveUnavailable(t.Context())
		assertAlertOpen(true, "entry IP still in public DNS")

		m.LookupPublic = func(context.Context, string) ([]string, error) {
			return []string{"203.0.113.10", "198.51.100.20"}, nil
		}
		m.resolveUnavailable(t.Context())
		assertAlertOpen(true, "removed server IP still in public DNS")

		m.LookupPublic = func(context.Context, string) ([]string, error) {
			return []string{"198.51.100.20"}, nil
		}
		m.resolveUnavailable(t.Context())
		assertAlertOpen(false, "public DNS switched to remaining ingress server")

		// 2. Removed-entry path (entryRemoved=true): says entry was removed,
		//    includes comma before "so", title does not claim no ingress server,
		//    variant is cloud_entry_manual_removed, and closes on public DNS.
		if err := m.fallback(t.Context(), &a, s, revision.CloudEdit{RemovedServer: "srv_1", Compromised: true}, true); err != nil {
			t.Fatalf("E5/V2 manual-DNS compromised remove fallback: %v", err)
		}
		if err := m.DB.View(t.Context(), func(tx *store.Tx) error {
			var aerr error
			alert, aerr = tx.OpenAlertFor(t.Context(), store.CloudEntryUnavailableAlert, domain)
			return aerr
		}); err != nil {
			t.Fatalf("E5/V2 expected open removed-entry unavailable alert: %v", err)
		}
		if strings.Contains(alert.Title, "has no ingress server") ||
			!strings.Contains(alert.Title, "removed Hetzner Cloud entry") {
			t.Fatalf("V2 removed-entry alert title = %q", alert.Title)
		}
		if !strings.Contains(alert.Detail, "and removed the Hetzner Cloud entry, but DNS for "+domain+" is managed outside Dockwell, so its records may still point at "+a.IPv4) ||
			!strings.Contains(alert.Detail, "198.51.100.20") ||
			!strings.Contains(alert.Detail, "1.1.1.1, 8.8.8.8, 9.9.9.9") ||
			!strings.Contains(alert.Facts, `"variant":"cloud_entry_manual_removed"`) {
			t.Fatalf("V2/V3 removed-entry alert detail=%q facts=%q", alert.Detail, alert.Facts)
		}
		m.resolveUnavailable(t.Context())
		assertAlertOpen(false, "removed-entry alert closes once public DNS points at 198.51.100.20")

		// E6/E7: PlanEntry(remove: true) on the manual-DNS route lists both ingress
		// addresses in the review note, plans "Delete the entry at Hetzner", and
		// applies cleanly through PlanCloud.
		removePlan, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: domain, Remove: true}, byAdmin)
		if err != nil {
			t.Fatalf("E6 PlanEntry(remove) on manual DNS: %v", err)
		}
		if len(removePlan.Notes) == 0 ||
			!strings.Contains(removePlan.Notes[0].Message, "198.51.100.20") ||
			!strings.Contains(removePlan.Notes[0].Message, "203.0.113.10") {
			t.Fatalf("E6 manual-DNS removal note = %+v, want both ingress addresses", removePlan.Notes)
		}
		stepTo := ""
		for _, sp := range removePlan.Servers {
			for _, st := range sp.Steps {
				if st.Provider != nil && st.Provider.Action == resource.ProviderDeleteEntry {
					stepTo = st.Provider.To
				}
			}
		}
		if stepTo != "Delete the entry at Hetzner" {
			t.Fatalf("E6 manual-DNS removal step To = %q, want \"Delete the entry at Hetzner\"", stepTo)
		}
		if err := m.Engine.Apply(t.Context(), removePlan.Change); err != nil {
			t.Fatalf("E7 apply manual-DNS entry removal: %v", err)
		}
		if _, exists, _ := fake.entryState(); exists {
			t.Fatal("E7 Hetzner entry still exists after manual-DNS removal apply")
		}
	})
}

// Pin the pre-0148 entry writes independently of the new string-ID client.
func TestHetznerEntryRequestsAreUnchanged(t *testing.T) {
	ctx := t.Context()
	want := map[string]string{
		"POST /floating_ips":                    `{"home_location":"fsn1","labels":{"dockwell-owner":"owner"},"name":"edge","type":"ipv4"}`,
		"POST /floating_ips/8/actions/assign":   `{"server":7}`,
		"POST /floating_ips/8/actions/unassign": "",
		"DELETE /floating_ips/8":                "",
		"POST /load_balancers": `{"algorithm":{"type":"least_connections"},"labels":{"dockwell-owner":"owner"},"load_balancer_type":"lb11","location":"fsn1","name":"edge","services":[` +
			`{"destination_port":80,"health_check":{"interval":5,"port":80,"protocol":"tcp","retries":2,"timeout":3},"listen_port":80,"protocol":"tcp","proxyprotocol":true},` +
			`{"destination_port":443,"health_check":{"interval":5,"port":443,"protocol":"tcp","retries":2,"timeout":3},"listen_port":443,"protocol":"tcp","proxyprotocol":true}]}`,
		"POST /load_balancers/8/actions/add_target":    `{"server":{"id":7},"type":"server"}`,
		"POST /load_balancers/8/actions/remove_target": `{"server":{"id":7},"type":"server"}`,
		"DELETE /load_balancers/8":                     "",
	}
	var mu sync.Mutex
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.RequestURI()
		mu.Lock()
		defer mu.Unlock()
		if expected, ok := want[key]; err != nil || !ok || string(body) != expected {
			t.Errorf("unexpected Hetzner request %s %s: %v", key, body, err)
		}
		delete(want, key)
		_, _ = io.WriteString(w, `{"floating_ip":{"id":8},"load_balancer":{"id":8},"action":{"id":9}}`)
	}))
	defer s.Close()
	h := newHetzner("test", nil)
	h.base = s.URL
	for _, floating := range []bool{true, false} {
		entry, _, err := h.CreateEntry(ctx, EntrySpec{Name: "edge", Owner: "owner", Location: "fsn1", Type: "lb11", Floating: floating})
		if err != nil {
			t.Fatal(err)
		}
		for _, add := range []bool{true, false} {
			if _, err := h.SetTarget(ctx, entry.ID, 7, add, floating); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.DeleteEntry(ctx, entry.ID, floating); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(want) != 0 {
		t.Fatal("missing requests", want)
	}
}
