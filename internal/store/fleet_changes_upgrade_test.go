// SPDX-License-Identifier: AGPL-3.0-only

package store_test

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// A store at 0071 upgrades to 0072 with each change before it saying what it did to
// the fleet, read once from its plan as the engine wrote it, as revision.FleetOf
// says it of a new plan; and ListChanges keeps the fleet actions alone, leaving
// out a plan discarded unapplied (ADR 0130).
func TestFleetChangesUpgradeFrom71(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		location := storetest.New(t, backend)
		old, err := store.OpenAt(ctx, location, 71)
		if err != nil {
			t.Fatal(err)
		}
		host := func(r revision.ResourcePlan) revision.ResourcePlan {
			r.Ref = resource.Ref{Kind: "server.host", Scope: "srv_1", Name: "host"}
			return r
		}
		route := func(c resource.Change) revision.ResourcePlan {
			return revision.ResourcePlan{Ref: resource.Ref{Kind: "route", Scope: "env_1", Name: "shop-www"}, Changes: []resource.Change{c}}
		}
		key := func(op resource.Op) resource.Change {
			return resource.Change{Path: "fleet.sign_in_key_fingerprint", Op: op, From: "SHA256:aa", To: "SHA256:bb"}
		}
		service := revision.ResourcePlan{Ref: resource.Ref{Kind: "service", Scope: "env_1", Name: "web"}, Changes: []resource.Change{{Path: "image", Op: resource.OpModified, From: "nginx:1.27", To: "nginx:1.28"}}}
		kinds := []fleetCase{
			{"web", revision.Plan{Resources: []revision.ResourcePlan{service}}, false},
			{"reboot", revision.Plan{Resources: []revision.ResourcePlan{host(revision.ResourcePlan{Reboot: &resource.Reboot{}})}, Waves: &revision.Waves{Order: [][]string{{"srv_1"}, {"srv_2"}}}}, false},
			{"updates", revision.Plan{Resources: []revision.ResourcePlan{host(revision.ResourcePlan{Install: &resource.Install{}})}}, false},
			{"unit", revision.Plan{Resources: []revision.ResourcePlan{host(revision.ResourcePlan{Unit: &resource.Unit{Name: "nginx.service"}})}}, false},
			{"upgrade", revision.Plan{Resources: []revision.ResourcePlan{host(revision.ResourcePlan{AgentUpgrade: &resource.AgentUpgrade{}})}}, false},
			{"drain", revision.Plan{Resources: []revision.ResourcePlan{host(revision.ResourcePlan{Reboot: &resource.Reboot{}}), service}, Drains: []string{"srv_1"}}, false},
			{"remove", revision.Plan{Removes: &revision.Removal{Server: "srv_3"}}, false},
			{"move", revision.Plan{FleetMove: &revision.FleetMove{}, Resources: []revision.ResourcePlan{service}}, false},
			{"rebalance", revision.Plan{Resources: []revision.ResourcePlan{service}, Notes: []revision.Note{{Reason: "loss_rebalance", Message: "Move web from web-1 to web-2"}}}, false},
			{"ingress-on", revision.Plan{Resources: []revision.ResourcePlan{route(key(resource.OpAdded))}}, false},
			{"ingress-off", revision.Plan{Resources: []revision.ResourcePlan{route(key(resource.OpRemoved))}}, false},
			{"key-rotated", revision.Plan{Resources: []revision.ResourcePlan{route(key(resource.OpModified))}}, false},
			{"sticky", revision.Plan{Resources: []revision.ResourcePlan{route(resource.Change{Path: "fleet.sticky", Op: resource.OpAdded, To: "true"})}}, false},
			// A fleet route without a sign-in key: its address slot came or went with it.
			{"slot-on", revision.Plan{Resources: []revision.ResourcePlan{route(resource.Change{Path: "fleet.address_slot", Op: resource.OpAdded, To: "3"})}}, false},
			{"slot-off", revision.Plan{Resources: []revision.ResourcePlan{route(resource.Change{Path: "fleet.address_slot", Op: resource.OpRemoved, From: "3"})}}, false},
			{"slot-moved", revision.Plan{Resources: []revision.ResourcePlan{route(resource.Change{Path: "fleet.address_slot", Op: resource.OpModified, From: "3", To: "4"})}}, false},
			{"mesh", revision.Plan{Resources: []revision.ResourcePlan{{Ref: resource.Ref{Kind: "fleet.mesh", Scope: "org_1", Name: "mesh"}}}}, true},
		}
		// A plan of about 4 KiB, as an ordinary one is: a note that says much.
		padding := strings.Repeat("a", 3800)
		blob := func(b []byte) string {
			if backend == store.Postgres {
				return `'\x` + hex.EncodeToString(b) + `'::bytea`
			}
			return `X'` + hex.EncodeToString(b) + `'`
		}
		each := 60
		if n, err := strconv.Atoi(os.Getenv("DOCKWELL_TEST_BACKFILL_ROWS")); err == nil && n > 0 {
			// Timed at a size someone asks for, such as 50,000 rows.
			each = max(1, n/len(kinds))
		}
		want := map[string]string{}
		if err := old.Update(ctx, func(tx *store.Tx) error {
			at := 0
			for n := range each {
				for _, k := range kinds {
					at++
					id := fmt.Sprintf("chg_%04d_%s", at, k.name)
					p := k.plan
					p.Change, p.Summary = id, k.name
					p.Notes = append(append([]revision.Note{}, p.Notes...), revision.Note{Reason: "aside", Message: padding})
					b, err := json.Marshal(p)
					if err != nil {
						return err
					}
					state := "applied"
					if n == 0 && k.name == "reboot" {
						state = "discarded"
					}
					if err := store.ExecForTest(ctx, tx, fmt.Sprintf(`INSERT INTO changes (id, summary, actor, state, fingerprint, plan, created_at)
						VALUES ('%s', 'x', 'user:usr_a', '%s', 'f', %s, %d)`, id, state, blob(b), at)); err != nil {
						return err
					}
					if k.mesh {
						if err := store.ExecForTest(ctx, tx, fmt.Sprintf(`INSERT INTO change_items (change_id, position, resource_id, kind, scope, name, base_revision)
							VALUES ('%s', 0, 'msh_1', 'fleet.mesh', 'org_1', 'mesh', 0)`, id)); err != nil {
							return err
						}
					}
					want[id] = revision.FleetOf(&k.plan)
					if k.mesh {
						want[id] = store.FleetPrivateNetwork
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		db, err := store.Open(ctx, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		t.Logf("%s: migrated %d changes in %v", backend, each*len(kinds), time.Since(started).Round(time.Millisecond))

		for i, k := range kinds {
			if got := want[fmt.Sprintf("chg_%04d_%s", i+1, k.name)]; (got == "") != (k.name == "web" || k.name == "key-rotated" || k.name == "sticky" || k.name == "slot-moved") {
				t.Fatalf("FleetOf says %s is %q", k.name, got)
			}
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			var all []store.Change
			page := store.ChangePage{}
			for {
				got, err := tx.ListChanges(ctx, page, 200)
				if err != nil {
					return err
				}
				all = append(all, got...)
				if len(got) < 200 {
					break
				}
				last := got[len(got)-1]
				page = store.ChangePage{CreatedAt: last.CreatedAt, ID: last.ID}
			}
			if len(all) != len(want) {
				t.Errorf("%d changes after the upgrade, want %d", len(all), len(want))
			}
			wrong := 0
			for _, c := range all {
				if c.Fleet != want[c.ID] {
					wrong++
					if wrong <= 5 {
						t.Errorf("%s: fleet %q, want %q", c.ID, c.Fleet, want[c.ID])
					}
				}
			}

			actions, err := tx.ListChanges(ctx, store.ChangePage{Fleet: store.FleetActions}, 1000)
			if err != nil {
				return err
			}
			// Reboot, updates, unit, upgrade and drain (a reboot) each time, but the one
			// reboot discarded unapplied.
			if len(actions) != min(5*each-1, 1000) {
				t.Errorf("%d fleet actions, want %d", len(actions), min(5*each-1, 1000))
			}
			for _, c := range actions {
				if c.State == store.ChangeDiscarded {
					t.Errorf("fleet actions list %s, discarded unapplied", c.ID)
				}
			}
			// A page after the second keeps to the filter.
			page2, err := tx.ListChanges(ctx, store.ChangePage{CreatedAt: actions[1].CreatedAt, ID: actions[1].ID, Fleet: store.FleetActions}, 3)
			if err != nil {
				return err
			}
			if len(page2) != 3 || page2[0].ID != actions[2].ID {
				t.Errorf("the page after %s starts %v, want %s", actions[1].ID, page2, actions[2].ID)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// fleetCase is a kind of change the upgrade classifies.
type fleetCase struct {
	name string
	plan revision.Plan
	mesh bool
}
