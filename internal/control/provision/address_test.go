// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const testIP = "203.0.113.10"

type fakeReserved struct {
	do                                             *fakeDO
	reads                                          []string
	failAfterDelete                                bool
	holder, v4, v6                                 int
	unreadable                                     bool
	missing, locked, byoip, lost, errored, limited bool
	writes                                         []string
	beforeWait                                     func()
	limitDelete                                    bool
}

func (f *fakeReserved) serve(w http.ResponseWriter, r *http.Request, path string, out func(int, any)) bool {
	if r.Method == http.MethodGet {
		f.reads = append(f.reads, path)
	}
	droplet := func(id int) any {
		if id == 0 {
			return nil
		}
		return map[string]int{"id": id}
	}
	addr := func(ip string, id int) any {
		return map[string]any{"ip": ip, "region": map[string]string{"slug": "fra1"}, "droplet": droplet(id), "locked": f.locked}
	}
	switch path {
	case "/reserved_ips":
		if r.Method == http.MethodGet {
			ips := []any{}
			if !f.missing {
				ips = append(ips, addr(testIP, f.holder))
			}
			if f.v4 != 0 {
				ips = append(ips, addr("203.0.113.20", f.v4))
			}
			out(200, map[string]any{"reserved_ips": ips})
		} else {
			var input map[string]int
			if json.NewDecoder(r.Body).Decode(&input) != nil || len(input) != 1 || input["droplet_id"] <= 0 {
				out(400, nil)
				return true
			}
			f.writes = append(f.writes, "create")
			f.holder, f.missing = input["droplet_id"], false
			if f.errored {
				f.holder = 0
			}
			if f.lost {
				panic(http.ErrAbortHandler)
			}
			out(202, map[string]any{"reserved_ip": addr(testIP, f.holder), "links": map[string]any{"actions": []any{map[string]int{"id": 91}}}})
		}
	case "/reserved_ipv6":
		if f.unreadable {
			out(403, nil)
			return true
		}
		ips := []any{}
		if f.v6 != 0 {
			ips = append(ips, map[string]any{"ip": "2001:db8::1", "droplet": droplet(f.v6), "region_slug": "fra1"})
		}
		out(200, map[string]any{"reserved_ipv6s": ips})
	case "/byoip_prefixes":
		prefixes := []any{}
		if f.byoip {
			prefixes = append(prefixes, map[string]string{"uuid": "a1"})
		}
		out(200, map[string]any{"byoip_prefixes": prefixes})
	case "/byoip_prefixes/a1/ips":
		out(200, map[string]any{"ips": []any{map[string]string{"region": "fra1", "resource": "opaque"}}})
	case "/reserved_ips/" + testIP:
		if f.limited {
			f.limited = false
			w.Header().Set("Retry-After", "1")
			out(429, nil)
			return true
		}
		switch {
		case f.missing && f.failAfterDelete:
			f.failAfterDelete = false
			out(http.StatusForbidden, nil)
		case f.missing:
			out(404, nil)
		case r.Method == http.MethodDelete:
			f.writes = append(f.writes, "delete")
			if f.limitDelete {
				f.limitDelete = false
				w.Header().Set("Retry-After", "1")
				out(429, nil)
				return true
			}
			if f.holder != 0 {
				out(400, nil)
				return true
			}
			f.missing = true
			w.WriteHeader(http.StatusNoContent)
		default:
			out(200, map[string]any{"reserved_ip": addr(testIP, f.holder)})
		}
	case "/reserved_ips/" + testIP + "/actions":
		var act struct {
			Type    string
			Droplet int `json:"droplet_id"`
		}
		if json.NewDecoder(r.Body).Decode(&act) != nil || r.Method != http.MethodPost {
			out(400, nil)
			return true
		}
		f.writes = append(f.writes, act.Type)
		f.holder = act.Droplet
		out(201, map[string]any{"action": map[string]any{"id": 91, "status": "in-progress"}})
	case "/actions/91":
		if f.beforeWait != nil {
			f.beforeWait()
			f.beforeWait = nil
		}
		status := "completed"
		if f.errored {
			status = "errored"
		}
		out(200, map[string]any{"action": map[string]any{"id": 91, "status": status}})
	default:
		return false
	}
	return true
}

func (f *fakeRoutes) AddressTargets(context.Context, string, string, string, string, bool) ([]Target, error) {
	return slices.Clone(f.targets), nil
}

func addressFixture(t *testing.T, b store.Backend) (*Manager, *fakeReserved, *fakeRoutes) {
	t.Helper()
	m, do := doFixture(t, b, "")
	old := m.Servers
	m.Servers = func(provider, token string) Servers {
		d := old(provider, token).(*digitalOcean)
		d.budget = nil
		return d
	}
	f := &fakeReserved{missing: true, do: do}
	do.reserved = f
	connectDO(t, m)
	rt := &fakeRoutes{}
	for i, server := range []string{"web-1", "web-2"} {
		key := providerID(int64(i + 1))
		do.droplets[int64(i+1)] = &fakeDroplet{id: int64(i + 1), name: server, status: "active", tags: []string{ownerTag(server)}, v4: "198.51.100." + key}
		rt.targets = append(rt.targets, Target{ServerID: server, Droplet: key, ProvenUntil: time.Now().Add(time.Hour)})
		if err := m.record(t.Context(), store.CloudAsset{Kind: "cloud.server", ResourceID: "csv_" + key, ServerID: server, Marker: server, State: stateReady, Provider: DigitalOcean, Account: "team-1", Location: "fra1", ProviderKey: key, ProviderClaim: key}); err != nil {
			t.Fatal(err)
		}
	}
	m.EntryRoutes = rt
	m.entryDrain = time.Millisecond
	m.entryProbeInterval = time.Millisecond
	return m, f, rt
}

