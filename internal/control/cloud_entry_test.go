// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/store"
)

func TestReservedIPUnknownGuardRequiresOutageCode(t *testing.T) {
	const domain, name = "reserved.example.com", "reserved"
	ms, _ := guardedFleet(t, func(s *Server) {
		s.fleetIngress.guarded.Entry = func(context.Context, string) (fleetguard.Entry, bool, error) {
			return fleetguard.Entry{IPv4: true, Provider: provision.DigitalOcean, Location: "fra1"}, true, nil
		}
	})
	ms.seedLiveFleetDomainOnCloudflare(t, name, domain)
	ch := propose(t, ms.person, "Take move-2 off "+domain, fleetRouteEdit(ms, name, domain, ms.server))
	plan := ch.GetPlan()
	if !plan.GetFleetOutage() || !slices.ContainsFunc(plan.GetNotes(), func(n *api.PlanNote) bool { return strings.Contains(n.GetMessage(), "reserved IP at DigitalOcean") }) {
		t.Fatal(plan)
	}
	if err := ms.applyWithPasskey(t, ch); err == nil || !strings.Contains(err.Error(), "Stop serving anyway") {
		t.Fatalf("missing code: %v", err)
	}
	w := watch(t, ms.person, ch.GetId())
	fp := plan.GetFingerprint()
	if _, err := applyChange(t, ms.person, &api.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: fp, AcceptFleetOutage: fp[:8]}); err != nil {
		t.Fatal(err)
	}
	if got := waitWatch(t, w).last(); got.GetState() != api.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatal(got)
	}
}

func TestReservedIPTargetsRequireReceiptAndFreshProof(t *testing.T) {
	const domain, name = "entry.example.com", "entry"
	ms, statuses := guardedStand(t, name, domain, false)
	statuses.serve(ms.env, name, true, ms.server, ms.second)
	ms.look(t)
	ctx := t.Context()
	first := &api.Server{Id: ms.server, Labels: map[string]string{"pool": "web", "region": "nyc3"}}
	second := &api.Server{Id: ms.second, Labels: map[string]string{"pool": "web"}}
	r := &cloudEntryRoutes{db: ms.f.store, secrets: ms.f.keeper, guard: ms.f.server.fleetIngress.guarded, records: ms.f.server.fleetIngress.records, servers: func() []*api.Server { return []*api.Server{first, second} }}
	save := func(a store.CloudAsset) {
		t.Helper()
		if err := r.db.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudAsset(ctx, a) }); err != nil {
			t.Fatal(err)
		}
	}
	a := store.CloudAsset{ResourceID: "csv_a", Kind: "cloud.server", Provider: provision.DigitalOcean, Location: "fra1", Account: "team", ProviderClaim: "1", ProviderKey: "1", ServerID: first.GetId(), State: "ready"}
	save(a)
	other := a
	other.ResourceID, other.ServerID, other.ProviderKey, other.ProviderClaim, other.Location = "csv_b", ms.second, "2", "2", "nyc3"
	save(other)
	check := func(n int, proven bool) {
		t.Helper()
		targets, err := r.AddressTargets(ctx, domain, "web", "fra1", "team", true)
		if err != nil || len(targets) != n || n != 0 && (targets[0].ServerID != ms.server || targets[0].ProvenUntil.After(time.Now()) != proven) {
			t.Fatalf("targets: %+v %v", targets, err)
		}
	}
	check(1, true)
	checkDown := func(want bool) {
		t.Helper()
		got, err := r.AddressTargets(ctx, domain, "web", "fra1", "team", true)
		if err != nil || len(got) != 1 || got[0].Failed != want || !got[0].ProvenUntil.IsZero() {
			t.Fatalf("unreachable target: %+v %v, want failed=%t", got, err, want)
		}
	}
	first.Connection, second.Connection = api.Connection_CONNECTION_UNREACHABLE, api.Connection_CONNECTION_CONNECTED
	first.LastSeenTime = timestamppb.Now()
	checkDown(false)
	first.Connection = api.Connection_CONNECTION_CONNECTED
	check(1, true)
	first.Connection = api.Connection_CONNECTION_UNREACHABLE
	first.LastSeenTime = timestamppb.New(time.Now().Add(-fleet.DownAfter - time.Second))
	checkDown(true)
	second.Connection = api.Connection_CONNECTION_UNREACHABLE
	checkDown(false)
	first.Connection, second.Connection = api.Connection_CONNECTION_CONNECTED, api.Connection_CONNECTION_CONNECTED
	statuses.serve(ms.env, name, false, ms.server, ms.second)
	check(1, false)
	first.Cordoned = true
	check(0, false)
	first.Cordoned = false
	first.DrainChangeId = "chg_drain"
	check(0, false)
	first.DrainChangeId = ""
	first.Labels["pool"] = "elsewhere"
	check(0, false)
	first.Labels["pool"] = "web"
	a.Account = "other"
	save(a)
	check(0, false)
	a.Account, a.ProviderClaim = "team", ""
	save(a)
	check(0, false)
	a.ProviderClaim, a.Provider = "1", provision.Vultr
	save(a)
	check(0, false)
}
