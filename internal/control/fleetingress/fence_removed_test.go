// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

type (
	removedAgents   struct{ *fakeAgents }
	removedBalancer struct{ *fakeAgent }
)

func (a removedAgents) Balancer(s string) (Balancer, bool) {
	b, ok := a.agents[s]
	return removedBalancer{b}, ok
}

func (b removedBalancer) FleetStatus(ctx context.Context) (*agentv1.FleetStatusResult, error) {
	st, err := b.fakeAgent.FleetStatus(ctx)
	for _, u := range st.Upstreams {
		if u.ServerId == "srv_1" && u.FleetAddressReady {
			u.Healthy = true
		}
	}
	return st, err
}

// A replica that's already off its server, its copy gone and its placement
// taken, has nothing left to fence: draining it lets go at once, rather than
// waiting out the drain's bound for a fence that can't come (the re-check's H6).
func TestARemovedReplicaHasNothingToFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k, a, m := newDirectKeeper(t, true)
		k.Agents = removedAgents{a}
		in := m.in
		original := in.Addresses
		in.Addresses = func(r Replica) []Address {
			if r.Server == "srv_2" {
				return nil
			}
			return original(r)
		}
		k.Health = fakeHealth{in}
		r := in.Routes[0]
		r.Replicas = []string{"srv_1"}
		r.Candidates = []string{"srv_2"}
		r.Ingress = []string{"srv_3"}
		k.Routes = func(context.Context) ([]Route, error) { return []Route{r}, nil }
		k.DrainBound = 3 * time.Second
		if err := k.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		release, err := k.Drain(t.Context(), resource.Ref{Kind: "service", Scope: "env_a", Name: "web"}, "srv_2", false, true)
		if err != nil {
			t.Fatalf("a replica already removed couldn't be let go: %v", err)
		}
		release(false)
	})
}