const addressDomain = "shop.example.com"

func planIP(t *testing.T, m *Manager, domain string) *revision.Plan {
	t.Helper()
	p, err := m.PlanEntry(t.Context(), &api.PlanFleetEntryRequest{Domain: domain, Provider: DigitalOcean, Location: "fra1", Pool: "web", FloatingIp: true}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func currentIP(t *testing.T, m *Manager) store.CloudAsset {
	t.Helper()
	_, a, err := m.namedAsset(t.Context(), "fleet.entry", addressDomain)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestReservedIPCreateMoveReviewRelease(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := addressFixture(t, b)
		first, second := planIP(t, m, addressDomain), planIP(t, m, "other.example.com")
		if !strings.Contains(notesOf(first), "DigitalOcean lists a reserved IP as free while it's assigned to a Droplet, and $5.00 a month while it isn't. It's billed until Dockwell deletes it.") || !strings.Contains(notesOf(first), addressRisk) {
			t.Fatal(notesOf(first))
		}
		f.beforeWait = func() {
			_, a, err := m.namedAsset(ctx, "fleet.entry", addressDomain)
			if err != nil || a.ProviderClaim != testIP || a.ProviderKey != testIP || a.AttemptedAt.IsZero() {
				t.Errorf("before Wait: %+v %v", a, err)
			}
		}
		if err := m.Engine.Apply(ctx, first.Change); err != nil {
			t.Fatal(err)
		}
		if !rt.dns || f.holder != 1 || currentIP(t, m).Configured != "web-1" {
			t.Fatal("cutover")
		}
		if err := m.Engine.Apply(ctx, second.Change); err == nil || !strings.Contains(err.Error(), "one per account") {
			t.Fatalf("second commit: %v", err)
		}
		if _, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Provider: DigitalOcean, Domain: "third.example.com", Location: "fra1", Pool: "web", FloatingIp: true}, byAdmin); err == nil || !strings.Contains(err.Error(), addressDomain) {
			t.Fatalf("second plan: %v", err)
		}
		if err := m.refuseWhileOpen(ctx, DigitalOcean); err == nil {
			t.Fatal("disconnect passed")
		}
		rt.targets[0].ProvenUntil = time.Time{}
		m.reconcileEntries(ctx)
		if f.holder != 1 {
			t.Fatal("moved on lost proof")
		}
		rt.targets[0].Failed = true
		m.reconcileEntries(ctx)
		if f.holder != 2 || !slices.Equal(f.writes, []string{"create", "assign"}) {
			t.Fatal(f.writes)
		}
		f.holder = 1
		m.reconcileEntries(ctx)
		a := currentIP(t, m)
		if a.State != stateReview || a.Configured != "web-2" {
			t.Fatal(a)
		}
		checkTargetAlert(t, m, a.ResourceID, true)
		accept, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: a.Name, Provider: DigitalOcean, AcceptHolder: "web-1"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		f.holder = 2
		if err := m.Engine.Apply(ctx, accept.Change); err == nil {
			t.Fatal("accepted a different holder")
		}
		if v, err := m.TrafficEntry(ctx, a.Name); err != nil || v.GetNeedsReview() {
			t.Fatal(v, err)
		}
		release, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: a.Name, Provider: DigitalOcean, Remove: true, KeepAddress: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(notesOf(release), "Unassign "+testIP) || !strings.Contains(notesOf(release), "$5.00 a month while unassigned") {
			t.Fatal(notesOf(release))
		}
		if err := m.Engine.Apply(ctx, release.Change); err != nil {
			t.Fatal(err)
		}
		m.reconcileEntries(ctx)
		rows, err := m.entries(ctx)
		if err != nil || len(rows) != 1 || rows[0].State != stateReleased || rows[0].ProviderClaim != "" || !strings.HasPrefix(rows[0].ResourceID, a.ResourceID+"/") || rt.dns || f.holder != 0 || !slices.Equal(f.writes, []string{"create", "assign", "unassign"}) {
			t.Fatalf("release: %+v %v", rows, err)
		}
		_, _, client, err := m.addressClient(ctx, a.Account)
		if err != nil {
			t.Fatal(err)
		}
		candidates, err := m.candidates(ctx, client, store.CloudAsset{Account: a.Account, Location: a.Location, Configured: "web-1"})
		if err != nil || len(candidates) != 0 || m.unclaimedIP(ctx, a.Account, testIP) == nil {
			t.Fatal("released address appeared in a later lost create", candidates, err)
		}
		deleteTestDroplet(t, m, f, "2")
		rt.targets[0].Failed = false
		rt.targets[0].ProvenUntil = time.Now().Add(time.Hour)
		if err := m.Engine.Apply(ctx, planIP(t, m, addressDomain).Change); err != nil {
			t.Fatal(err)
		}
		archived, err := m.asset(ctx, rows[0].ResourceID)
		fresh := currentIP(t, m)
		if err != nil || archived.State != stateReleased || archived.ProviderKey != testIP || fresh.ResourceID != a.ResourceID || fresh.ProviderClaim != testIP || fresh.ChangeID == a.ChangeID {
			t.Fatalf("recreate: %+v, archived: %+v, %v", fresh, archived, err)
		}
	})
}

