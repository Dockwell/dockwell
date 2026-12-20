// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	controlmesh "github.com/dockwell/dockwell/internal/control/mesh"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	paths "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type pathStreamEvent struct {
	At       time.Time
	Started  time.Time
	Sampled  time.Time
	Received time.Time
	Accepted time.Time
	Peer     int
	Sent     *agentv1.MeshDesired
	Arrived  *agentv1.MeshDesired
	Applied  *agentv1.MeshDesired
	Proof    string
	Report   *agentv1.MeshReport
	Error    string
}

type pathStreamAgent struct {
	*Manager
	emit    func(pathStreamEvent) error
	sampled time.Time
}

func (a *pathStreamAgent) sampleReport(ctx context.Context, echo sampleEcho) *agentv1.MeshReport {
	report := a.Manager.sampleReport(ctx, echo)
	// RunStream joins the sample before it sends the report. Timestamp the
	// completed kernel read in the namespace, before encoding or delivery.
	a.sampled = time.Now()
	return report
}

func (a *pathStreamAgent) Apply(ctx context.Context, desired *agentv1.MeshDesired) error {
	start := time.Now()
	if err := a.Manager.Apply(ctx, desired); err != nil {
		_ = a.emit(pathStreamEvent{Error: err.Error()})
		return err
	}
	if desired.GetGeneration() < 2 {
		return nil
	}
	event := pathStreamEvent{Started: start, Applied: a.desired}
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
	manager.Log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug})).With("cgroup", fixture.AgentCgroup)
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
	agent := &pathStreamAgent{Manager: manager, emit: emit}
	if err := RunStream(ctx, agent, manager.Log, desired, func(report *agentv1.MeshReport) error {
		return emit(pathStreamEvent{Report: report, Sampled: agent.sampled})
	}); err != nil {
		t.Fatal(err)
	}
}

