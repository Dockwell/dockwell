// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	controlmesh "github.com/dockwell/dockwell/internal/control/mesh"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	paths "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/revision"
)

type pathStreamEvent struct {
	At      time.Time
	Peer    int
	Arrived *agentv1.MeshDesired
	Applied *agentv1.MeshDesired
	Proof   string
	Report  *agentv1.MeshReport
	Error   string
}

type pathStreamAgent struct {
	*Manager
	emit    func(pathStreamEvent) error
	pull    bool
	release func() error
}

func (a *pathStreamAgent) Apply(ctx context.Context, desired *agentv1.MeshDesired) error {
	if err := a.Manager.Apply(ctx, desired); err != nil {
		_ = a.emit(pathStreamEvent{Error: err.Error()})
		return err
	}
	if desired.GetGeneration() == 2 && a.release == nil {
		release, err := a.OpenBuildPaths(ctx, []string{desired.GetPeers()[0].GetServerId()}, a.pull)
		if err != nil {
			_ = a.emit(pathStreamEvent{Error: err.Error()})
			return err
		}
		a.release = release
	}
	if desired.GetGeneration() < 2 {
		return nil
	}
	event := pathStreamEvent{Applied: a.desired}
	if lease := desired.GetPathLease(); lease.GetTrialStart() && a.trialID == lease.GetId() && a.trialPassed {
		event.Proof = lease.GetId()
	}
	return a.emit(event)
}

// The pipes stand in for the authenticated control connection. The agent
// still runs its own timers, probe listener, reports, firewall and activation.
func runPathNamespaceStream(t *testing.T, manager *Manager, fixture pathNamespaceCase) {
	t.Helper()
	manager.Dir, manager.Docker, manager.key = fixture.Self, docker.New(fixture.StreamSocket), fixture.Key
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	encoder := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	emit := func(event pathStreamEvent) error {
		event.At = time.Now()
		mu.Lock()
		defer mu.Unlock()
		return encoder.Encode(event)
	}
	desired := make(chan *agentv1.MeshDesired, 1)
	go func() {
		defer cancel()
		decoder := json.NewDecoder(os.Stdin)
		for {
			var policy agentv1.MeshDesired
			if err := decoder.Decode(&policy); err != nil {
				if !errors.Is(err, io.EOF) {
					_ = emit(pathStreamEvent{Error: err.Error()})
				}
				return
			}
			if policy.GetGeneration() >= 2 && emit(pathStreamEvent{Arrived: &policy}) != nil {
				return
			}
			select {
			case desired <- &policy:
			case <-ctx.Done():
				return
			}
		}
	}()
	agent := &pathStreamAgent{Manager: manager, emit: emit, pull: fixture.TCP == "client"}
	if err := RunStream(ctx, agent, slog.New(slog.NewTextHandler(os.Stderr, nil)), desired, func(report *agentv1.MeshReport) error {
		return emit(pathStreamEvent{Report: report})
	}); err != nil {
		t.Fatal(err)
	}
	if agent.release != nil {
		_ = agent.release()
	}
}

func startPathNamespaceStream(ctx context.Context, t *testing.T, cmd *exec.Cmd, peer int, id string, control *controlmesh.Manager, events chan<- pathStreamEvent) func() {
	t.Helper()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	encoder := json.NewEncoder(in)
	publish := control.Connect(ctx, id, func(policy *agentv1.MeshDesired) error { return encoder.Encode(policy) })
	done := make(chan struct{})
	go func() {
		defer close(done)
		decoder := json.NewDecoder(out)
		for {
			var event pathStreamEvent
			if err := decoder.Decode(&event); err != nil {
				event.Error = fmt.Sprintf("agent stream ended: %v", err)
			}
			if event.Report != nil {
				publish(event.Report)
			}
			event.Peer = peer
			select {
			case events <- event:
			case <-ctx.Done():
				return
			}
			if event.Error != "" {
				return
			}
		}
	}()
	return func() {
		_ = in.Close()
		<-done
		_ = cmd.Wait()
	}
}