func readyAddress(t *testing.T, b store.Backend) (*Manager, *fakeReserved, *fakeRoutes) {
	t.Helper()
	m, f, rt := addressFixture(t, b)
	if err := m.Engine.Apply(t.Context(), planIP(t, m, addressDomain).Change); err != nil {
		t.Fatal(err)
	}
	return m, f, rt
}

func TestReservedIPLostCreate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, unassigned := range []bool{false, true} {
			t.Run(map[bool]string{false: "assigned", true: "unassigned"}[unassigned], func(t *testing.T) {
				ctx := t.Context()
				m, f, rt := addressFixture(t, b)
				f.lost, f.errored = true, unassigned
				if err := m.Engine.Apply(ctx, planIP(t, m, addressDomain).Change); !errors.Is(err, revision.ErrCloudCleanup) {
					t.Fatalf("lost create: %v", err)
				}
				a := currentIP(t, m)
				if a.State != stateUnsure || a.ProviderKey != "" || a.ProviderClaim != "" || rt.dns {
					t.Fatal(a)
				}
				f.v4 = 2 // unrelated, never a candidate
				m.searchAddresses(ctx, a.AttemptedAt.Add(time.Hour))
				m.searchAddresses(ctx, a.AttemptedAt.Add(25*time.Hour))
				m.reconcileEntries(ctx)
				if currentIP(t, m).State != stateUnsure || !slices.Equal(f.writes, []string{"create"}) {
					t.Fatal(f.writes)
				}
				review, err := m.Review(ctx, DigitalOcean)
				if err != nil || len(review.GetUnresolved()) != 1 {
					t.Fatal(review, err)
				}
				u := review.GetUnresolved()[0]
				if u.GetDomain() != addressDomain || len(u.GetCandidates()) != 1 || u.GetCandidates()[0].GetId() != testIP || (u.GetCandidates()[0].GetHolder() == "") != unassigned {
					t.Fatal(u)
				}
				req := &api.PlanResolveCloudCreateRequest{Provider: DigitalOcean, Receipt: a.ResourceID, DeleteIds: []string{"203.0.113.20"}}
				if _, err := m.PlanResolve(ctx, req, byAdmin); err == nil {
					t.Fatal("unrelated IP accepted")
				}
				req.DeleteIds = []string{testIP}
				stale, err := m.PlanResolve(ctx, req, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				old := f.holder
				f.holder = 2
				if err := m.Engine.Apply(ctx, stale.Change); err == nil {
					t.Fatal("deleted after candidate changed")
				}
				f.holder = old
				if unassigned {
					req.DeleteIds = nil
				}
				plan, err := m.PlanResolve(ctx, req, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(notesOf(plan), testIP) || unassigned && !strings.Contains(notesOf(plan), "$5.00") {
					t.Fatal(notesOf(plan))
				}
				if err := m.Engine.Apply(ctx, plan.Change); err != nil {
					t.Fatal(err)
				}
				rows, err := m.entries(ctx)
				if err != nil || len(rows) != 1 || !store.HistoricalEntry(rows[0].State) || rows[0].ProviderClaim != "" || rows[0].ProviderKey != "" {
					t.Fatal(rows, err)
				}
				if unassigned && (!slices.Equal(f.writes, []string{"create"}) || f.missing) || !unassigned && !slices.Equal(f.writes, []string{"create", "unassign", "delete"}) {
					t.Fatal(f.writes)
				}
			})
		}
	})
}