func startPathNamespaceStream(ctx context.Context, t *testing.T, cmd *exec.Cmd, peer int, serverID string, control *controlmesh.Manager, events chan<- pathStreamEvent) func() {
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
	publish := control.Connect(ctx, serverID, func(policy *agentv1.MeshDesired) error {
		if policy.GetPathLease().GetId() != "" || policy.GetGeneration() >= 3 {
			select {
			case events <- pathStreamEvent{Peer: peer, At: time.Now(), Sent: policy}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return encoder.Encode(policy)
	})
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
				event.Received = time.Now()
				publish(event.Report)
				event.Accepted = time.Now()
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

func pathFixtureCgroup(t *testing.T, prefix string) string {
	t.Helper()
	group, err := os.MkdirTemp(nftCgroupRoot, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(group); err != nil {
			t.Errorf("remove fixture cgroup %s: %v", group, err)
		}
	})
	return filepath.Base(group)
}

func placePathStreamWorkloads(ctx context.Context, t *testing.T, db *store.DB, servers []string) string {
	t.Helper()
	scope := meshtest.Environments(t, db, 1)[0]
	now := time.Now()
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		change := id.New(id.Change)
		if err := tx.CreateChange(ctx, store.Change{ID: change, Summary: "Place TCP echo workloads", Actor: revision.SystemActor, State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		raw, err := resource.Encode(&spec.Service{Runs: &spec.Service_App{App: &spec.Container{Image: "busybox:1.37"}}})
		if err != nil {
			return err
		}
		workload, err := tx.AddRevision(ctx, store.NewRevision{Kind: string(service.Kind), Scope: scope, Name: "mesh-echo", ID: id.New(id.Service), Spec: raw, Change: change, At: now})
		if err != nil {
			return err
		}
		if err := tx.PlaceRevision(ctx, workload.ID, workload.Revision, servers, now); err != nil {
			return err
		}
		for _, server := range servers {
			if err := tx.SetDeploymentState(ctx, store.Deployment{ResourceID: workload.ID, Revision: workload.Revision, Server: server, State: store.DeploymentLive, UpdatedAt: now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return scope
}

func approvePathStreamMembers(ctx context.Context, t *testing.T, rev *revision.Engine, control *controlmesh.Manager) {
	t.Helper()
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	plan, err := control.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
	if err != nil {
		t.Fatalf("plan the fixture's mesh: %v", err)
	}
	if err := rev.Apply(ctx, plan.Change); err != nil {
		t.Fatalf("apply the fixture's mesh: %v", err)
	}
	control.Wake()
}

func TestMeshPathStreamWorkloadSetup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ids := []string{"a", "b"}
	wan := []string{"198.51.100.1", "198.51.100.2"}
	db, rev, control := startPathFixtureControl(ctx, t, ids, wan)
	scope := placePathStreamWorkloads(ctx, t, db, ids)
	var updates [2]chan *agentv1.MeshDesired
	var publish [2]func(*agentv1.MeshReport)
	var reports [2]*agentv1.MeshReport
	for i, serverID := range ids {
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		pub := key.PublicKey()
		reports[i] = &agentv1.MeshReport{PublicKey: pub[:], SupportsPathProbes: true, SupportsPathHandoff: true, SupportsPaddedPathProbes: true}
		updates[i] = make(chan *agentv1.MeshDesired, 8)
		publish[i] = control.Connect(ctx, serverID, func(policy *agentv1.MeshDesired) error {
			select {
			case updates[i] <- policy:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		publish[i](reports[i])
	}
	approvePathStreamMembers(ctx, t, rev, control)
	wait := func(peer int, phase string, ready func(*agentv1.MeshDesired) bool) *agentv1.MeshDesired {
		t.Helper()
		for {
			select {
			case d := <-updates[peer]:
				if ready(d) {
					return d
				}
			case <-ctx.Done():
				t.Fatalf("peer %s did not receive %s: %v", ids[peer], phase, ctx.Err())
			}
		}
	}
	for i := range ids {
		grant := wait(i, "its initial probe grant", func(d *agentv1.MeshDesired) bool {
			return len(d.GetPathProbes().GetPeers()) == 1 && len(d.GetPathProbes().GetPeers()[0].GetEndpoints()) == 1
		}).GetPathProbes().GetPeers()[0]
		report := proto.CloneOf(reports[i])
		report.PathResults = []*agentv1.MeshPathProbeResult{{
			ServerId: grant.GetServerId(), GrantId: grant.GetGrantId(), Endpoint: grant.GetEndpoints()[0],
			Outcome: paths.ProbePassed, ObservedSource: wan[i], RttMicros: 1000, CheckedUnix: time.Now().Unix(),
		}}
		publish[i](report)
	}
	var subnets [2]string
	for i := range ids {
		d := wait(i, "the measured IPv4 policy", func(d *agentv1.MeshDesired) bool {
			return d.GetGeneration() == 2 && len(d.GetPeers()) == 1 && d.GetPeers()[0].GetEndpoint() == wan[1-i]+":51820"
		})
		subnets[i] = paths.Network(netip.MustParsePrefix(d.GetContainerBlock()), 0).String()
		report := proto.CloneOf(reports[i])
		report.Running, report.Generation, report.Applied = true, d.GetGeneration(), paths.PolicyDigest(d)
		report.Networks = []*agentv1.MeshNetwork{{Scope: scope, Subnet: subnets[i]}}
		publish[i](report)
	}
	for i := range ids {
		wait(i, "the remote workload's forwarding policy", func(d *agentv1.MeshDesired) bool {
			return len(d.GetPeers()) == 1 && slices.ContainsFunc(d.GetPeers()[0].GetNetworks(), func(network *agentv1.MeshNetwork) bool {
				return network.GetScope() == scope && network.GetSubnet() == subnets[1-i]
			})
		})
	}
}

type pathStreamWorkload struct {
	namespace string
	bridge    string
	subnet    netip.Prefix
	address   netip.Addr
}

func setupPathStreamWorkload(ctx context.Context, t *testing.T, host string, peer int, block netip.Prefix, scope string, engine *dockertest.Engine) pathStreamWorkload {
	t.Helper()
	workload := pathStreamWorkload{namespace: fmt.Sprintf("dockwell-path-workload-%d-%d", os.Getpid(), peer), subnet: paths.Network(block, 0)}
	gateway := workload.subnet.Addr().Next()
	workload.address = gateway.Next()
	meshTrialCommand(ctx, t, "", "ip", "netns", "add", workload.namespace)
	t.Cleanup(func() {
		if out, err := exec.Command("ip", "netns", "delete", workload.namespace).CombinedOutput(); err != nil {
			t.Errorf("remove workload namespace: %v: %s", err, out)
		}
	})
	networkID := fmt.Sprintf("%012x", peer+1)
	bridge := "br-" + networkID
	workload.bridge = bridge
	meshTrialCommand(ctx, t, "", "ip", "-n", host, "link", "add", bridge, "type", "bridge")
	meshTrialCommand(ctx, t, "", "ip", "-n", host, "addr", "add", netip.PrefixFrom(gateway, workload.subnet.Bits()).String(), "dev", bridge)
	meshTrialCommand(ctx, t, "", "ip", "-n", host, "link", "set", bridge, "up")
	meshTrialCommand(ctx, t, "", "ip", "-n", host, "link", "add", "workload0", "type", "veth", "peer", "name", "eth0", "netns", workload.namespace)
	meshTrialCommand(ctx, t, "", "ip", "-n", host, "link", "set", "workload0", "master", bridge, "up")
	meshTrialCommand(ctx, t, "", "ip", "-n", workload.namespace, "link", "set", "lo", "up")
	// Keep TCP segments within both candidate paths' ceilings during the handoff.
	meshTrialCommand(ctx, t, "", "ip", "-n", workload.namespace, "link", "set", "eth0", "mtu", strconv.Itoa(paths.TailscaleMTU), "up")
	meshTrialCommand(ctx, t, "", "ip", "-n", workload.namespace, "addr", "add", netip.PrefixFrom(workload.address, workload.subnet.Bits()).String(), "dev", "eth0")
	meshTrialCommand(ctx, t, "", "ip", "-n", workload.namespace, "route", "add", "default", "via", gateway.String())
	engine.AddNetwork(docker.Network{
		ID: networkID, Name: docker.Project(scope) + "_default", Driver: "bridge",
		Labels: map[string]string{labelScope: docker.Project(scope), labelSubnet: workload.subnet.String()},
		IPAM:   docker.IPAM{Config: []docker.IPAMConfig{{Subnet: workload.subnet.String()}}},
	})
	return workload
}

func logPathStreamState(ctx context.Context, t *testing.T, ns []string, reports [2]*agentv1.MeshReport, workloads [2]pathStreamWorkload) {
	t.Helper()
	logCommand := func(namespace string, args ...string) {
		t.Helper()
		local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		out, err := exec.CommandContext(local, "nsenter", append([]string{"--net=/var/run/netns/" + namespace, "--"}, args...)...).CombinedOutput()
		t.Logf("%s %v (%v):\n%s", namespace, args, err, out)
	}
	exe, exeErr := os.Executable()
	for i, name := range ns {
		t.Logf("peer %d last agent report: %v", i+1, reports[i])
		if exeErr == nil {
			// The kernel's own WireGuard counters at the time of the failure:
			// whether a handshake ever completed and what each end has sent.
			local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			out, err := pathNamespaceHelper(local, t, name, exe, pathNamespaceCase{Inspect: paths.Interface, InspectPeers: true}).CombinedOutput()
			cancel()
			t.Logf("%s WireGuard peers (%v):\n%s", name, err, out)
		}
		logCommand(name, "nft", "-nn", "list", "ruleset")
		logCommand(name, "iptables-legacy", "-t", "mangle", "-S")
		logCommand(name, "ip", "-4", "route", "show")
		if workload := workloads[i].namespace; workload != "" {
			logCommand(workload, "ss", "-ntpi")
		}
	}
}

// pathStreamReturns is the controller's pathReturns: corroborated ordinary
// passes a candidate direction needs before fallback can try it. It also
// needs two padded passes.
const pathStreamReturns = 2

// pathStreamEvidence follows, from the agents' own reports, what the
// controller's fallback gates read: inner echoes on the installed path,
// installed-path probe misses, and the Tailscale passes in each direction
// that the far agent's receipts corroborate, as testedTrialDirection counts
// them.
type pathStreamEvidence struct {
	ids        []string
	rows       [2][]pathStreamRow
	receipts   [2]map[string]*agentv1.MeshPathReceipt
	probes     [2]*agentv1.MeshPathProbePeer
	echoMisses [2]int
}

type pathStreamRow struct {
	*agentv1.MeshPathProbeResult
	at time.Time
}

func newPathStreamEvidence(ids []string) *pathStreamEvidence {
	e := &pathStreamEvidence{ids: ids}
	for i := range e.receipts {
		e.receipts[i] = make(map[string]*agentv1.MeshPathReceipt)
	}
	return e
}

func (e *pathStreamEvidence) observe(event pathStreamEvent) {
	i := event.Peer
	for _, peer := range event.Arrived.GetPathProbes().GetPeers() {
		if peer.GetServerId() == e.ids[1-i] {
			e.probes[i] = peer
		}
	}
	report := event.Report
	if report == nil {
		return
	}
	for _, row := range report.GetPathResults() {
		if row.GetServerId() == e.ids[1-i] {
			e.rows[i] = append(e.rows[i], pathStreamRow{row, event.At})
		}
	}
	for _, receipt := range report.GetPathReceipts() {
		if receipt.GetServerId() == e.ids[1-i] {
			e.receipts[i][string(receipt.GetKeyId())+string(receipt.GetNonce())] = receipt
		}
	}
	if peers := report.GetPeers(); len(peers) != 0 {
		if peers[0].GetProbePassed() {
			e.echoMisses[i] = 0
		} else {
			e.echoMisses[i]++
		}
	}
}

// tailscalePasses counts the latest passes in a row from one agent to the
// other's Tailscale endpoint, of one payload size, that are fresh and that
// the far agent received. A newest pass waits up to 5 s for its receipt, as
// the controller's does.
func (e *pathStreamEvidence) tailscalePasses(from int, size uint32, now time.Time) int {
	count := 0
	for k := len(e.rows[from]) - 1; k >= 0; k-- {
		row := e.rows[from][k]
		if row.GetEndpoint().GetKind() != paths.PathTailscale || row.GetPayloadSize() != size {
			continue
		}
		grant := e.probes[from].GetGrantId()
		if row.GetOutcome() != paths.ProbePassed || now.Sub(time.Unix(row.GetCheckedUnix(), 0)) > paths.ProbeFreshness ||
			size != 0 && grant != "" && row.GetGrantId() != grant {
			break
		}
		receipt := e.receipts[1-from][string(row.GetKeyId())+string(row.GetNonce())]
		if receipt == nil && count == 0 && now.Sub(row.at) <= 5*time.Second {
			continue
		}
		if receipt == nil || receipt.GetDestination() != row.GetEndpoint().GetAddress() || !receipt.GetTailscale() || receipt.GetPayloadSize() != size {
			break
		}
		count++
	}
	return count
}

func (e *pathStreamEvidence) tailscaleReady(now time.Time) bool {
	for from := range e.rows {
		if e.tailscalePasses(from, 0, now) < pathStreamReturns || e.tailscalePasses(from, paths.PathProbePayload(paths.PathTailscale), now) < 2 {
			return false
		}
	}
	return true
}

func (e *pathStreamEvidence) installedMisses(from int, endpoint string) int {
	count := 0
	for k := len(e.rows[from]) - 1; k >= 0; k-- {
		row := e.rows[from][k]
		if row.GetEndpoint().GetAddress() != endpoint || row.GetPayloadSize() != 0 {
			continue
		}
		if row.GetOutcome() == paths.ProbePassed {
			break
		}
		count++
	}
	return count
}

func (e *pathStreamEvidence) summary(from int, installed string, now time.Time) string {
	retry := "unrequested"
	for _, endpoint := range e.probes[from].GetEndpoints() {
		if endpoint.GetAddress() == installed && endpoint.InstalledRetryUntilUnix != nil {
			switch until := endpoint.GetInstalledRetryUntilUnix(); {
			case until == 0:
				retry = "paused"
			case until <= now.Unix():
				retry = "expired"
			default:
				retry = "active"
			}
			break
		}
	}
	return fmt.Sprintf("inner echo missed in %d reports in a row, installed path probe missed %d in a row, Tailscale passes the far end confirmed: %d ordinary, %d padded, installed path retries %s",
		e.echoMisses[from], e.installedMisses(from, installed),
		e.tailscalePasses(from, 0, now), e.tailscalePasses(from, paths.PathProbePayload(paths.PathTailscale), now), retry)
}

func TestPathStreamSessionStateNamesAMissingHandshake(t *testing.T) {
	// The counters of #1082's first failure: nine initiations sent and
	// received each way, nine responses sent, and none accepted.
	reports := [2]*agentv1.MeshReport{
		{Peers: []*agentv1.MeshHandshake{{SentBytes: 2160, ReceivedBytes: 1332}}},
		{Peers: []*agentv1.MeshHandshake{{LastHandshakeUnix: time.Date(2026, 12, 7, 0, 34, 49, 0, time.UTC).Unix(), SentBytes: 80156, ReceivedBytes: 77208}}},
	}
	want := "peer 1 has no WireGuard handshake (sent 2160 bytes, received 1332); peer 2 last WireGuard handshake at 00:34:49 (sent 80156 bytes, received 77208)"
	if got := pathStreamSessionState(reports); got != want {
		t.Fatalf("session state:\n got %s\nwant %s", got, want)
	}
	if got := pathStreamSessionState([2]*agentv1.MeshReport{}); got != "peer 1 reported 0 WireGuard peers; peer 2 reported 0 WireGuard peers" {
		t.Fatalf("session state without reports: %s", got)
	}
	if got := lastLines("=== RUN x\n\n--- FAIL: x\n    dial failed\nFAIL\n", 2); got != "    dial failed | FAIL" {
		t.Fatalf("last lines: %q", got)
	}
	if got := lastLines("\n", 3); got != "no output" {
		t.Fatalf("last lines of nothing: %q", got)
	}
}

func TestFreshSampleStateNamesWhatTheWaitSaw(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	// #1082: the TCP client never connected, so no sample could count.
	got := freshSampleState(tcpProgress{}, [2]time.Time{}, true, now)
	want := "TCP echoed 0 of 0 frames sent (needs 5, longest stall 0s), peer 1 reported no installed path pass with live TCP, " +
		"peer 2 reported no installed path pass with live TCP, Tailscale evidence ready"
	if got != want {
		t.Fatalf("no TCP:\n got %s\nwant %s", got, want)
	}
	got = freshSampleState(tcpProgress{Sent: 40, Received: 39, MaxStall: 1234567 * time.Microsecond},
		[2]time.Time{now.Add(-1500 * time.Millisecond), now.Add(-31 * time.Second)}, false, now)
	want = "TCP echoed 39 of 40 frames sent (needs 5, longest stall 1.235s), peer 1 reported its last installed path pass with live TCP 1.5s ago (needs under 3s), " +
		"peer 2 reported its last installed path pass with live TCP 31s ago (needs under 3s), Tailscale evidence not ready"
	if got != want {
		t.Fatalf("stale sample:\n got %s\nwant %s", got, want)
	}
}

func TestPathStreamEvidenceCountsCorroboratedPasses(t *testing.T) {
	now := time.Now()
	padded := paths.PathProbePayload(paths.PathTailscale)
	e := newPathStreamEvidence([]string{"a", "b"})
	nonce := 0
	pass := func(from int, size uint32, at time.Time, received bool) {
		nonce++
		key := []byte(fmt.Sprintf("nonce-%d", nonce))
		far := []string{"100.64.0.2:51820", "100.64.0.1:51820"}[from]
		e.observe(pathStreamEvent{At: at, Peer: from, Report: &agentv1.MeshReport{PathResults: []*agentv1.MeshPathProbeResult{{
			ServerId: e.ids[1-from], Endpoint: &agentv1.MeshPathProbeEndpoint{Kind: paths.PathTailscale, Address: far},
			Outcome: paths.ProbePassed, CheckedUnix: at.Unix(), Nonce: key, KeyId: key, PayloadSize: size, GrantId: "g",
		}}}})
		if received {
			e.observe(pathStreamEvent{At: at, Peer: 1 - from, Report: &agentv1.MeshReport{PathReceipts: []*agentv1.MeshPathReceipt{{
				ServerId: e.ids[from], KeyId: key, Nonce: key, Destination: far, Tailscale: true, PayloadSize: size,
			}}}})
		}
	}
	for from := range 2 {
		for _, at := range []time.Time{now.Add(-40 * time.Second), now.Add(-10 * time.Second)} {
			pass(from, 0, at, true)
			pass(from, padded, at, true)
		}
	}
	if !e.tailscaleReady(now) {
		t.Fatal("two corroborated ordinary and padded passes each way are not ready")
	}
	// A newest pass whose receipt hasn't arrived waits; an older one breaks the run.
	pass(0, 0, now, false)
	if got := e.tailscalePasses(0, 0, now); got != 2 {
		t.Fatalf("a pending newest pass gave %d passes, want 2", got)
	}
	if got := e.tailscalePasses(0, 0, now.Add(6*time.Second)); got != 0 {
		t.Fatalf("an unconfirmed pass after 6 s gave %d passes, want 0", got)
	}
	if e.tailscaleReady(now.Add(6 * time.Second)) {
		t.Fatal("ready with the newest ordinary pass never received")
	}
	// At this time the pass from 40 s ago is stale and the one from 10 s ago isn't.
	if got := e.tailscalePasses(1, padded, now.Add(paths.ProbeFreshness-20*time.Second)); got != 1 {
		t.Fatalf("a stale padded pass counted: %d passes, want 1", got)
	}
}

// pathStreamSessionLimit bounds the wait for the agents' first WireGuard
// session. WireGuard tries a handshake again 5 s plus up to 1/3 s after one
// goes unanswered. On the CI runner of #1082 a session that both ends'
// initiations crossed came up only after about 25 s; 40 s allows seven
// more rounds before the test says the tunnel never formed.
const pathStreamSessionLimit = 40 * time.Second

// pathStreamSessionState says, from each agent's last report, whether it
// has a WireGuard handshake with the other and what its kernel has sent and
// received. Without a handshake those bytes are handshake messages only:
// 148 for an initiation, 92 for a response, 64 for a cookie reply.
func pathStreamSessionState(reports [2]*agentv1.MeshReport) string {
	var rows []string
	for i, report := range reports {
		peers := report.GetPeers()
		switch {
		case len(peers) != 1:
			rows = append(rows, fmt.Sprintf("peer %d reported %d WireGuard peers", i+1, len(peers)))
		case peers[0].GetLastHandshakeUnix() == 0:
			rows = append(rows, fmt.Sprintf("peer %d has no WireGuard handshake (sent %d bytes, received %d)", i+1, peers[0].GetSentBytes(), peers[0].GetReceivedBytes()))
		default:
			rows = append(rows, fmt.Sprintf("peer %d last WireGuard handshake at %s (sent %d bytes, received %d)", i+1,
				time.Unix(peers[0].GetLastHandshakeUnix(), 0).UTC().Format(time.TimeOnly), peers[0].GetSentBytes(), peers[0].GetReceivedBytes()))
		}
	}
	return strings.Join(rows, "; ")
}

// pathStreamSampleFrames is how many TCP frames must have come back before an
// installed-path pass counts as a sample taken with live TCP.
const pathStreamSampleFrames = 5

// freshSampleState says what the wait for fresh installed-path samples with
// live TCP last saw of each thing it waits for: TCP frames echoed, each
// peer's latest installed-path pass with live TCP, and the Tailscale
// evidence fallback needs (#1082).
func freshSampleState(tcp tcpProgress, sampled [2]time.Time, tailscaleReady bool, now time.Time) string {
	rows := []string{fmt.Sprintf("TCP echoed %d of %d frames sent (needs %d, longest stall %s)",
		tcp.Received, tcp.Sent, pathStreamSampleFrames, tcp.MaxStall.Round(time.Millisecond))}
	for i, at := range sampled {
		if at.IsZero() {
			rows = append(rows, fmt.Sprintf("peer %d reported no installed path pass with live TCP", i+1))
			continue
		}
		rows = append(rows, fmt.Sprintf("peer %d reported its last installed path pass with live TCP %s ago (needs under 3s)", i+1, now.Sub(at).Round(time.Millisecond)))
	}
	ready := "not ready"
	if tailscaleReady {
		ready = "ready"
	}
	return strings.Join(append(rows, "Tailscale evidence "+ready), ", ")
}

// lastLines returns up to n of the last non-empty lines of out, joined by " | ".
func lastLines(out string, n int) string {
	lines := strings.FieldsFunc(out, func(r rune) bool { return r == '\n' })
	lines = slices.DeleteFunc(lines, func(line string) bool { return strings.TrimSpace(line) == "" })
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if len(lines) == 0 {
		return "no output"
	}
	return strings.Join(lines, " | ")
}

func verifyProductionHandoff(ctx context.Context, t *testing.T, ns, ids []string, db *store.DB, rev *revision.Engine, control *controlmesh.Manager, rollback bool) {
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
	scope := placePathStreamWorkloads(ctx, t, db, ids)
	events := make(chan pathStreamEvent, 32)
	roles := []string{"client", "server"}
	var engines [2]*dockertest.Engine
	var lastReports [2]*agentv1.MeshReport
	var workloads [2]pathStreamWorkload
	diagnostics := func() { logPathStreamState(ctx, t, ns, lastReports, workloads) }
	evidence := newPathStreamEvidence(ids)
	recordReport := func(event pathStreamEvent) {
		evidence.observe(event)
		if event.Report != nil {
			lastReports[event.Peer] = event.Report
		}
	}
	// waitState, once set, adds the fallback evidence to a phase's timeout.
	var waitState func() string
	for i, name := range ns {
		meshTrialCommand(ctx, t, name, "sysctl", "-w", "net.ipv4.ip_forward=1")
		meshTrialCommand(ctx, t, name, "iptables", "-N", "DOCKER-USER")
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		engine := dockertest.New(t)
		engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
		engines[i] = engine
		cmd := pathNamespaceHelper(ctx, t, name, exe, pathNamespaceCase{
			StreamSocket: engine.Socket, Self: t.TempDir(), Key: key, AgentCgroup: pathFixtureCgroup(t, "dockwell-path-agent-"),
		})
		cleanup = append(cleanup, startPathNamespaceStream(ctx, t, cmd, i, ids[i], control, events))
	}
	// The TCP helpers run until the test ends, so any exit is a failure the
	// phase in progress names, instead of a later phase timing out on
	// frames a dead client never sends.
	var tcpExited chan string
	tcpFailed := func(phase, exit string) {
		t.Helper()
		diagnostics()
		t.Fatalf("during %s, %s", phase, exit)
	}
	wait := func(phase string, limit time.Duration, reached func(pathStreamEvent) bool) {
		t.Helper()
		timer := time.NewTimer(limit)
		defer timer.Stop()
		for {
			select {
			case exit := <-tcpExited:
				tcpFailed(phase, exit)
			case event := <-events:
				recordReport(event)
				if event.Error != "" || event.Report.GetUnavailable() != "" {
					diagnostics()
					t.Fatalf("peer %d during %s: %s%s", event.Peer+1, phase, event.Error, event.Report.GetUnavailable())
				}
				if reached(event) {
					return
				}
			case <-timer.C:
				diagnostics()
				detail := ""
				if waitState != nil {
					detail = ": " + waitState()
				}
				t.Fatalf("production mesh did not reach %s within %s%s", phase, limit, detail)
			case <-ctx.Done():
				diagnostics()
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
	approvePathStreamMembers(ctx, t, rev, control)
	var installed [2]*agentv1.MeshDesired
	wait("initial IPv4 installation", 20*time.Second, func(event pathStreamEvent) bool {
		if d := event.Applied; d.GetGeneration() == 2 && len(d.GetPeers()) == 1 && strings.HasPrefix(d.GetPeers()[0].GetEndpoint(), "198.51.100.") {
			installed[event.Peer] = d
		}
		return installed[0] != nil && installed[1] != nil
	})
	for i, name := range ns {
		workloads[i] = setupPathStreamWorkload(ctx, t, name, i, netip.MustParsePrefix(installed[i].GetContainerBlock()), scope, engines[i])
	}
	var bridgeReady [2]bool
	wait("same-environment bridge policies", 15*time.Second, func(event pathStreamEvent) bool {
		for _, peer := range event.Applied.GetPeers() {
			if slices.ContainsFunc(peer.GetNetworks(), func(network *agentv1.MeshNetwork) bool {
				return network.GetScope() == scope && network.GetSubnet() == workloads[1-event.Peer].subnet.String()
			}) {
				bridgeReady[event.Peer] = true
			}
		}
		return bridgeReady[0] && bridgeReady[1]
	})
	for i, name := range ns {
		local, remote := workloads[i], workloads[1-i]
		rules := meshTrialCommand(ctx, t, name, "nft", "-nn", "list", "chain", "inet", "dockwell_mesh", "forward")
		for _, direction := range [][4]string{
			{local.bridge, paths.Interface, local.subnet.String(), remote.subnet.String()},
			{paths.Interface, local.bridge, remote.subnet.String(), local.subnet.String()},
		} {
			tuple := fmt.Sprintf("iifname %q oifname %q ip saddr %s ip daddr", direction[0], direction[1], direction[2])
			if !slices.ContainsFunc(strings.Split(string(rules), "\n"), func(rule string) bool {
				return strings.Contains(rule, tuple) && strings.Contains(rule, direction[3]) && strings.HasSuffix(strings.TrimSpace(rule), "accept")
			}) {
				diagnostics()
				t.Fatalf("peer %d did not install forwarding for %s to %s", i+1, direction[2], direction[3])
			}
		}
	}
	// Open TCP only over a WireGuard session both agents report. Nothing
	// else opens the tunnel: the agents' inner echoes start its handshake,
	// and when both ends send an initiation before either has read the
	// other's, WireGuard accepts neither answer and tries again about 5 s
	// later. Each round can cross again (#1082).
	var session [2]time.Time
	bridged := time.Now()
	waitState = func() string { return pathStreamSessionState(lastReports) }
	wait("a WireGuard handshake reported by both agents", pathStreamSessionLimit, func(event pathStreamEvent) bool {
		if peers := event.Report.GetPeers(); len(peers) == 1 && peers[0].GetLastHandshakeUnix() != 0 && session[event.Peer].IsZero() {
			session[event.Peer] = event.At
		}
		return !session[0].IsZero() && !session[1].IsZero()
	})
	waitState = nil
	t.Logf("WireGuard session: peer 1 reported a handshake %s and peer 2 %s after the bridge policies",
		session[0].Sub(bridged).Round(time.Millisecond), session[1].Sub(bridged).Round(time.Millisecond))
	dir := t.TempDir()
	address := workloads[1].address.String()
	tcpExited = make(chan string, len(roles))
	for i, role := range roles {
		cmd := pathNamespaceHelper(ctx, t, workloads[i].namespace, exe, pathNamespaceCase{
			TCP: role, Self: dir, Peer: address, AgentCgroup: pathFixtureCgroup(t, "dockwell-path-workload-"),
		})
		// One writer for both streams gives exec one copying goroutine, which
		// Wait joins before the output is read.
		var output strings.Builder
		writer := io.MultiWriter(os.Stdout, &output)
		cmd.Stdout, cmd.Stderr = writer, writer
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			err := cmd.Wait()
			if ctx.Err() != nil {
				return
			}
			tcpExited <- fmt.Sprintf("the TCP %s in %s exited (%v): %s", role, workloads[i].namespace, err, lastLines(output.String(), 3))
		}()
		cleanup = append(cleanup, func() { <-exited })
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
	// Note each end's next ordinary successful installed-path probe once TCP
	// is running, so the break comes just after the second agent's report.
	var sampled [2]time.Time
	sample := func(event pathStreamEvent) {
		if event.Report.GetGeneration() == 2 && progress().Received >= pathStreamSampleFrames && slices.ContainsFunc(event.Report.GetPathResults(), func(row *agentv1.MeshPathProbeResult) bool {
			return row.GetPayloadSize() == 0 && row.GetEndpoint().GetAddress() == installed[event.Peer].GetPeers()[0].GetEndpoint() &&
				row.GetOutcome() == paths.ProbePassed && event.At.Sub(time.Unix(row.GetCheckedUnix(), 0)) < 3*time.Second
		}) {
			sampled[event.Peer] = event.At
		}
	}
	waitState = func() string {
		now := time.Now()
		var peers []string
		for i := range ids {
			peers = append(peers, fmt.Sprintf("peer %d %s", i+1, evidence.summary(i, installed[i].GetPeers()[0].GetEndpoint(), now)))
		}
		return strings.Join(peers, "; ")
	}
	// Fallback tries the Tailscale candidate only with fresh corroborated
	// ordinary and padded passes in both directions. Ordinary probes repeat
	// every 30 s, so a break before the second round leaves fallback waiting
	// on evidence instead of testing the handoff.
	var corroborated time.Time
	wait("corroborated Tailscale passes in both directions", 50*time.Second, func(event pathStreamEvent) bool {
		sample(event)
		if evidence.tailscaleReady(event.At) {
			corroborated = event.At
		}
		return !corroborated.IsZero()
	})
	evidenceState := waitState
	waitState = func() string {
		now := time.Now()
		return freshSampleState(progress(), sampled, evidence.tailscaleReady(now), now) + "; " + evidenceState()
	}
	wait("fresh installed path samples with live TCP", 45*time.Second, func(event pathStreamEvent) bool {
		sample(event)
		return !sampled[0].IsZero() && !sampled[1].IsZero() && time.Since(sampled[0]) < 3*time.Second && time.Since(sampled[1]) < 3*time.Second &&
			evidence.tailscaleReady(time.Now())
	})
	waitState = evidenceState
	broken := time.Now()
	blockMeshWAN(ctx, t, ns...)
	t.Logf("production fallback +0s: WAN drop after samples %s and %s ago", broken.Sub(sampled[0]).Round(time.Millisecond), broken.Sub(sampled[1]).Round(time.Millisecond))
	t.Logf("production fallback +0s: both Tailscale directions first had corroborated ordinary and padded passes %s before the break", broken.Sub(corroborated).Round(time.Millisecond))
	var proofs [2]pathStreamEvent
	var arrivals, thirdMiss [2]bool
	var applied [2]*agentv1.MeshDesired
	var prepare, activation, preparedReports, passReports [2]string
	var prepareReceived, activationReceived [2]time.Time
	var prepared [2]*agentv1.MeshDesired
	var chosen string
	var commitSent bool
	// Log each end's fallback evidence when it changes, so a fallback that
	// never starts says which gate held it.
	var logged [2]string
	wait("committed Tailscale policy on both agents", 24*time.Second, func(event pathStreamEvent) bool {
		i := event.Peer
		endpoint := installed[i].GetPeers()[0].GetEndpoint()
		if !event.Accepted.IsZero() && !thirdMiss[i] && evidence.installedMisses(i, endpoint) >= 3 {
			thirdMiss[i] = true
			t.Logf("production fallback +%s: controller received the third consecutive outer miss from peer %d", event.Accepted.Sub(broken).Round(time.Millisecond), i+1)
		}
		for peer := range ids {
			if line := evidence.summary(peer, installed[peer].GetPeers()[0].GetEndpoint(), event.At); line != logged[peer] {
				logged[peer] = line
				t.Logf("production fallback +%s: peer %d %s", event.At.Sub(broken).Round(time.Millisecond), peer+1, line)
			}
		}
		if lease := event.Sent.GetPathLease(); lease.GetId() != "" && !lease.GetTrialStart() && chosen != lease.GetId() {
			chosen = lease.GetId()
			if rows := lease.GetTrialPeers(); len(rows) != 0 {
				t.Logf("production fallback +%s: controller chose %s and sent prepare to peer %d", event.At.Sub(broken).Round(time.Millisecond), rows[0].GetEndpoint(), i+1)
			}
		}
		if event.Sent.GetGeneration() == 3 && !commitSent {
			commitSent = true
			t.Logf("production fallback +%s: controller sent the committed policy", event.At.Sub(broken).Round(time.Millisecond))
		}
		if lease := event.Arrived.GetPathLease(); event.Arrived.GetGeneration() == 2 && lease.GetId() != "" {
			if lease.GetTrialStart() && activation[i] != lease.GetId() {
				activation[i] = lease.GetId()
				activationReceived[i] = event.At
				t.Logf("production fallback +%s: peer %d received trial activation", event.At.Sub(broken).Round(time.Millisecond), i+1)
			} else if !lease.GetTrialStart() && prepare[i] != lease.GetId() {
				prepare[i] = lease.GetId()
				prepareReceived[i] = event.At
				t.Logf("production fallback +%s: peer %d received prepare", event.At.Sub(broken).Round(time.Millisecond), i+1)
			}
		}
		if lease := event.Applied.GetPathLease(); lease.GetId() != "" && lease.GetId() != prepared[i].GetPathLease().GetId() {
			prepared[i] = event.Applied
			t.Logf("production fallback +%s: peer %d installed prepare in %s after %s waiting to apply", event.At.Sub(broken).Round(time.Millisecond), i+1,
				event.At.Sub(event.Started).Round(time.Millisecond), event.Started.Sub(prepareReceived[i]).Round(time.Millisecond))
		}
		if event.Proof != "" && event.Proof != proofs[i].Proof {
			proofs[i] = event
			t.Logf("production fallback +%s: peer %d finished live activation and restored its settled path in %s after %s waiting to apply",
				event.At.Sub(broken).Round(time.Millisecond), i+1, event.At.Sub(event.Started).Round(time.Millisecond),
				event.Started.Sub(activationReceived[i]).Round(time.Millisecond))
		}
		if r := event.Report; r != nil {
			if leaseID := prepared[i].GetPathLease().GetId(); leaseID != "" && preparedReports[i] != leaseID && slices.Equal(r.GetApplied(), paths.PolicyDigest(prepared[i])) {
				preparedReports[i] = leaseID
				t.Logf("production fallback +%s: controller received peer %d's prepared digest", event.Accepted.Sub(broken).Round(time.Millisecond), i+1)
			}
			if leaseID := r.GetTrialPassedLease(); leaseID != "" && passReports[i] != leaseID {
				passReports[i] = leaseID
				t.Logf("production fallback +%s: controller received peer %d's live proof (%s after restoration)",
					event.Accepted.Sub(broken).Round(time.Millisecond), i+1, event.Accepted.Sub(proofs[i].At).Round(time.Millisecond))
			}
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
		if event.Applied.GetGeneration() == 3 && applied[i] == nil {
			if !strings.HasPrefix(event.Applied.GetPeers()[0].GetEndpoint(), "100.64.0.") {
				t.Fatalf("peer %d installed the wrong fallback: %v", i+1, event.Applied)
			}
			applied[i] = event.Applied
			t.Logf("production fallback +%s: peer %d installed the committed policy", event.At.Sub(broken).Round(time.Millisecond), i+1)
		}
		return applied[0] != nil && applied[1] != nil
	})
	waitForTCP := func(phase string, limit, maxStall time.Duration) {
		t.Helper()
		sent := progress().Sent
		for deadline := time.Now().Add(limit); time.Now().Before(deadline); {
			if row := progress(); row.Received > sent {
				if row.MaxStall >= maxStall {
					diagnostics()
					t.Fatalf("the original TCP connection stalled %s (limit %s)", row.MaxStall, maxStall)
				}
				t.Logf("%s echoed frame %d, longest stall %s", phase, row.Received, row.MaxStall)
				return
			}
			select {
			case exit := <-tcpExited:
				tcpFailed(phase, exit)
			case event := <-events:
				recordReport(event)
			case <-time.After(30 * time.Millisecond):
			}
		}
		diagnostics()
		t.Fatalf("%s: the original TCP connection never echoed a new frame", phase)
	}
	waitForTCP("production TCP cutover", 35*time.Second, 35*time.Second)
	if rollback {
		waitState = nil
		verifyProductionRollback(ctx, t, ns, rev, control, installed, applied, wait)
		waitForTCP("production TCP after rollback", 55*time.Second, 120*time.Second)
	}
}

func verifyProductionRollback(ctx context.Context, t *testing.T, ns []string, rev *revision.Engine, control *controlmesh.Manager,
	ipv4, tailscale [2]*agentv1.MeshDesired, wait func(string, time.Duration, func(pathStreamEvent) bool),
) {
	t.Helper()
	for _, name := range ns {
		pathNamespaceNFT(ctx, t, name, "flush chain inet upstream inbound")
	}
	t.Log("production rollback: public UDP reopened for discovery and review")
	var choice *v1.ServerMeshPathSwitch
	wait("reviewable IPv4 recovery", 75*time.Second, func(event pathStreamEvent) bool {
		if event.Report.GetGeneration() != tailscale[0].GetGeneration() {
			return false
		}
		status, err := control.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, server := range status.GetServers() {
			for _, peer := range server.GetPeers() {
				if peer.GetPath() == paths.PathTailscale && peer.GetPathSwitch().GetKind() == paths.PathIPv4 {
					choice = peer.GetPathSwitch()
					return true
				}
			}
		}
		return false
	})
	by := revision.By{Actor: "user:mesh-review", Via: revision.ViaPanel}
	plan, err := control.Plan(ctx, &v1.PlanServerMeshRequest{PathSwitch: choice}, by)
	if err != nil || !rev.TouchesAccess(plan) {
		t.Fatalf("preferred IPv4 recovery lacked a public passkey review: %v, %v", plan, err)
	}
	// Keep traffic on the retained Tailscale ingress from roaming the peer
	// back during the reviewed move. Leave path discovery and its receipts
	// open so the controller can still confirm the rollback target.
	for _, name := range ns {
		pathNamespaceNFT(ctx, t, name, `table inet reviewed_path_fixture {
	chain inbound { type filter hook prerouting priority -150; policy accept;
		iifname "tailscale0" udp dport 51820 @th,64,32 != 0x44575032 drop
	}
}
`)
	}
	reviewedAt := time.Now()
	if err := rev.ApplyBy(ctx, plan.Change, by); err != nil {
		t.Fatal(err)
	}
	reviewed := tailscale[0].GetGeneration() + 1
	t.Logf("production rollback: approved the reviewed IPv4 move at revision %d", reviewed)
	// The controller counts every pinned echo report on the reviewed path
	// from its first, so this does too, through the blackhole.
	echoes := pathStreamEchoCount{generation: reviewed, mtu: paths.PathMTUIPv4}
	for i := range echoes.endpoints {
		echoes.endpoints[i] = ipv4[i].GetPeers()[0].GetEndpoint()
	}
	var installed, healthy [2]bool
	// Block full-size packets only once each peer's latest pinned full-size
	// echo passed, so the controller's count of misses starts at zero. When
	// one agent installs the move later than the other, as one finishing a
	// sample first does, either can report a real full-size miss in between,
	// which the controller counts.
	// Allow two kernel handshake retries and three stream samples. Each
	// sample can hold both echoes for up to one timeout before sending them,
	// then wait another timeout for their replies.
	const handshakeRetry = 5 * time.Second // WireGuard REKEY_TIMEOUT
	const fullSizePassLimit = 2*handshakeRetry + 3*(paths.PathEchoInterval+2*echoTimeout)
	wait("a full-size pass as each peer's latest pinned echo on the reviewed IPv4 path", fullSizePassLimit, func(event pathStreamEvent) bool {
		i := event.Peer
		if event.Sent.GetGeneration() > reviewed && len(event.Sent.GetPeers()) == 1 && event.Sent.GetPeers()[0].GetEndpoint() == tailscale[i].GetPeers()[0].GetEndpoint() {
			t.Fatalf("controller restored Tailscale before the full-size blackhole (counted misses: peer 1 full=%d, liveness=%d; peer 2 full=%d, liveness=%d)",
				echoes.full[0].count, echoes.liveness[0].count, echoes.full[1].count, echoes.liveness[1].count)
		}
		destination := ipv4[i].GetPeers()[0].GetEndpoint()
		if d := event.Applied; d.GetGeneration() == reviewed && !installed[i] {
			if d.GetPathLease().GetId() != "" || len(d.GetPeers()) != 1 ||
				d.GetPeers()[0].GetEndpoint() != destination || !d.GetPeers()[0].GetPinEndpoint() {
				t.Fatalf("peer %d installed an unexpected reviewed policy: %v", i+1, d)
			}
			installed[i] = true
			t.Logf("production rollback: peer %d installed reviewed IPv4 in %s", i+1, event.At.Sub(reviewedAt).Round(time.Millisecond))
		}
		if row := echoes.observe(event); row != nil {
			switch {
			case row.GetFullProbePassed() && !healthy[i]:
				healthy[i] = true
				t.Logf("production rollback: peer %d reported a full-size IPv4 pass", i+1)
			case !row.GetFullProbePassed():
				t.Logf("production rollback: peer %d reported a full-size IPv4 miss before the blackhole (small echo passed=%t, misses the controller can count=%d)",
					i+1, row.GetProbePassed(), echoes.full[i].count)
			}
		}
		return installed[0] && installed[1] && echoes.latestFull[0] && echoes.latestFull[1]
	})

	blackhole := time.Now()
	for _, name := range ns {
		// Keep discovery, the WireGuard handshake and small IPv4 echoes working.
		pathNamespaceNFT(ctx, t, name, `add rule inet upstream inbound iifname "wan0" udp dport 51820 ip length > 1360 @th,64,32 != 0x44575032 drop`)
	}
	t.Log("production rollback: blocking full-size public WireGuard packets")

	const rollbackLimit = 20 * time.Second
	var firstMiss time.Time
	var sent, arrived [2]time.Time
	installed = [2]bool{}
	checkRestore := func(i int, d *agentv1.MeshDesired) {
		t.Helper()
		if d.GetGeneration() != reviewed+1 || d.GetPathLease() != nil || len(d.GetPeers()) != 1 ||
			d.GetPeers()[0].GetEndpoint() != tailscale[i].GetPeers()[0].GetEndpoint() {
			t.Fatalf("peer %d got an unexpected restored policy: %v", i+1, d)
		}
	}
	recordInstall := func(event pathStreamEvent) {
		i := event.Peer
		if event.Applied.GetGeneration() == reviewed+1 && !installed[i] {
			checkRestore(i, event.Applied)
			installed[i] = true
			t.Logf("production rollback +%s: peer %d installed the restored policy", event.At.Sub(blackhole).Round(time.Millisecond), i+1)
		}
	}
	observe := func(event pathStreamEvent) bool {
		recordInstall(event)
		i := event.Peer
		if row := echoes.observe(event); row != nil && !row.GetFullProbePassed() {
			if !event.Sampled.Before(blackhole) && (firstMiss.IsZero() || event.Sampled.Before(firstMiss)) {
				firstMiss = event.Sampled
			}
			t.Logf("production rollback +%s: peer %d full-size echo missed (small echo passed=%t, misses the controller can count=%d, report accepted after %s)",
				event.Sampled.Sub(blackhole).Round(time.Millisecond), i+1, row.GetProbePassed(), echoes.full[i].count, event.Accepted.Sub(event.Sampled).Round(time.Millisecond))
		}
		if event.Sent.GetGeneration() > reviewed && sent[i].IsZero() {
			checkRestore(i, event.Sent)
			sent[i] = event.At
			t.Logf("production rollback +%s: controller sent restored revision %d to peer %d",
				event.At.Sub(blackhole).Round(time.Millisecond), event.Sent.GetGeneration(), i+1)
		}
		if event.Arrived.GetGeneration() > reviewed && arrived[i].IsZero() {
			checkRestore(i, event.Arrived)
			arrived[i] = event.At
			t.Logf("production rollback +%s: peer %d received the restored policy", event.At.Sub(blackhole).Round(time.Millisecond), i+1)
		}
		return !arrived[0].IsZero() && !arrived[1].IsZero()
	}
	wait("the first full-size IPv4 miss", 12*time.Second, func(event pathStreamEvent) bool {
		observe(event)
		return !firstMiss.IsZero()
	})
	wait("rollback delivery to both agents within 20s of the first miss", time.Until(firstMiss.Add(rollbackLimit)), observe)
	for i, at := range arrived {
		elapsed := at.Sub(firstMiss)
		if elapsed < 0 || elapsed >= rollbackLimit {
			t.Fatalf("the full-size rollback reached peer %d %s after the first miss (limit %s)", i+1, elapsed, rollbackLimit)
		}
		t.Logf("production rollback: peer %d received the restore %s after the first full-size miss", i+1, elapsed.Round(time.Millisecond))
	}
	firstSend := sent[0]
	if sent[1].Before(firstSend) {
		firstSend = sent[1]
	}
	reachedBeforeSend := func(streak pathStreamMisses) bool {
		return !streak.third.IsZero() && !streak.third.After(firstSend)
	}
	if !slices.ContainsFunc(echoes.full[:], reachedBeforeSend) {
		t.Fatal("rollback was sent before either peer reported three consecutive full-size misses")
	}
	if slices.ContainsFunc(echoes.liveness[:], reachedBeforeSend) {
		t.Fatal("three liveness misses could have triggered the restore during a full-size-only blackhole")
	}
	for _, name := range ns {
		pathNamespaceNFT(ctx, t, name, "delete table inet reviewed_path_fixture")
	}
	var restored [2]bool
	wait("full-size echoes over the restored Tailscale path", 15*time.Second, func(event pathStreamEvent) bool {
		recordInstall(event)
		i := event.Peer
		if row := pathStreamPinnedEcho(event.Report, reviewed+1, tailscale[i].GetPeers()[0].GetEndpoint(), paths.TailscaleMTU); row.GetFullProbePassed() {
			restored[i] = true
		}
		return installed[0] && installed[1] && restored[0] && restored[1]
	})
	status, err := control.Status(ctx)
	if err != nil || len(status.GetServers()) != 2 || slices.ContainsFunc(status.GetServers(), func(server *v1.ServerMesh) bool {
		peers := server.GetPeers()
		return len(peers) != 1 || peers[0].GetPath() != paths.PathTailscale || peers[0].GetSwitchState() != "restored"
	}) {
		t.Fatalf("controller did not record the Tailscale restore: %v, %v", status, err)
	}
	t.Log("production rollback: both agents reported full-size passes over the restored Tailscale path")
}

func pathStreamPinnedEcho(report *agentv1.MeshReport, generation uint64, endpoint string, mtu uint32) *agentv1.MeshHandshake {
	if !report.GetRunning() || report.GetGeneration() != generation || len(report.GetPeers()) != 1 {
		return nil
	}
	row := report.GetPeers()[0]
	if row.GetProbeGeneration() != generation || row.GetProbeEndpoint() != endpoint || row.GetProbeMtu() != mtu {
		return nil
	}
	return row
}

// pathStreamEchoSpacing is the controller's pathEchoSpacing: after a peer's
// first miss in a row, the next counts only 3 s or more after the last one
// counted.
const pathStreamEchoSpacing = 3 * time.Second

// pathStreamEchoCount follows the controller's count of each peer's misses
// in a row on a pinned path, liveness and full-size, as observeEchoes
// counts them: every report whose pinned row measured the path, from the
// first, whenever it was sampled.
type pathStreamEchoCount struct {
	generation     uint64
	endpoints      [2]string
	mtu            uint32
	full, liveness [2]pathStreamMisses
	latestFull     [2]bool // the peer's latest pinned full-size echo passed
}

// observe counts the event's report and returns its pinned row, or nil.
func (c *pathStreamEchoCount) observe(event pathStreamEvent) *agentv1.MeshHandshake {
	i := event.Peer
	row := pathStreamPinnedEcho(event.Report, c.generation, c.endpoints[i], c.mtu)
	if row == nil {
		return nil
	}
	if row.GetProbePassed() || row.GetFullProbePassed() {
		c.liveness[i].reset()
	} else {
		c.liveness[i].add(event.Received, event.Accepted)
	}
	if row.GetFullProbePassed() {
		c.full[i].reset()
	} else {
		c.full[i].add(event.Received, event.Accepted)
	}
	c.latestFull[i] = row.GetFullProbePassed()
	return row
}

// pathStreamMisses counts misses in a row as the controller can have. The
// controller reads its clock as it takes a report, between the test handing
// the report over (received) and the call returning (accepted), so each
// miss counts at the earliest time in that window that keeps the spacing.
// third is the earliest the count can have reached three, which a later
// pass doesn't clear.
type pathStreamMisses struct {
	count       int
	last, third time.Time
}

func (m *pathStreamMisses) reset() {
	m.count = 0
	m.last = time.Time{}
}

func (m *pathStreamMisses) add(received, accepted time.Time) {
	if m.count >= 3 {
		return
	}
	at := received
	if m.count > 0 {
		next := m.last.Add(pathStreamEchoSpacing)
		if accepted.Before(next) {
			return
		}
		at = maxTime(received, next)
	}
	m.count++
	m.last = at
	if m.count == 3 && m.third.IsZero() {
		m.third = at
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func TestPathStreamEchoCountFollowsTheController(t *testing.T) {
	blackhole := time.Unix(1_765_160_565, 0)
	c := pathStreamEchoCount{generation: 4, mtu: paths.PathMTUIPv4, endpoints: [2]string{"198.51.100.2:51820", "198.51.100.1:51820"}}
	echo := func(peer int, after time.Duration, small, full bool) pathStreamEvent {
		received := blackhole.Add(after)
		return pathStreamEvent{
			Peer: peer, Sampled: received.Add(-time.Millisecond), Received: received, Accepted: received.Add(time.Millisecond),
			Report: &agentv1.MeshReport{Running: true, Generation: 4, Peers: []*agentv1.MeshHandshake{{
				ProbeGeneration: 4, ProbeEndpoint: c.endpoints[peer], ProbeMtu: paths.PathMTUIPv4, ProbePassed: small, FullProbePassed: full,
			}}},
		}
	}

	// Main's failing run: a pass, a full-size miss before the blackhole
	// while the other end was still settling the move, then misses about
	// every second. The controller counts the early miss, so the miss at
	// +6.85 s is its third, and it restored 0.34 s later.
	c.observe(echo(0, -2574*time.Millisecond, true, true))
	if !c.latestFull[0] {
		t.Fatal("a full-size pass is not the latest")
	}
	c.observe(echo(0, -1500*time.Millisecond, true, false))
	if c.latestFull[0] || c.full[0].count != 1 {
		t.Fatalf("a full-size miss before the blackhole: latest passed %t, count %d", c.latestFull[0], c.full[0].count)
	}
	for _, after := range []time.Duration{1469, 2470, 3375, 4470, 6849} {
		c.observe(echo(0, after*time.Millisecond, true, false))
	}
	if want := blackhole.Add(6849 * time.Millisecond); c.full[0].count != 3 || !c.full[0].third.Equal(want) {
		t.Fatalf("full-size misses %d, third at %s, want 3 at %s", c.full[0].count, c.full[0].third, want)
	}
	if c.liveness[0].count != 0 {
		t.Fatalf("small echoes passed, but %d liveness misses counted", c.liveness[0].count)
	}

	// The controller's clock falls between handing a report over and the
	// call returning, so a miss 3 s after the last counted one, by that
	// window, can count.
	c.observe(echo(1, 0, false, false))
	c.observe(echo(1, 2999*time.Millisecond+500*time.Microsecond, false, false))
	if c.full[1].count != 2 || c.liveness[1].count != 2 {
		t.Fatalf("a miss whose window reaches 3 s: full %d, liveness %d", c.full[1].count, c.liveness[1].count)
	}
	// One that comes too soon even at the end of its window doesn't.
	c.observe(echo(1, 5990*time.Millisecond, false, false))
	if c.full[1].count != 2 {
		t.Fatalf("a miss 2.99 s after the last counted one counted: %d", c.full[1].count)
	}
	// A small pass ends the liveness streak; only a full-size pass ends the other.
	c.observe(echo(1, 5995*time.Millisecond, true, false))
	if c.liveness[1].count != 0 || c.full[1].count != 2 {
		t.Fatalf("after a small pass: liveness %d, full %d", c.liveness[1].count, c.full[1].count)
	}
	// Rows of another revision or endpoint aren't the pinned path.
	other := echo(1, 9*time.Second, false, false)
	other.Report.Peers[0].ProbeEndpoint = "100.64.0.1:51820"
	if c.observe(other) != nil || c.full[1].count != 2 {
		t.Fatalf("a row on another endpoint counted: %d", c.full[1].count)
	}
}
