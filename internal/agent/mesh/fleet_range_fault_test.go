// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

// fault is a Docker request a test fails: by method, a part of its path, and a
// part of its body. It lets skip of them through first, then fails times of them,
// or every one after for 0.
type fault struct {
	method, path, body string
	skip, times        int
	failed             int
}

// faults fails what each fault matches, and, once down is set, every request, as
// an engine that went away.
type faults struct {
	mu    sync.Mutex
	list  []*fault
	down  bool
	after func(r *http.Request, body string) // runs on each request that passes
}

func (f *faults) check(r *http.Request) error {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if r.URL.Path == "/_ping" || strings.HasSuffix(r.URL.Path, "/version") {
		return nil
	}
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		return errors.New("the engine went away")
	}
	for _, x := range f.list {
		if r.Method != x.method || !strings.Contains(r.URL.Path, x.path) || !strings.Contains(string(body), x.body) {
			continue
		}
		if x.skip > 0 {
			x.skip--
			continue
		}
		if x.times == 0 || x.failed < x.times {
			x.failed++
			f.mu.Unlock()
			return errors.New("refused by the test")
		}
	}
	after := f.after
	f.mu.Unlock()
	// Outside the lock, so a hook can ask the engine for something itself.
	if after != nil {
		after(r, string(body))
	}
	return nil
}

// threeOn is the stand with what a move finds on its bridge: two running
// containers and a stopped one, each answering to an alias.
func threeOn(t *testing.T) (*leasedStand, *faults, *dockwellv1.DockerNetworkMove, []*docker.Container) {
	t.Helper()
	s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
	web := s.on("env_01jshop-web-1", docker.EndpointSettings{Aliases: []string{"web"}})
	api := s.on("env_01jshop-api-1", docker.EndpointSettings{Aliases: []string{"api"}})
	jobs := s.engine.AddContainer(docker.Container{
		Name: "/env_01jshop-jobs-1", State: docker.State{Status: "exited"},
		NetworkSettings: docker.ContainerNetworkSettings{Networks: map[string]*docker.EndpointSettings{s.name: {Aliases: []string{"jobs"}}}},
	})
	move := s.move(false, web, api, jobs)
	f := &faults{}
	s.engine.Intercept(f.check)
	return s, f, move, []*docker.Container{web, api, jobs}
}

// settled checks a move's end: the bridge there once, on the moved subnet or the
// one it had, with its lease; every container on it with its alias, running as it
// was; and no journal left. It gives the subnet the bridge ended on.
func settled(t *testing.T, s *leasedStand, containers []*docker.Container) string {
	t.Helper()
	n := s.engine.Network(s.name)
	if n == nil || len(n.IPAM.Config) != 1 {
		t.Fatalf("the bridge is %+v", n)
	}
	subnet := n.IPAM.Config[0].Subnet
	if subnet != s.held.String() && n.Labels[docker.LabelMeshSubnet] != subnet {
		t.Errorf("the moved bridge's labels say %v, on %s", n.Labels, subnet)
	}
	if s.lease(t) != subnet {
		t.Errorf("the lease is %s, with the bridge on %s", s.lease(t), subnet)
	}
	trials, err := s.m.Docker.ListNetworks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i := range trials {
		if trials[i].Labels[labelTrial] != "" {
			t.Errorf("the trial network stayed: %s", trials[i].Name)
		}
	}
	for _, c := range containers {
		got, err := s.m.Docker.InspectContainer(t.Context(), c.ID)
		if err != nil {
			t.Fatal(err)
		}
		ep := got.NetworkSettings.Networks[s.name]
		alias := strings.TrimPrefix(strings.TrimPrefix(c.Name, "/env_01jshop-"), "/")
		alias = strings.TrimSuffix(alias, "-1")
		if ep == nil || ep.NetworkID != n.ID && ep.NetworkID != "" || !slices.Contains(ep.Aliases, alias) {
			t.Errorf("%s ended on %+v, want the bridge %s answering to %s", c.Name, ep, n.ID, alias)
		}
		if got.State.Running != c.State.Running {
			t.Errorf("%s ended running %v, was %v", c.Name, got.State.Running, c.State.Running)
		}
	}
	if _, err := os.Stat(s.m.file(moveJournalFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the journal stayed: %v", err)
	}
	return subnet
}

// Whatever Docker call a move fails at, every container ends on a working bridge
// with what it had, the lease follows the bridge, and nothing is left half done:
// before anything came off, nothing changes; after, it goes back or finishes
// (#1060's review, H1).
func TestAMoveThatFailsAtAnyStepEndsWhole(t *testing.T) {
	const moved = `"Name":"dockwell-mesh-env_01jshop","Driver"`
	for _, c := range []struct {
		name  string
		fault fault
		// moves says whether it ends moved, or back where it was.
		moves bool
		says  string
	}{
		{name: "the trial network", fault: fault{method: http.MethodPost, path: "/networks/create", body: "-dwmove", times: 1}, says: "docker refuses network"},
		{name: "taking the first off", fault: fault{method: http.MethodPost, path: "/disconnect", times: 1}, says: "is back on"},
		{name: "taking one off later", fault: fault{method: http.MethodPost, path: "/disconnect", skip: 1, times: 1}, says: "is back on"},
		{name: "removing the old bridge", fault: fault{method: http.MethodDelete, path: "/networks/", skip: 1, times: 1}, says: "is back on"},
		{name: "making the moved bridge", fault: fault{method: http.MethodPost, path: "/networks/create", body: moved, times: 1}, says: "is back on"},
		{name: "putting one back, once", fault: fault{method: http.MethodPost, path: "/connect", times: 1}, moves: true},
		{name: "restarting one", fault: fault{method: http.MethodPost, path: "/restart", times: 1}, moves: true, says: "couldn't restart"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, f, move, containers := threeOn(t)
			x := c.fault
			f.list = []*fault{&x}
			next, err := s.m.MoveOutOfFleetRange(t.Context(), move)
			if next.IsValid() != c.moves || (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
				t.Fatalf("the move gave %v, %v; want moved %v, saying %q", next, err, c.moves, c.says)
			}
			if x.failed == 0 {
				t.Fatalf("the fault never fired")
			}
			subnet := settled(t, s, containers)
			if moved := subnet != s.held.String(); moved != c.moves {
				t.Errorf("it ended on %s, want moved %v", subnet, c.moves)
			}
		})
	}
}

