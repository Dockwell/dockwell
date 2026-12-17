// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"fmt"
	"testing"
	"time"
)

// P6: a service's health is its four states or none of them, however the
// share runs out among services.
func TestHealthIsAllStatesOrNone(t *testing.T) {
	for room := range 12 {
		f := Folder{Budget: &Allowance{Cap: room * EntryBytes}}
		var s Sample
		for i := range 3 {
			s.Health = append(s.Health, Health{Service: &Service{ID: fmt.Sprint("svc_", i), Name: fmt.Sprint("s", i)}, Healthy: 1})
		}
		s.Wall, s.Every = time.Unix(1800000000, 0), 10*time.Second
		f.Add(s)
		per := map[string]int{}
		for k := range f.series {
			if k.res.Service != nil {
				per[k.res.Service.ID]++
			}
		}
		for id, n := range per {
			if n != len(healthy) {
				t.Fatalf("room for %d series: %s keeps %d of its %d health states", room, id, n, len(healthy))
			}
		}
	}
}

// A metrics drain covers a bounded number of services on a server, checked
// at plan time, so a plan never admits what the agent can't send whole.
func TestPlanRefusesTooManyServices(t *testing.T) {
	inv := Inventory{}
	for range 65 {
		inv.Replicas = append(inv.Replicas, 1)
	}
	need := NeedOf(inv, []string{SourceContainerMetrics})
	if misfit, _, _ := Admit([]Shape{{Metrics: true}}, []Need{need}); misfit == Fits {
		t.Fatal("a drain over 65 services' metrics was admitted")
	}
}