func TestReservedIPPartialCreateAndClaimCollision(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := addressFixture(t, b)
		f.errored = true
		if err := m.Engine.Apply(ctx, planIP(t, m, addressDomain).Change); err == nil || !strings.Contains(err.Error(), "deleted") {
			t.Fatalf("partial create: %v", err)
		}
		if !f.missing || !slices.Equal(f.writes, []string{"create", "delete"}) || rt.dns {
			t.Fatal(f.writes)
		}
		for _, state := range []string{stateRetired, stateReady} {
			t.Run(state, func(t *testing.T) {
				m, f, _ := addressFixture(t, b)
				prior := store.CloudAsset{Kind: "fleet.entry", Provider: DigitalOcean, Name: "prior.example.com", ResourceID: "fen_prior/1", State: state, Location: "nyc3", Account: "team-1", ProviderKey: testIP, ProviderClaim: testIP}
				if err := m.record(ctx, prior); err != nil {
					t.Fatal(err)
				}
				if err := m.Engine.Apply(ctx, planIP(t, m, addressDomain).Change); !errors.Is(err, revision.ErrCloudCleanup) {
					t.Fatalf("collision: %v", err)
				}
				m.reconcileEntries(ctx)
				old, err := m.asset(ctx, prior.ResourceID)
				a := currentIP(t, m)
				want := stateReview
				if state == stateRetired {
					want = stateRetired
				}
				if err != nil || old.State != want || old.ProviderClaim != testIP || a.State != stateReview || a.ProviderKey != testIP || a.ProviderClaim != "" || len(f.writes) != 1 {
					t.Fatal(old, a, f.writes, err)
				}
				checkTargetAlert(t, m, a.ResourceID, true)
				checkTargetAlert(t, m, prior.ResourceID, state != stateRetired)
				if state == stateRetired {
					review, err := m.Review(ctx, DigitalOcean)
					if err != nil || len(review.GetEntries()) != 1 || review.GetEntries()[0].GetName() != addressDomain || !review.GetEntries()[0].GetNeedsReview() {
						t.Fatal(review, err)
					}
					resolve, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Provider: DigitalOcean, Domain: addressDomain, Remove: true, KeepAddress: true}, byAdmin)
					if err != nil {
						t.Fatal(err)
					}
					if err := m.Engine.Apply(ctx, resolve.Change); err != nil || len(f.writes) != 1 {
						t.Fatal(err, f.writes)
					}
					if err := m.refuseWhileOpen(ctx, DigitalOcean); err != nil {
						t.Fatal(err)
					}
					if err := m.DB.View(ctx, func(tx *store.Tx) error {
						return checkRegion(ctx, tx, store.CloudAsset{Name: prior.Name, Account: prior.Account, Location: prior.Location})
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	})
}

func TestReservedIPKeeperObservations(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		a := currentIP(t, m)
		f.locked = true
		m.reconcileEntries(ctx)
		checkTargetAlert(t, m, a.ResourceID, false)
		a = currentIP(t, m)
		if a.FailedAt.IsZero() {
			t.Fatal("no first locked read")
		}
		a.FailedAt = time.Now().Add(-21 * time.Minute)
		if err := m.saveAddress(ctx, &a); err != nil {
			t.Fatal(err)
		}
		m.reconcileEntries(ctx)
		checkTargetAlert(t, m, a.ResourceID, true)
		f.locked = false
		f.limited = true
		start := time.Now()
		m.reconcileEntries(ctx)
		if time.Since(start) < time.Second || f.limited {
			t.Fatal("ignored Retry-After")
		}
		checkTargetAlert(t, m, a.ResourceID, false)
		for _, mode := range []string{"missing", "foreign", "other"} {
			f.missing = mode == "missing"
			f.holder = map[string]int{"missing": 1, "foreign": 999, "other": 2}[mode]
			m.reconcileEntries(ctx)
			if currentIP(t, m).State != stateReview || len(f.writes) != 1 {
				t.Fatal(mode, f.writes)
			}
			checkTargetAlert(t, m, a.ResourceID, true)
			e, err := m.TrafficEntry(ctx, addressDomain)
			if err != nil || !e.GetNeedsReview() || (e.GetHolder() != "") != (mode == "other") {
				t.Fatal(mode, e, err)
			}
			if mode != "other" {
				if _, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, Remove: true}, byAdmin); err == nil {
					t.Fatal("delete allowed", mode)
				}
				f.missing, f.holder = false, 1
				if e, err := m.TrafficEntry(ctx, addressDomain); err != nil || e.GetNeedsReview() {
					t.Fatal(e, err)
				}
			}
		}
		accept, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, AcceptHolder: "web-2"}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(ctx, accept.Change); err != nil {
			t.Fatal(err)
		}
		if a := currentIP(t, m); a.State != stateReady || a.Configured != "web-2" {
			t.Fatal(a)
		}
		f.holder = 0
		rt.targets[0].ProvenUntil = time.Time{}
		rt.targets[1].ProvenUntil = time.Time{}
		m.reconcileEntries(ctx)
		checkTargetAlert(t, m, a.ResourceID, true)
		if len(f.writes) != 1 || currentIP(t, m).Configured != "" {
			t.Fatal(f.writes)
		}
		rt.targets[0].ProvenUntil = time.Now().Add(time.Minute)
		m.reconcileEntries(ctx)
		if f.holder != 1 || !slices.Equal(f.writes, []string{"create", "assign"}) {
			t.Fatal(f.writes)
		}
		checkTargetAlert(t, m, a.ResourceID, false)
	})
}

func TestReservedIPRoomHoldAndCompromise(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		if err := m.keepAddress(ctx, currentIP(t, m), "web-2", true, false); err != nil || len(f.writes) != 1 {
			t.Fatalf("revoking a non-holder moved the address: %v, %v", f.writes, err)
		}
		rt.targets[0].Failed = true
		for _, busy := range []string{"v4", "v6", "byoip", "unreadable"} {
			f.v4, f.v6 = 0, 0
			if busy == "v4" {
				f.v4 = 2
			}
			if busy == "v6" {
				f.v6 = 2
			}
			f.byoip, f.unreadable = busy == "byoip", busy == "unreadable"
			e, ok, err := m.AddressEntry(ctx, addressDomain)
			if err != nil || !ok || e.Known == f.unreadable || slices.Contains(e.Free, "web-2") {
				t.Fatal(busy, e, err)
			}
			m.reconcileEntries(ctx)
			if f.holder != 1 || len(f.writes) != 1 {
				t.Fatal(busy, f.writes)
			}
		}
		f.unreadable = false
		if err := m.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "dns_guarded_held", []byte("1")) }); err != nil {
			t.Fatal(err)
		}
		m.reconcileEntries(ctx)
		if e, _, _ := m.AddressEntry(ctx, addressDomain); e.Known || len(f.writes) != 1 {
			t.Fatal(e, f.writes)
		}
		if err := m.DB.Update(ctx, func(tx *store.Tx) error { return tx.ResumeDNSWork(ctx) }); err != nil {
			t.Fatal(err)
		}
		if err := m.keepAddress(ctx, currentIP(t, m), "web-1", true, false); err != nil {
			t.Fatal(err)
		}
		if f.holder != 2 {
			t.Fatal(f.writes)
		}
		if err := m.keepAddress(ctx, currentIP(t, m), "web-2", true, false); err != nil {
			t.Fatal(err)
		}
		if f.holder != 0 || !slices.Equal(f.writes, []string{"create", "assign", "unassign"}) {
			t.Fatal(f.writes)
		}
	})
}