func verifyProductionHandoff(ctx context.Context, t *testing.T, ns, ids []string, rev *revision.Engine, control *controlmesh.Manager) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	var cleanup []func()
	defer func() {
		cancel()
		for _, closeStream := range cleanup {
			closeStream()
		}
	}()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	events := make(chan pathStreamEvent, 32)
	roles := []string{"client", "server"}
	var agentCgroups [2]string
	for i, name := range ns {
		meshTrialCommand(ctx, t, name, "sysctl", "-w", "net.ipv4.ip_forward=1")
		meshTrialCommand(ctx, t, name, "iptables", "-N", "DOCKER-USER")
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		// Each agent has its own cgroup. The echo helper uses that same cgroup
		// so its build-transfer TCP socket follows the production firewall rule.
		group, err := os.MkdirTemp(nftCgroupRoot, "dockwell-path-agent-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(group); err != nil {
				t.Errorf("remove fixture agent cgroup %s: %v", group, err)
			}
		})
		agentCgroups[i] = filepath.Base(group)
		cmd := pathNamespaceHelper(ctx, t, name, exe, pathNamespaceCase{
			StreamSocket: engine.Socket, Self: t.TempDir(), Key: key, TCP: roles[i], AgentCgroup: agentCgroups[i],
		})
		cleanup = append(cleanup, startPathNamespaceStream(ctx, t, cmd, i, ids[i], control, events))
	}
	wait := func(phase string, limit time.Duration, reached func(pathStreamEvent) bool) {
		t.Helper()
		timer := time.NewTimer(limit)
		defer timer.Stop()
		for {
			select {
			case event := <-events:
				if event.Error != "" || event.Report.GetUnavailable() != "" {
					t.Fatalf("peer %d during %s: %s%s", event.Peer+1, phase, event.Error, event.Report.GetUnavailable())
				}
				if reached(event) {
					return
				}
			case <-timer.C:
				t.Fatalf("production mesh did not reach %s within %s", phase, limit)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	var ready [2]bool
	wait("both probe listeners", 12*time.Second, func(event pathStreamEvent) bool {
		if event.Report.GetSupportsPathHandoff() && len(event.Report.GetTailscaleAddresses()) != 0 {
			ready[event.Peer] = true
		}
		return ready[0] && ready[1]
	})
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	plan, err := control.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
	if err != nil {
		t.Fatal(err)
	}
	if err := rev.Apply(ctx, plan.Change); err != nil {
		t.Fatal(err)
	}
	control.Wake()
	var installed [2]*agentv1.MeshDesired
	wait("initial IPv4 installation", 20*time.Second, func(event pathStreamEvent) bool {
		if d := event.Applied; d.GetGeneration() == 2 && len(d.GetPeers()) == 1 && strings.HasPrefix(d.GetPeers()[0].GetEndpoint(), "198.51.100.") {
			installed[event.Peer] = d
		}
		return installed[0] != nil && installed[1] != nil
	})
	dir := t.TempDir()
	address := strings.TrimSuffix(installed[1].GetAddress(), "/32")
	for i, role := range roles {
		cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{
			TCP: role, Self: dir, Peer: address, EchoPort: paths.BuildPort, AgentCgroup: agentCgroups[i],
		})
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		cleanup = append(cleanup, func() { _ = cmd.Wait() })
	}
	progress := func() tcpProgress {
		var progress tcpProgress
		if raw, err := os.ReadFile(filepath.Join(dir, "count")); err == nil {
			if err := json.Unmarshal(raw, &progress); err != nil {
				t.Fatal(err)
			}
		}
		return progress
	}
	// Wait for the next ordinary successful installed-path probe on each end
	// once TCP is running. Break just after the second agent's report arrives.
	var sampled [2]time.Time
	wait("fresh installed path samples with live TCP", 45*time.Second, func(event pathStreamEvent) bool {
		if event.Report.GetGeneration() == 2 && progress().Received >= 5 && slices.ContainsFunc(event.Report.GetPathResults(), func(row *agentv1.MeshPathProbeResult) bool {
			return row.GetPayloadSize() == 0 && row.GetEndpoint().GetAddress() == installed[event.Peer].GetPeers()[0].GetEndpoint() &&
				row.GetOutcome() == paths.ProbePassed && event.At.Sub(time.Unix(row.GetCheckedUnix(), 0)) < 3*time.Second
		}) {
			sampled[event.Peer] = event.At
		}
		return !sampled[0].IsZero() && !sampled[1].IsZero() && time.Since(sampled[0]) < 3*time.Second && time.Since(sampled[1]) < 3*time.Second
	})
	broken := time.Now()
	blockMeshWAN(ctx, t, ns...)
	t.Logf("production fallback +0s: WAN drop after samples %s and %s ago", broken.Sub(sampled[0]).Round(time.Millisecond), broken.Sub(sampled[1]).Round(time.Millisecond))
	var proofs [2]pathStreamEvent
	var arrivals, applied [2]bool
	var prepare, activation [2]string
	wait("committed Tailscale policy on both agents", 24*time.Second, func(event pathStreamEvent) bool {
		i := event.Peer
		if lease := event.Arrived.GetPathLease(); event.Arrived.GetGeneration() == 2 && lease.GetId() != "" {
			if lease.GetTrialStart() && activation[i] != lease.GetId() {
				activation[i] = lease.GetId()
				t.Logf("production fallback +%s: peer %d received trial activation", event.At.Sub(broken).Round(time.Millisecond), i+1)
			} else if !lease.GetTrialStart() && prepare[i] != lease.GetId() {
				prepare[i] = lease.GetId()
				t.Logf("production fallback +%s: peer %d received prepare", event.At.Sub(broken).Round(time.Millisecond), i+1)
			}
		}
		if event.Proof != "" {
			proofs[i] = event
			t.Logf("production fallback +%s: peer %d restored its settled path after its live proof", event.At.Sub(broken).Round(time.Millisecond), i+1)
		}
		if event.Arrived.GetGeneration() == 3 && !arrivals[i] {
			arrivals[i] = true
			if proofs[0].Proof == "" || proofs[0].Proof != proofs[1].Proof {
				t.Fatal("production fallback committed before both agents proved the same live trial")
			}
			last := proofs[0].At
			if proofs[1].At.After(last) {
				last = proofs[1].At
			}
			elapsed, commit := event.At.Sub(broken), event.At.Sub(last)
			t.Logf("production fallback +%s: peer %d received the committed policy (%s after both live proofs)", elapsed.Round(time.Millisecond), i+1, commit.Round(time.Millisecond))
			if elapsed >= 20*time.Second || commit >= 6*time.Second {
				t.Fatalf("production fallback exceeded its commit limit: %s after break, %s after both proofs", elapsed, commit)
			}
		}
		if event.Applied.GetGeneration() == 3 && !applied[i] {
			if !strings.HasPrefix(event.Applied.GetPeers()[0].GetEndpoint(), "100.64.0.") {
				t.Fatalf("peer %d installed the wrong fallback: %v", i+1, event.Applied)
			}
			applied[i] = true
			t.Logf("production fallback +%s: peer %d installed the committed policy", event.At.Sub(broken).Round(time.Millisecond), i+1)
		}
		return applied[0] && applied[1]
	})
	sent := progress().Sent
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		if row := progress(); row.Received > sent {
			if row.MaxStall >= 35*time.Second {
				t.Fatalf("the original TCP connection stalled %s (limit 35s)", row.MaxStall)
			}
			t.Logf("production TCP cutover echoed frame %d, longest stall %s", row.Received, row.MaxStall)
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("the original TCP connection never echoed a new frame after production fallback")
}
