// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
)

// Maintain never waits on a move: while one restarts its containers, the loop goes
// on ticking, and its resume doesn't queue behind the move (#1060's re-check, N1).
func TestMaintainNeverWaitsOnAMove(t *testing.T) {
	s, f, move, _ := threeOn(t)
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.after = func(r *http.Request, _ string) {
		if strings.HasSuffix(r.URL.Path, "/restart") {
			once.Do(func() { close(held) })
			<-release
		}
	}
	moved := make(chan error, 1)
	go func() {
		_, err := s.m.MoveOutOfFleetRange(context.Background(), move)
		moved <- err
	}()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the move never reached its restarts")
	}
	var last time.Time
	began := time.Now()
	s.m.resumeMoveIfDue(t.Context(), &last)
	if took := time.Since(began); took > 200*time.Millisecond {
		t.Errorf("Maintain's resume waited %s on the move", took)
	}
	ticks := make(chan struct{}, 4)
	s.m.upkeep = func(context.Context) { ticks <- struct{}{} }
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.m.Maintain(ctx); close(done) }()
	select {
	case <-ticks:
	case <-time.After(repairInterval + 3*time.Second):
		t.Error("Maintain didn't tick while a move ran")
	}
	stop()
	<-done
	close(release)
	if err := <-moved; err != nil {
		t.Fatal(err)
	}
}

// A move the agent left journaled is finished by Maintain as the agent starts, not
// only by a direct call (#1060's re-check, N8).
func TestMaintainFinishesAJournaledMove(t *testing.T) {
	s, f, move, containers := threeOn(t)
	f.after = func(r *http.Request, _ string) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/networks/") {
			f.down = true
		}
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err == nil {
		t.Fatal("a move with Docker gone mid-way said nothing")
	}
	f.mu.Lock()
	f.down, f.after = false, nil
	f.mu.Unlock()
	again := &Manager{
		Dir: s.m.Dir, Docker: s.m.Docker, running: true, desired: s.m.desired, bridgesChanged: s.m.bridgesChanged,
		upkeep: func(context.Context) {},
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { again.Maintain(ctx); close(done) }()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(again.file(moveJournalFile)); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Maintain didn't finish the journaled move")
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	<-done
	settled(t, s, containers)
}

// A container a deploy made on the old network while it moved, which names the
// removed network's ID, goes on the moved one, so it starts (#1060's re-check, N8).
func TestAMoveSweepsWhatJoinedTheOldNetworkMidMove(t *testing.T) {
	s, f, move, containers := threeOn(t)
	old := s.engine.Network(s.name)
	var late *docker.Container
	f.after = func(r *http.Request, _ string) {
		if late == nil && strings.Contains(r.URL.Path, "/disconnect") {
			late = s.engine.AddContainer(docker.Container{
				Name: "/env_01jshop-late-1", State: docker.State{Status: "created"},
				NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{
					s.name: {NetworkID: old.ID, Aliases: []string{"late"}},
				}},
			})
		}
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err != nil {
		t.Fatal(err)
	}
	settled(t, s, containers)
	got, err := s.m.Docker.InspectContainer(t.Context(), late.ID)
	if err != nil {
		t.Fatal(err)
	}
	moved := s.engine.Network(s.name)
	if ep := got.NetworkSettings.Networks[s.name]; ep == nil || ep.NetworkID == old.ID || !slices.Contains(ep.Aliases, "late") {
		t.Errorf("the container made mid-move is on %+v, not the moved bridge %s", ep, moved.ID)
	}
}

// The agent restarts what the plan said it would: a container that started or
// stopped since makes the plan stale (#1060's re-check, N2).
func TestAMoveRestartsOnlyWhatThePlanListed(t *testing.T) {
	s, _, move, _ := threeOn(t)
	move.GetContainers()[0].Restarts = false
	refused(t, s, move, "has started or stopped")
}

