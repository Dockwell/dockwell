// SPDX-License-Identifier: AGPL-3.0-only

package fleetguard

import (
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// moveTo is the edit that moves shop's copy on from to to, its count kept.
func (s *stand) moveTo(from, to string) revision.FleetEdit {
	svc := &resourcev1.Service{}
	var servers []string
	for _, x := range []string{"srv_1", "srv_2"} {
		if x != from {
			servers = append(servers, x)
		}
	}
	servers = append(servers, to)
	return revision.FleetEdit{Ref: resource.Ref{Kind: "service", Scope: "env_a", Name: "shop"}, ID: s.svcID, Before: svc, After: svc, Placed: []string{"srv_1", "srv_2"}, Servers: servers}
}

// unhealthy has srv_1's own copy of shop fail its checks everywhere.
func (s *stand) unhealthy() {
	for _, at := range []string{"srv_1", "srv_2"} {
		for _, u := range s.statuses[at].Upstreams {
			if u.GetServerId() == "srv_1" || u.GetServerId() == "" && at == "srv_1" {
				u.Healthy = false
			}
		}
	}
}

// A move keeps the service's count of copies, so it's a restart, stated on the
// plan as a deploy of a single replica is, and not refused (ADR 0147, round 5):
// with a kept copy ready elsewhere it's only a restart; with none, the plan
// says the service is unavailable until it starts there. Taking the same copy
// off with no replacement is still refused.
func TestAMoveIsARestartNotADeparture(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newStand(t, b)
		s.look(t)
		o, err := s.guard.Outage(t.Context(), []revision.FleetEdit{s.moveTo("srv_2", "srv_3")})
		if err != nil {
			t.Fatal(err)
		}
		if o.Refused() || len(o.Restarts) != 1 || o.Restarts[0].Service != "shop" || o.Restarts[0].Unavailable {
			t.Fatalf("moving shop's copy from web-2 to srv_3 with web-1's ready: %+v", o)
		}
		s.unhealthy()
		if o, err = s.guard.Outage(t.Context(), []revision.FleetEdit{s.moveTo("srv_2", "srv_3")}); err != nil {
			t.Fatal(err)
		}
		if o.Refused() || len(o.Restarts) != 1 || !o.Restarts[0].Unavailable {
			t.Fatalf("draining the healthy copy to srv_3 with the other unhealthy: %+v", o)
		}
		if o, err = s.guard.Outage(t.Context(), []revision.FleetEdit{s.moveService("srv_2")}); err != nil {
			t.Fatal(err)
		}
		if !o.Refused() {
			t.Fatalf("taking the healthy copy off with no replacement passed: %+v", o)
		}
	})
}

// A move that also changes how the route serves is no restart: the port is
// still a key, so the proof refuses it.
func TestAMoveDoesntHideARouteChange(t *testing.T) {
	s := newStand(t, store.SQLite)
	s.look(t)
	ed := s.takeOff(t, "srv_2")
	ed.After.(*resourcev1.Route).Port = 9999
	got, err := s.commit(t, ed, s.moveTo("srv_2", "srv_3"))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Refused() {
		t.Errorf("a move hid a port change: %+v", got)
	}
}