func TestReservedIPInterruptedDeletion(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		remove, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, Remove: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		f.limitDelete = true
		if err := m.Engine.Apply(ctx, remove.Change); err == nil {
			t.Fatal("retried deletion without a new read")
		}
		a := currentIP(t, m)
		if a.State != stateCleanup || a.Configured != "" || a.EntryPublishes() || rt.dns || f.missing || !slices.Equal(f.writes, []string{"create", "unassign", "delete"}) {
			t.Fatal(a, f.writes)
		}
		// An external reassignment to the old holder is unexplained too.
		f.holder = 1
		_, _, client, err := m.addressClient(ctx, a.Account)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.removeAddress(ctx, client, a, store.Change{ID: remove.Change}, nil); !errors.Is(err, errHolder) || currentIP(t, m).State != stateReview || len(f.writes) != 3 {
			t.Fatal(err, f.writes)
		}
		// The entry spec was cleared when removal committed. Its receipt
		// must still be reachable and resolvable from Traffic path.
		view, err := m.TrafficEntry(ctx, addressDomain)
		if err != nil || !view.GetNeedsReview() {
			t.Fatal(view, err)
		}
		release, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, Remove: true, KeepAddress: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(ctx, release.Change); err != nil || f.holder != 0 || f.missing {
			t.Fatal(err, f.writes)
		}
	})
}

func TestReservedIPRemovalAndBinding(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		a := currentIP(t, m)
		_, _, p, err := m.addressClient(ctx, a.Account)
		if err != nil {
			t.Fatal(err)
		}
		srv, err := m.asset(ctx, "csv_1")
		if err != nil {
			t.Fatal(err)
		}
		if err := m.offDroplet(ctx, p.(Servers), srv, "1"); err == nil {
			t.Fatal("delete of holder allowed")
		}
		f.missing = true
		if _, err := m.checkAccount(ctx, DigitalOcean, doToken+"-rotated", nil); err == nil || !strings.Contains(err.Error(), "reserved IP") {
			t.Fatalf("rotation: %v", err)
		}
		f.missing = false
		if _, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Provider: Vultr, Domain: addressDomain, FloatingIp: true}, byAdmin); err == nil {
			t.Fatal("Vultr allowed")
		}
		if err := m.DB.View(ctx, func(tx *store.Tx) error {
			return checkRegion(ctx, tx, store.CloudAsset{Name: "elsewhere.example.com", Location: "nyc3", Account: a.Account})
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.DB.View(ctx, func(tx *store.Tx) error { return checkDisconnectEntries(ctx, tx, DigitalOcean) }); err == nil || !strings.Contains(err.Error(), addressDomain) {
			t.Fatalf("disconnect: %v", err)
		}
		remove, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, Remove: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		f.beforeWait = func() {
			if rt.dns {
				t.Error("unassigned before restoring direct DNS")
			}
		}
		if err := m.Engine.Apply(ctx, remove.Change); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(f.writes, []string{"create", "unassign", "delete"}) || !f.missing {
			t.Fatal(f.writes)
		}
		if err := m.offDroplet(ctx, p.(Servers), srv, "1"); err != nil {
			t.Fatal(err)
		}
		rows, err := m.entries(ctx)
		if err != nil || len(rows) != 1 || !rows[0].EntryClosed() || rows[0].ProviderClaim != "" {
			t.Fatal(rows, err)
		}
	})
}

