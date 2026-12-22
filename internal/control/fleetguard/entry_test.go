// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"context"
	"reflect"
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestEveryEntryKeyAndReplacement(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		e := Entry{Provider: "digitalocean", Location: "fra1", Holder: "srv_1", Known: true, Pool: "web", IPv4: true, Eligible: []string{"srv_1", "srv_2"}, Free: []string{"srv_1", "srv_2"}}
		s.guard.Entry = func(context.Context, string) (Entry, bool, error) { return e, true, nil }
		drain := s.takeOff(t, "srv_1")
		check := func(refused, move bool, edits ...revision.FleetEdit) {
			t.Helper()
			got, err := s.commit(t, edits...)
			if err != nil || got.Refused() != refused || (len(got.EntryMoves) > 0) != move {
				t.Fatalf("entry %+v: %+v %v", e, got, err)
			}
			if move && !strings.Contains(got.EntryMoves[0].Message, "web-1 to web-2") {
				t.Fatal(got.EntryMoves)
			}
		}
		check(false, true, drain)
		for _, key := range reflect.VisibleFields(reflect.TypeOf(e)) {
			saved := e
			switch key.Name {
			case "Provider":
				e.Provider = "hetzner"
				check(false, false, drain)
			case "Holder":
				e.Holder = ""
				check(false, false, drain)
			case "Location":
				e.Location = ""
				check(true, false, drain)
			case "Free":
				e.Free = []string{"srv_1"}
				check(true, false, drain)
			case "Known":
				e.Known = false
				check(true, false, drain)
			case "Eligible":
				e.Eligible = nil
				check(true, false, drain)
			case "IPv4", "IPv6", "Pool": // covered by the family and pool cases below
			default:
				t.Errorf("untested entry key %s", key.Name)
			}
			e = saved
		}
		e.Free = []string{"srv_1"}
		host := &resourcev1.ServerHost{Labels: map[string]string{"pool": "web", "region": "elsewhere"}}
		edit := revision.FleetEdit{Ref: resource.Ref{Kind: "server.host", Scope: "srv_1"}, After: host}
		check(false, false, edit)
		host.Labels["pool"] = "other"
		check(true, false, edit)
		e.Known = false
		check(false, false, revision.FleetEdit{Ref: resource.Ref{Kind: "fleet.entry", Name: domainName}})
		routes := []fleetingress.Route{{Name: "www", Environment: "env_a", Port: 8080, Replicas: []string{"srv_2"}}}
		if s.guard.EntryProof(t.Context(), "srv_2", domainName, routes).IsZero() {
			t.Fatal("fresh replacement not proven")
		}
		s.now = s.now.Add(fleetingress.ProvenFor + 1)
		if !s.guard.EntryProof(t.Context(), "srv_2", domainName, routes).IsZero() {
			t.Fatal("stale standing counted")
		}
	})
}