// A container Docker won't put back keeps the journal, and the move finishes once
// it will, from Maintain's retry; one that went away meanwhile is left out.
func TestAMoveRetriesWhatItCouldntPutBack(t *testing.T) {
	s, f, move, containers := threeOn(t)
	f.list = []*fault{{method: http.MethodPost, path: "/connect"}} // every connect, until lifted
	next, err := s.m.MoveOutOfFleetRange(t.Context(), move)
	if err == nil || !strings.Contains(err.Error(), "couldn't put env_01jshop-web-1 back") || !strings.Contains(err.Error(), "tries again") {
		t.Fatalf("a move that couldn't put its containers back said %v", err)
	}
	if !next.IsValid() {
		t.Errorf("the bridge moved, but the move said %v", next)
	}
	if _, err := os.Stat(s.m.file(moveJournalFile)); err != nil {
		t.Fatalf("the journal went with containers off: %v", err)
	}
	if err := s.m.CheckFleetRangeMove(t.Context(), move); err == nil || !strings.Contains(err.Error(), "isn't finished") {
		t.Errorf("a plan beside an unfinished move said %v", err)
	}
	f.mu.Lock()
	f.list = nil
	f.mu.Unlock()
	var last time.Time
	s.m.resumeMoveIfDue(t.Context(), &last)
	// It resumes on a goroutine of its own, holding the move lock until it's done.
	waitForResume(t, s.m)
	if moved := settled(t, s, containers); moved != next.String() {
		t.Errorf("it finished on %s, want %v", moved, next)
	}
}

// The agent stopping mid-move, with Docker gone from the next call on, leaves the
// journal, and the agent that starts next finishes the move from it: at each point,
// the bridge gone with its containers off it among them (#1060's review, H1).
func TestAnAgentRestartedMidMoveFinishesIt(t *testing.T) {
	for _, after := range []struct {
		name  string
		match func(r *http.Request) bool
	}{
		{name: "the first container off", match: func(r *http.Request) bool { return strings.Contains(r.URL.Path, "/disconnect") }},
		{name: "the old bridge removed", match: func(r *http.Request) bool {
			return r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/networks/") && !strings.Contains(r.URL.Path, "dwmove")
		}},
		{name: "the moved bridge made", match: func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/networks/create")
		}},
	} {
		t.Run(after.name, func(t *testing.T) {
			s, f, move, containers := threeOn(t)
			creates := 0
			f.after = func(r *http.Request, body string) {
				if strings.Contains(body, "-dwmove") || strings.Contains(r.URL.Path, "dwmove") {
					return
				}
				if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/networks/create") {
					creates++
				}
				if after.match(r) {
					f.down = true
				}
			}
			if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err == nil {
				t.Fatal("a move with Docker gone mid-way said nothing")
			}
			if _, err := os.Stat(s.m.file(moveJournalFile)); err != nil {
				t.Fatalf("no journal was left: %v", err)
			}
			f.mu.Lock()
			f.down, f.after = false, nil
			f.mu.Unlock()
			// The agent that starts next: a Manager of its own on the same folder.
			again := &Manager{Dir: s.m.Dir, Docker: s.m.Docker, running: true, desired: s.m.desired, bridgesChanged: s.m.bridgesChanged}
			if err := again.ResumeFleetRangeMove(t.Context()); err != nil {
				t.Fatal(err)
			}
			settled(t, s, containers)
		})
	}
}