// Across eligible sets, stale proofs, failure, occupancy and external
// unassignment, the pass always keeps a surviving holder or takes a proven
// free target if there is one. No previous choice participates in this test.
func TestReservedIPSelection(t *testing.T) {
	rng := rand.New(rand.NewPCG(148, 1))
	now := time.Now()
	for range 10000 {
		room := AddressRoom{Busy: map[string]bool{}, BYOIP: rng.IntN(10) == 0}
		holder := ""
		if rng.IntN(2) == 0 {
			holder = "1"
		}
		leaving := []string{"", "1", "2"}[rng.IntN(3)]
		compromised := rng.IntN(10) == 0 && leaving == holder
		var targets []Target
		var available []string
		keep := false
		for i := 1; i <= 6; i++ {
			if rng.IntN(3) == 0 {
				continue
			}
			key := providerID(int64(i))
			failed, proven, busy := rng.IntN(4) == 0, rng.IntN(2) == 0, rng.IntN(2) == 0
			room.Busy[key] = busy
			target := Target{ServerID: key, Droplet: key, Failed: failed}
			if proven {
				target.ProvenUntil = now.Add(time.Second)
			}
			targets = append(targets, target)
			if holder == key {
				keep = !failed && !compromised && key != leaving
				continue
			}
			if key != leaving && !failed && proven && !busy && !room.BYOIP {
				available = append(available, key)
			}
		}
		if retainsAddress(targets, holder, leaving, compromised) != keep {
			t.Fatalf("wrong holder decision for %q, %+v", holder, targets)
		}
		if keep {
			continue
		}
		targets = slices.DeleteFunc(targets, func(candidate Target) bool { return candidate.ServerID == leaving })
		got := replacement(targets, room, holder, now)
		if len(available) == 0 && got.ServerID != "" || len(available) > 0 && !slices.Contains(available, got.ServerID) {
			t.Fatalf("holder %q, available %v, got %+v", holder, available, got)
		}
	}

	// Exercise the real pass as well, including the two reads bracketing
	// target selection, the room lists, the write and its read-back.
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		rnd := rand.New(rand.NewPCG(148, 2))
		for n := range 64 {
			a := currentIP(t, m)
			f.holder = 1
			a.Configured = "web-1"
			if err := m.saveAddress(ctx, &a); err != nil {
				t.Fatal(err)
			}
			f.writes, f.reads = nil, nil
			leaving := []string{"", "web-1", "web-2"}[rnd.IntN(3)]
			compromised, accepted := rnd.IntN(3) == 0, rnd.IntN(3) == 0
			f.unreadable = rnd.IntN(4) == 0
			f.v6 = 2 * rnd.IntN(2)
			rt.targets[0].Failed = rnd.IntN(3) == 0
			rt.targets[0].ProvenUntil = time.Time{}
			rt.targets[1].Failed = false
			rt.targets[1].ProvenUntil = time.Now().Add(time.Minute)
			if rnd.IntN(3) == 0 {
				rt.targets[1].ProvenUntil = time.Time{}
			}
			switch n {
			case 0: // all agents reconnecting, neither failure nor proof
				leaving = ""
				rt.targets[0].Failed = false
				rt.targets[1].ProvenUntil = time.Time{}
			case 1: // a compromised holder must be disconnected despite a failed list
				leaving, compromised, f.unreadable = "web-1", true, true
			case 2: // past the fleet's down bound, a proven replacement
				leaving, f.unreadable, f.v6 = "", false, 0
				rt.targets[0].Failed = true
				rt.targets[1].ProvenUntil = time.Now().Add(time.Minute)
			}
			keep := leaving != "web-1" && !rt.targets[0].Failed
			free := leaving != "web-2" && !f.unreadable && f.v6 == 0 && !rt.targets[1].ProvenUntil.IsZero()
			want := 1
			if !keep && free {
				want = 2
			} else if leaving == "web-1" && (compromised || accepted) {
				want = 0
			}
			err := m.keepAddress(ctx, a, leaving, compromised, accepted)
			if err != nil && !f.unreadable {
				t.Fatal(err)
			}
			if f.holder != want || len(f.writes) > 1 || (want == 1) != (len(f.writes) == 0) {
				t.Fatalf("pass %d: want %d, got %d, leaving %s, writes %v, reads %v", n, want, f.holder, leaving, f.writes, f.reads)
			}
			reads := []string{"/reserved_ips/" + testIP}
			if !keep {
				reads = append(reads, reads[0], "/reserved_ips", "/reserved_ipv6")
				if !f.unreadable {
					reads = append(reads, "/byoip_prefixes")
				}
				if want != 1 {
					reads = append(reads, "/actions/91", reads[0])
				}
			}
			if !slices.Equal(f.reads, reads) {
				t.Fatalf("pass %d: reads %v, want %v", n, f.reads, reads)
			}
			if keep {
				checkTargetAlert(t, m, a.ResourceID, false)
			}
		}
	})
}

func TestReservedIPRetirement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, _ := readyAddress(t, b)
		req := &api.PlanCloudProjectRequest{Provider: DigitalOcean, RetireOpen: true}
		if _, err := m.PlanCloudProject(ctx, req, byAdmin); err == nil || !strings.Contains(err.Error(), addressDomain) || !strings.Contains(err.Error(), "Use servers' own records") {
			t.Fatalf("retired live DNS: %v", err)
		}
		// Model an interrupted cleanup whose direct DNS has already been restored.
		a := currentIP(t, m)
		a.State = stateCleanup
		if err := m.saveAddress(ctx, &a); err != nil {
			t.Fatal(err)
		}
		plan, err := m.PlanCloudProject(ctx, req, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		other := store.CloudAsset{ResourceID: "fen_other", Kind: "fleet.entry", Provider: DigitalOcean, Location: "nyc3", State: stateReady, Name: "other.example.com", IPv4: "203.0.113.9"}
		if err := m.record(ctx, other); err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(ctx, plan.Change); err == nil || !strings.Contains(err.Error(), other.Name) {
			t.Fatalf("retired a newly published entry: %v", err)
		}
		if err := m.forget(ctx, other.ResourceID); err != nil {
			t.Fatal(err)
		}
		if err := applyProject(t, m, req); err != nil {
			t.Fatal(err)
		}
		m.reconcileEntries(ctx)
		m.searchAddresses(ctx, time.Now())
		rows, err := m.entries(ctx)
		if err != nil || len(rows) != 1 || !rows[0].EntryRetired() || rows[0].ProviderClaim != testIP || rows[0].ProviderKey != testIP || !strings.HasPrefix(rows[0].ResourceID, a.ResourceID+"/") || rows[0].ExpiresAt.IsZero() || len(f.writes) != 1 {
			t.Fatal(rows, err, f.writes)
		}
		if entry, err := m.TrafficEntry(ctx, a.Name); err != nil || entry != nil {
			t.Fatal(entry, err)
		}
		if _, err := m.entrySpec(ctx, a.ResourceID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("spec left behind: %v", err)
		}
		if err := m.refuseWhileOpen(ctx, DigitalOcean); err != nil {
			t.Fatal(err)
		}
		planIP(t, m, addressDomain)
		f.missing = true
		m.searchAddresses(ctx, time.Now())
		closed, err := m.asset(ctx, rows[0].ResourceID)
		if err != nil || !closed.EntryClosed() || closed.ProviderClaim != "" {
			t.Fatal(closed, err)
		}
	})
}