// A container that came back on the moved bridge on its own, bare, goes off and on
// again with its aliases, never counted as put back without them (#1060's
// re-check, N3).
func TestAMoveRestoresAContainerThatRejoinedBare(t *testing.T) {
	s, f, move, containers := threeOn(t)
	web := containers[0]
	var bare atomic.Bool
	f.after = func(r *http.Request, _ string) {
		if strings.HasSuffix(r.URL.Path, "/connect") && bare.CompareAndSwap(false, true) {
			network := strings.TrimSuffix(r.URL.Path[strings.Index(r.URL.Path, "/networks/")+len("/networks/"):], "/connect")
			// Before the move's own connect goes on, web rejoins the moved bridge bare.
			if err := s.m.Docker.ConnectEndpoint(context.Background(), network, web.ID, docker.EndpointSettings{}); err != nil {
				t.Errorf("web couldn't rejoin bare: %v", err)
			}
		}
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err != nil {
		t.Fatal(err)
	}
	if !bare.Load() {
		t.Fatal("nothing rejoined bare")
	}
	settled(t, s, containers)
}

// Each container restarts in its own time to stop, or the engine's where it set
// none, never a fixed 10 s (#1060's re-check, N4).
func TestAMoveRestartsEachInItsOwnTime(t *testing.T) {
	s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
	sixty := 60
	slow := s.engine.AddContainer(docker.Container{
		Name: "/env_01jshop-db-1", Config: docker.Config{StopTimeout: &sixty},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{s.name: {Aliases: []string{"db"}}}},
	})
	plain := s.on("env_01jshop-web-1", docker.EndpointSettings{Aliases: []string{"web"}})
	f := &faults{}
	s.engine.Intercept(f.check)
	var mu sync.Mutex
	asked := map[string]string{}
	f.after = func(r *http.Request, _ string) {
		if _, rest, ok := strings.Cut(r.URL.Path, "/containers/"); ok && strings.HasSuffix(rest, "/restart") {
			mu.Lock()
			asked[strings.TrimSuffix(rest, "/restart")] = r.URL.Query().Get("t")
			mu.Unlock()
		}
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), s.move(false, slow, plain)); err != nil {
		t.Fatal(err)
	}
	if got, ok := asked[slow.ID]; !ok || got != "60" {
		t.Errorf("the container with a 60 s grace restarted with t=%q (asked %v)", got, ok)
	}
	if got, ok := asked[plain.ID]; !ok || got != "" {
		t.Errorf("the container with no grace of its own restarted with t=%q, want the engine's (asked %v)", got, ok)
	}
}

// A trial network an earlier move left goes before the next trial, so it never
// blocks a move (#1060's re-check, N7).
func TestAMoveClearsATrialLeftBehind(t *testing.T) {
	s, _, move, containers := threeOn(t)
	s.engine.AddNetwork(docker.Network{
		Name: s.name + "-dwmove-1", Driver: "bridge", Labels: map[string]string{labelTrial: s.name},
		IPAM: docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.112.0.0/26"}}},
	})
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err != nil {
		t.Fatal(err)
	}
	settled(t, s, containers)
}

// A network something else made by the move's name while it was gone is left
// alone, with the journal kept and the network named (#1060's re-check, N9).
func TestAMoveLeavesANetworkItDidntMake(t *testing.T) {
	s, f, move, _ := threeOn(t)
	old := s.engine.Network(s.name).ID
	f.after = func(r *http.Request, _ string) {
		// Gone once the old bridge is, not the trial network before it.
		if r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/networks/"+old) {
			f.down = true
		}
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err == nil {
		t.Fatal("a move with Docker gone mid-way said nothing")
	}
	f.mu.Lock()
	f.down, f.after = false, nil
	f.mu.Unlock()
	if _, err := s.m.Docker.CreateNetwork(t.Context(), &docker.NetworkCreate{Name: s.name, Driver: "bridge"}); err != nil {
		t.Fatal(err)
	}
	err := s.m.ResumeFleetRangeMove(t.Context())
	if err == nil || !strings.Contains(err.Error(), "something else made a network named "+s.name) {
		t.Fatalf("a foreign network by the name said %v", err)
	}
	if _, err := os.Stat(s.m.file(moveJournalFile)); err != nil {
		t.Errorf("the journal went: %v", err)
	}
}