// A move goes on past its call: the stream ending mid-move doesn't stop it.
func TestAMoveOutlivesItsCall(t *testing.T) {
	s, f, move, containers := threeOn(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.after = func(r *http.Request, _ string) {
		if strings.Contains(r.URL.Path, "/disconnect") {
			cancel()
		}
	}
	next, err := s.m.MoveOutOfFleetRange(ctx, move)
	if err != nil || !next.IsValid() {
		t.Fatalf("a move whose call ended gave %v, %v", next, err)
	}
	if settled(t, s, containers) != next.String() {
		t.Error("it didn't end moved")
	}
}

// What a container has on the network that a move can't carry over refuses the
// move by name, before anything changes; a restarting one too (#1060's review, M1
// and M2). A MAC address goes back on with it.
func TestAMoveRefusesWhatItCantCarry(t *testing.T) {
	for _, c := range []struct {
		name string
		ep   docker.EndpointSettings
		says string
	}{
		{name: "driver options", ep: docker.EndpointSettings{DriverOpts: map[string]string{"com.example.vlan": "7"}}, says: "set of driver options"},
		{name: "links", ep: docker.EndpointSettings{Links: []string{"db:database"}}, says: "set of links"},
		{name: "a gateway priority", ep: docker.EndpointSettings{GwPriority: 10}, says: "gateway priority"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
			odd := s.on("env_01jshop-odd-1", c.ep)
			refused(t, s, s.move(false, odd), "env_01jshop-odd-1 keeps a fixed "+c.says+" on network dockwell-mesh-env_01jshop")
		})
	}
	t.Run("restarting", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		loop := s.on("env_01jshop-loop-1", docker.EndpointSettings{})
		s.engine.SetRestarting("env_01jshop-loop-1", 1)
		refused(t, s, s.move(false, loop), "env_01jshop-loop-1 keeps restarting")
	})
	// Docker gives a reconnected endpoint a MAC address of its own: it ignores the
	// one a connect asks for before API 1.54. A running container moves all the
	// same, put back by its aliases (#1069's first real-Docker run).
	t.Run("a MAC address Docker gave", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		nic := s.on("env_01jshop-nic-1", docker.EndpointSettings{Aliases: []string{"nic"}})
		before, err := s.m.Docker.InspectContainer(t.Context(), nic.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.m.MoveOutOfFleetRange(t.Context(), s.move(false, before)); err != nil {
			t.Fatal(err)
		}
		got, err := s.m.Docker.InspectContainer(t.Context(), nic.ID)
		if err != nil {
			t.Fatal(err)
		}
		was, ep := before.NetworkSettings.Networks[s.name], got.NetworkSettings.Networks[s.name]
		if ep == nil || !slices.Contains(ep.Aliases, "nic") || ep.MACAddress == was.MACAddress {
			t.Errorf("it came back as %+v, from %+v", ep, was)
		}
	})
	// One made with a MAC address of its own can't keep it, so it refuses the move.
	t.Run("a MAC address of its own", func(t *testing.T) {
		s := newLeasedStand(t, "dockwell-mesh-env_01jshop")
		nic := s.on("env_01jshop-nic-1", docker.EndpointSettings{})
		s.engine.Reports("env_01jshop-nic-1", "Config", map[string]any{"MacAddress": "02:42:ac:11:00:99"})
		refused(t, s, s.move(false, nic), "env_01jshop-nic-1 keeps a fixed MAC address")
	})
}

// Each running container that came off restarts once it's back, as it has a new
// address; a stopped one stays stopped (#1060's review, H2).
func TestAMoveRestartsWhatRuns(t *testing.T) {
	s, f, move, containers := threeOn(t)
	var mu sync.Mutex
	var restarted []string
	f.after = func(r *http.Request, _ string) {
		if _, rest, ok := strings.Cut(r.URL.Path, "/containers/"); ok && strings.HasSuffix(rest, "/restart") {
			mu.Lock() // they restart side by side
			restarted = append(restarted, strings.TrimSuffix(rest, "/restart"))
			mu.Unlock()
		}
	}
	if _, err := s.m.MoveOutOfFleetRange(t.Context(), move); err != nil {
		t.Fatal(err)
	}
	settled(t, s, containers)
	want := []string{containers[0].ID, containers[1].ID}
	slices.Sort(want)
	slices.Sort(restarted)
	if !slices.Equal(restarted, want) {
		t.Errorf("restarted %v, want the two running ones %v", restarted, want)
	}
}

// waitForResume waits for a resume Maintain started on its own goroutine to end
// the move: its journal goes once it has.
func waitForResume(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(m.file(moveJournalFile)); errors.Is(err, os.ErrNotExist) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the resume didn't end the move")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