func TestReservedIPCrashAfterAssign(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, _ := readyAddress(t, b)
		a := currentIP(t, m)
		_, _, p, err := m.addressClient(ctx, a.Account)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Assign(ctx, testIP, "2"); err != nil {
			t.Fatal(err)
		}
		// No read-back before restart. The next pass cannot explain the new holder.
		m.reconcileEntries(ctx)
		if a = currentIP(t, m); a.State != stateReview || a.Configured != "web-1" || len(f.writes) != 2 {
			t.Fatal(a, f.writes)
		}
		checkTargetAlert(t, m, a.ResourceID, true)
		req := &api.PlanFleetEntryRequest{Domain: a.Name, Provider: DigitalOcean, Remove: true}
		plan, err := m.PlanEntry(ctx, req, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		f.holder = 1
		if err := m.Engine.Apply(ctx, plan.Change); err == nil || len(f.writes) != 2 {
			t.Fatal("removal did not pin the reviewed holder", err, f.writes)
		}
	})
}

func deleteTestDroplet(t *testing.T, m *Manager, f *fakeReserved, id string) {
	t.Helper()
	ctx := t.Context()
	srv, err := m.asset(ctx, "csv_"+id)
	if err != nil {
		t.Fatal(err)
	}
	_, _, client, err := m.addressClient(ctx, srv.Account)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.deleteRecorded(ctx, client.(Servers), &srv, true); err != nil {
		t.Fatal(err)
	}
	if len(f.do.saw("DELETE /v2/droplets/"+id)) != 1 {
		t.Fatal("no Droplet delete")
	}
}

func TestReservedIPAcceptedOutageDetachesOnlyHolder(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		rt.targets = rt.targets[:1]
		a := currentIP(t, m)
		edit := revision.CloudEdit{ID: a.ResourceID, Ref: resource.Ref{Kind: cloud.EntryKind, Name: addressDomain}, RemovedServer: "web-1"}
		step := resource.ProviderStep{Action: resource.ProviderDetachEntryTarget}
		if err := m.runAddress(ctx, store.Change{}, edit, step); err != nil || f.holder != 1 {
			t.Fatal(err, f.writes)
		}
		edit.AcceptedOutage = true
		if err := m.runAddress(ctx, store.Change{}, edit, step); err != nil || f.holder != 0 || currentIP(t, m).Configured != "" || !slices.Equal(f.writes, []string{"create", "unassign"}) {
			t.Fatal(err, f.writes)
		}
		deleteTestDroplet(t, m, f, "1")
	})
}

// Only the verdict is stubbed. A real removal must pass the accepted gap to
// the detach step before the provider can delete the departing Droplet.
type reservedIPGap struct{}

func (reservedIPGap) Outage(context.Context, []revision.FleetEdit) (*revision.FleetOutage, error) {
	return &revision.FleetOutage{Gaps: []revision.FleetGap{{Domain: addressDomain, Family: 4, Reason: "not_shown", Message: "No other server is shown to serve this domain over IPv4."}}}, nil
}

func (g reservedIPGap) Hold(ctx context.Context, edits []revision.FleetEdit, commit func(context.Context, func(context.Context, *store.Tx) (*revision.FleetOutage, error)) error) error {
	return commit(ctx, func(context.Context, *store.Tx) (*revision.FleetOutage, error) { return g.Outage(ctx, edits) })
}

func TestReservedIPRemovalWithAcceptedOutage(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := addressFixture(t, b)
		if err := m.Engine.Apply(ctx, planDroplet(t, m).Change); err != nil {
			t.Fatal(err)
		}
		_, srv, err := m.namedAsset(ctx, cloud.ServerKind, "web-4")
		if err != nil {
			t.Fatal(err)
		}
		rt.targets[0].ServerID, rt.targets[0].Droplet = srv.ServerID, srv.ProviderKey
		rt.targets[1].ProvenUntil = time.Time{}
		if err := m.Engine.Apply(ctx, planIP(t, m, addressDomain).Change); err != nil {
			t.Fatal(err)
		}
		// The service placement makes this removal a guarded change.
		if err := m.DB.Revise(ctx, func(tx *store.RevisionTx) error {
			envs, err := tx.ListKind(ctx, "environment")
			if err != nil {
				return err
			}
			const change, id = "chg_shop", "svc_shop"
			now := time.Now()
			if err := tx.CreateChange(ctx, store.Change{ID: change, State: store.ChangeApplied, CreatedAt: now, Plan: []byte("{}")}); err != nil {
				return err
			}
			raw, err := resource.Encode(&spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "nginx:1.27"}}})
			if err != nil {
				return err
			}
			sealed, err := m.Secrets.Seal(ctx, tx.Tx, store.InRevision(id, "service", 1), raw)
			if err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{Kind: "service", Scope: envs[0].ID, Name: "shop", ID: id, Number: 1, Change: change, Spec: sealed, At: now}); err != nil {
				return err
			}
			return tx.PlaceRevision(ctx, id, 1, []string{srv.ServerID}, now)
		}); err != nil {
			t.Fatal(err)
		}
		m.Engine.SetFleetProver(reservedIPGap{})
		edit, notes, err := m.Removal(ctx, srv.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := m.Engine.RemoveServer(ctx, revision.RemoveServer{Server: srv.ServerID, Apps: revision.AppsLeave, CloudDelete: &edit, CloudAt: "DigitalOcean", Notes: notes}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.ApplyBy(ctx, plan.Change, byAdmin); !errors.Is(err, revision.ErrFleetOutage) || f.holder == 0 {
			t.Fatal(err, f.writes)
		}
		by := byAdmin
		by.AcceptsFleetOutage = true
		if err := m.Engine.ApplyBy(ctx, plan.Change, by); err != nil {
			t.Fatal(err)
		}
		if f.holder != 0 || currentIP(t, m).Configured != "" || !slices.Equal(f.writes, []string{"create", "unassign"}) || len(f.do.saw("DELETE /v2/droplets/"+srv.ProviderKey)) != 1 {
			t.Fatal(f.writes, f.do.saw("DELETE"))
		}
	})
}