// A move that went back before a container came off restarts nothing; one that
// came off restarts once it's back (#1060's re-check, N10).
func TestARolledBackMoveRestartsOnlyWhatCameOff(t *testing.T) {
	s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
	web := s.on("env_01jshop-web-1", docker.EndpointSettings{Aliases: []string{"web"}})
	api := s.on("env_01jshop-api-1", docker.EndpointSettings{Aliases: []string{"api"}})
	move := s.move(false, web, api)
	f := &faults{list: []*fault{{method: http.MethodPost, path: "/disconnect", skip: 1, times: 1}}}
	s.engine.Intercept(f.check)
	var mu sync.Mutex
	var restarted []string
	f.after = func(r *http.Request, _ string) {
		if _, rest, ok := strings.Cut(r.URL.Path, "/containers/"); ok && strings.HasSuffix(rest, "/restart") {
			mu.Lock()
			restarted = append(restarted, strings.TrimSuffix(rest, "/restart"))
			mu.Unlock()
		}
	}
	if next, err := s.m.MoveOutOfFleetRange(t.Context(), move); err == nil || next.IsValid() {
		t.Fatalf("a refused move gave %v, %v", next, err)
	}
	settled(t, s, []*docker.Container{web, api})
	// Containers come off in ID order: the first came off and went back; the
	// second's disconnect failed, so it never did.
	first := min(web.ID, api.ID)
	if !slices.Equal(restarted, []string{first}) {
		t.Errorf("restarted %v, want only the one that came off, %s", restarted, first)
	}
}

// An agent that stopped after it journaled a move and before it took the lease
// puts the lease back as it starts, with nothing taken off (#1060's re-check, N11).
func TestAMoveJournaledBeforeItsLeasePutsTheLeaseBack(t *testing.T) {
	s, _, move, _ := threeOn(t)
	n := s.engine.Network(s.name)
	j := &moveJournal{Name: s.name, OldID: n.ID, OldLease: s.held.String(), Old: *oldRequest(n)}
	if err := s.m.saveJournal(j); err != nil {
		t.Fatal(err)
	}
	s.m.mu.Lock()
	_, err := s.m.moveLease(t.Context(), s.name)
	s.m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.m.ResumeFleetRangeMove(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.lease(t) != s.held.String() {
		t.Errorf("the lease is %s, want it back on %s", s.lease(t), s.held)
	}
	if err := s.m.CheckFleetRangeMove(t.Context(), move); err != nil {
		t.Errorf("a move after the put-back lease was refused: %v", err)
	}
}

// A bridge with IPv6 refuses the move with a fix that can be done (#1060's
// re-check, N12).
func TestAMoveRefusesABridgeWithIPv6(t *testing.T) {
	s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
	n := s.engine.Network(s.name)
	s.engine.AddNetwork(docker.Network{ID: n.ID, Name: n.Name, Driver: n.Driver, Scope: n.Scope, Labels: n.Labels, Options: n.Options, IPAM: n.IPAM, EnableIPv6: true})
	refused(t, s, s.move(false), "Move the apps on it to another server")
}

// A put-back holds when each alias asked for is reported, in whichever field and
// order a Docker version reports it, and never on the MAC address, which Docker
// changes on a reconnect (#1069's first real-Docker run).
func TestAPutBackHoldsByItsAliasesAsDockerReportsThem(t *testing.T) {
	want := docker.EndpointSettings{Aliases: []string{"web", "shop"}, MACAddress: "02:42:0a:70:0f:c5"}
	for _, c := range []struct {
		name string
		ep   docker.EndpointSettings
		ok   bool
	}{
		{name: "API 1.45 and later: exactly what was asked", ep: docker.EndpointSettings{Aliases: []string{"shop", "web"}, MACAddress: "02:42:0a:70:00:09"}, ok: true},
		{name: "before 1.45: the short ID too", ep: docker.EndpointSettings{Aliases: []string{"web", "c3f1a9e2b7d4", "shop"}}, ok: true},
		{name: "in DNSNames alone", ep: docker.EndpointSettings{DNSNames: []string{"env-web-1", "web", "shop", "c3f1a9e2b7d4"}}, ok: true},
		{name: "split between the two", ep: docker.EndpointSettings{Aliases: []string{"web"}, DNSNames: []string{"shop"}}, ok: true},
		{name: "rejoined bare", ep: docker.EndpointSettings{DNSNames: []string{"env-web-1", "c3f1a9e2b7d4"}}},
		{name: "one alias missing", ep: docker.EndpointSettings{Aliases: []string{"web"}}},
	} {
		if got := holds(&c.ep, want); got != c.ok {
			t.Errorf("%s: holds said %v", c.name, got)
		}
	}
}