func TestReservedIPInterruptedCutover(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, rt := readyAddress(t, b)
		a := currentIP(t, m)
		rt.dns = false
		a.State, a.ExpiresAt = stateSwitching, time.Now().Add(operationTimeout)
		if err := m.saveAddress(ctx, &a); err != nil {
			t.Fatal(err)
		}
		m.reconcileEntries(ctx)
		if currentIP(t, m).State != stateSwitching {
			t.Fatal("early review")
		}
		a.ExpiresAt = time.Now().Add(-time.Second)
		if err := m.saveAddress(ctx, &a); err != nil {
			t.Fatal(err)
		}
		m.reconcileEntries(ctx)
		view, err := m.TrafficEntry(ctx, a.Name)
		if err != nil || !view.GetNeedsReview() || view.GetStateReason() != "cutover" || !currentIP(t, m).InterruptedCutover() || rt.dns || len(f.writes) != 1 {
			t.Fatal(view, err, f.writes)
		}
		review, err := m.Review(ctx, DigitalOcean)
		if err != nil || len(review.GetUnresolved()) != 1 || review.GetUnresolved()[0].GetReceipt() != a.ResourceID {
			t.Fatal(review, err)
		}
		m.reconcileEntries(ctx)
		if rt.dns || len(f.writes) != 1 {
			t.Fatal("resumed cutover")
		}
		plan, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: a.Name, Provider: DigitalOcean, Remove: true, KeepAddress: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(ctx, plan.Change); err != nil || rt.dns || f.holder != 0 {
			t.Fatal(err, f.writes)
		}
	})
}

func TestReservedIPDeleteReadBackAfterRestart(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, _ := readyAddress(t, b)
		remove, err := m.PlanEntry(ctx, &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, Remove: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		f.failAfterDelete = true
		if err := m.Engine.Apply(ctx, remove.Change); !errors.Is(err, revision.ErrCloudCleanup) {
			t.Fatal(err)
		}
		a := currentIP(t, m)
		if !f.missing || a.State != stateConfirming || a.ProviderClaim != testIP {
			t.Fatal(a)
		}
		m.reconcileEntries(ctx)
		rows, err := m.entries(ctx)
		if err != nil || len(rows) != 1 || !rows[0].EntryClosed() || rows[0].ProviderClaim != "" || !slices.Equal(f.writes, []string{"create", "unassign", "delete"}) {
			t.Fatal(rows, err, f.writes)
		}
	})
}

func TestReservedIPKeepOwnership(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		for _, mode := range []string{"foreign", "missing"} {
			t.Run(mode, func(t *testing.T) {
				ctx := t.Context()
				m, f, _ := readyAddress(t, b)
				r := &api.PlanFleetEntryRequest{Domain: addressDomain, Provider: DigitalOcean, Remove: true, KeepAddress: true}
				f.locked = true
				if _, err := m.PlanEntry(ctx, r, byAdmin); err == nil {
					t.Fatal("released while locked")
				}
				f.locked = false
				f.missing, f.holder = mode == "missing", 999
				m.reconcileEntries(ctx)
				plan, err := m.PlanEntry(ctx, r, byAdmin)
				if err != nil {
					t.Fatal(err)
				}
				if err := m.Engine.Apply(ctx, plan.Change); err != nil || len(f.writes) != 1 {
					t.Fatal(err, f.writes)
				}
				rows, err := m.entries(ctx)
				if err != nil || len(rows) != 1 || rows[0].State != stateReleased {
					t.Fatal(rows, err)
				}
			})
		}
	})
}

func TestReservedIPIndependentAccounts(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		m, f, _ := addressFixture(t, b)
		prior := store.CloudAsset{Kind: "fleet.entry", ResourceID: "fen_prior/2", Name: addressDomain, Location: "fra1", Provider: DigitalOcean, Account: "team-2", ProviderClaim: testIP, ProviderKey: testIP, State: stateRetired}
		if err := m.record(ctx, prior); err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(ctx, planIP(t, m, addressDomain).Change); err != nil {
			t.Fatal(err)
		}
		old, err := m.asset(ctx, prior.ResourceID)
		if err != nil || !old.EntryRetired() || currentIP(t, m).State != stateReady || currentIP(t, m).ProviderClaim != testIP || len(f.writes) != 1 {
			t.Fatal(old, err, f.writes)
		}
	})
}
