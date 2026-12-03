// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/control/fleet"
	controlmesh "github.com/dockwell/dockwell/internal/control/mesh"
	paths "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type pathNamespaceCase struct {
	Self, Peer    string
	Previous      *agentv1.MeshDesired
	Config        *agentv1.MeshPathProbeConfig
	ProbeRound    *agentv1.MeshPathProbeConfig
	Desired       *agentv1.MeshDesired
	Key           wgtypes.Key
	RelayAgent    bool
	TCP           string
	Status        bool
	EchoPort      uint16
	FailApply     *agentv1.MeshDesired
	Expire        bool
	TrialCrash    string
	TransitCheck  bool
	Inspect       string
	InspectPeers  bool
	LateCandidate string
	StreamSocket  string
	AgentCgroup   string
}

type pathKernelHealth struct {
	Peers []*agentv1.MeshHandshake
	// CheckedAt is when the agent's echoes finished, taken in the namespace.
	CheckedAt time.Time
}

// policyArrivals records when the controller handed each peer a generation,
// before the test loop drains the channel.
type policyArrivals struct {
	mu sync.Mutex
	at [2]map[uint64]time.Time
}

func (p *policyArrivals) record(i int, generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at[i] == nil {
		p.at[i] = make(map[uint64]time.Time)
	}
	if _, ok := p.at[i][generation]; !ok {
		p.at[i][generation] = time.Now()
	}
}

func (p *policyArrivals) get(i int, generation uint64) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.at[i][generation]
}

func TestMeshPathNamespaceHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_PATH_NAMESPACE")
	if raw == "" {
		t.Skip("this helper runs inside a private network namespace")
	}
	var c pathNamespaceCase
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	if c.AgentCgroup != "" {
		if err := os.WriteFile(filepath.Join(nftCgroupRoot, c.AgentCgroup, "cgroup.procs"), []byte("0"), 0o600); err != nil {
			t.Fatalf("join the fixture's agent cgroup: %v", err)
		}
	}

	m := &Manager{Tools: &hosttool.Runner{}}
	if c.RelayAgent {
		runReviewedRelayAgent(t, m, c.Self)
		return
	}
	if c.StreamSocket != "" {
		runPathNamespaceStream(t, m, c)
		return
	}
	if c.TransitCheck {
		checkFirstTransitPrepare(t, m, c)
		return
	}
	if c.Inspect != "" {
		client, err := wgctrl.New()
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		device, err := client.Device(c.Inspect)
		if err != nil {
			t.Fatal(err)
		}
		if c.InspectPeers {
			fmt.Printf("%s listens on UDP %d with %d peers\n", device.Name, device.ListenPort, len(device.Peers))
			for _, peer := range device.Peers {
				fmt.Printf("peer %s endpoint=%v allowed_ips=%v handshake=%t rx_bytes=%d tx_bytes=%d\n",
					peer.PublicKey, peer.Endpoint, peer.AllowedIPs, !peer.LastHandshakeTime.IsZero(), peer.ReceiveBytes, peer.TransmitBytes)
			}
			return
		}
		var endpoints []string
		for _, peer := range device.Peers {
			if peer.Endpoint != nil {
				endpoints = append(endpoints, peer.Endpoint.String())
			}
		}
		if err := json.NewEncoder(os.Stdout).Encode(endpoints); err != nil {
			t.Fatal(err)
		}
		return
	}
	if c.Expire {
		m.Dir, m.desired, m.running, m.key = t.TempDir(), c.Desired, true, c.Key
		m.repair(t.Context())
		if !m.running || m.desired.GetPathLease() != nil {
			t.Fatalf("lease did not settle without Docker: %s", m.probeProblem)
		}
		return
	}
	if c.TCP != "" {
		runHandoffTCP(t, c)
		return
	}
	if c.LateCandidate != "" {
		sendLateTrialPacket(t, c.Desired, c.LateCandidate)
		return
	}
	if c.Status {
		rows, err := readKernel(c.Desired)
		if err != nil {
			t.Fatal(err)
		}
		probePeers(c.Desired, rows)
		health := pathKernelHealth{Peers: rows, CheckedAt: time.Now()}
		if err := json.NewEncoder(os.Stdout).Encode(health); err != nil {
			t.Fatal(err)
		}
		return
	}
	if c.Desired != nil {
		m.Dir = t.TempDir()
		load := func(ctx context.Context, desired *agentv1.MeshDesired) error {
			var rules strings.Builder
			rules.WriteString(firewall(desired, nil, true, ingressSockets{}, nil))
			if c.EchoPort != 0 {
				for _, p := range desired.GetPeers() {
					peer, local := p.GetAddress(), desired.GetAddress()
					for _, verb := range []string{"sport", "dport"} {
						fmt.Fprintf(&rules, "insert rule %s input iifname %q ip saddr %s ip daddr %s tcp %s %d accept\n",
							table, paths.Interface, peer, local, verb, c.EchoPort)
						fmt.Fprintf(&rules, "insert rule %s output oifname %q ip saddr %s ip daddr %s tcp %s %d accept\n",
							table, paths.Interface, local, peer, verb, c.EchoPort)
					}
				}
			}
			return m.runNft(ctx, rules.String(), false)
		}
		install := func(ctx context.Context, desired, previous *agentv1.MeshDesired) error {
			if err := load(ctx, desired); err != nil {
				return err
			}
			return configureKernelFrom(desired, previous, &c.Key)
		}
		if lease := c.Desired.GetPathLease(); lease.GetTrialStart() {
			prepared := proto.CloneOf(c.Desired)
			prepared.PathLease.TrialStart = false
			active := trialIngress(prepared)
			sources, ok := trialSources(prepared)
			if !ok {
				t.Fatal("fixture candidate does not have exclusive ingress")
			}
			if err := m.runNft(t.Context(), trialElements(sources, false, 2700*time.Millisecond), false); err != nil {
				t.Fatal(err)
			}
			if c.TrialCrash != "" {
				// Kill the helper after moving the existing production peer,
				// leaving its durable prepare checkpoint for Restore to use.
				if err := os.MkdirAll(c.TrialCrash, 0o700); err != nil {
					t.Fatal(err)
				}
				raw, err := proto.Marshal(prepared)
				if err != nil {
					t.Fatal(err)
				}
				if err := writeFile(filepath.Join(c.TrialCrash, "desired.pb"), raw); err != nil {
					t.Fatal(err)
				}
				if err := configureKernelFrom(active, prepared, &c.Key); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(c.TrialCrash, "moved"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				local, err := netip.ParsePrefix(active.GetAddress())
				if err != nil {
					t.Fatal(err)
				}
				peer, err := netip.ParsePrefix(active.GetPeers()[0].GetAddress())
				if err != nil {
					t.Fatal(err)
				}
				probeEchoes(local.Addr(), time.Now().Add(120*time.Millisecond), map[netip.Addr]int{peer.Addr(): 56}, func(netip.Addr) {})
				<-t.Context().Done()
				return
			}
			start := time.Now()
			pass, err := tryPath(prepared, lease, start.Add(2450*time.Millisecond), func() error {
				return m.runNft(t.Context(), closeTrialSources(sources), false)
			})
			if err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(start)
			if err := install(t.Context(), lease.GetSettled(), active); err != nil {
				t.Fatal(err)
			}
			if err := m.runNft(t.Context(), trialElements(sources, true, trialDropTime), false); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(os.Stdout).Encode(kernelTrialResult{pass, elapsed}); err != nil {
				t.Fatal(err)
			}
			return
		}
		if c.TrialCrash != "" {
			restoreTrialFixture(t, m, c)
			return
		}
		if c.FailApply == nil {
			if err := install(t.Context(), c.Desired, c.Previous); err != nil {
				t.Fatal(err)
			}
			return
		}
		m.desired, m.running = c.Desired, true
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		injected := errors.New("injected transport install failure")
		err := m.updateTransport(ctx, c.FailApply, func(local context.Context) error {
			if m.desired == c.Desired {
				return install(local, c.Desired, c.FailApply)
			}
			if err := install(local, c.FailApply, c.Desired); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(c.Self, "changed"), nil, 0o600); err != nil {
				return err
			}
			for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
				if _, err := os.Stat(filepath.Join(c.Self, "retry")); err == nil {
					return injected
				}
				time.Sleep(20 * time.Millisecond)
			}
			return errors.New("did not observe progress during the failed apply")
		})
		if !errors.Is(err, injected) || m.transportRetry != nil {
			t.Fatalf("transport restore: %v", err)
		}
		return
	}

	var mu sync.Mutex
	var receipts []*agentv1.MeshPathReceipt
	l := &pathListener{receipt: func(row *agentv1.MeshPathReceipt) {
		mu.Lock()
		receipts = append(receipts, row)
		mu.Unlock()
	}}
	l.install(c.Config)
	socket, err := listenPath(t.Context(), "udp4", paths.ProbePort, l)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	if err := m.runNft(t.Context(), pathRules([]string{"ipv4"}, pathLease), false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Self+".ready", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(c.Peer + ".ready"); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("the other namespace's responder did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	round := c.ProbeRound
	if round == nil {
		round = c.Config
	}
	results := probeRound(t.Context(), round, false)
	body, err := json.Marshal(results)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.Self+".results", body, 0o600); err != nil {
		t.Fatal(err)
	}
	// Keep answering until both processes finish their round.
	for until := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(c.Peer + ".results"); err == nil {
			mu.Lock()
			body, err := json.Marshal(receipts)
			mu.Unlock()
			if err == nil {
				err = os.WriteFile(c.Self+".receipts", body, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		if time.Now().After(until) {
			t.Fatal("the other namespace did not finish probing")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMeshChoosesTailnetWhenPublicUDPIsDropped(t *testing.T) {
	t.Run("tailnet", func(t *testing.T) { checkPathNamespaces(t, false, false, false, false) })
	t.Run("asymmetric_snat", func(t *testing.T) { checkPathNamespaces(t, true, false, false, false) })
}

func TestMeshHandoffKeepsTCPOnRealKernel(t *testing.T) {
	t.Run("production_streams", func(t *testing.T) { checkPathNamespaces(t, false, true, false, true) })
	t.Run("reviewed_recovery", func(t *testing.T) { checkPathNamespaces(t, false, true, false, false) })
}

func TestMeshFullSizeMissesRollBackOnRealKernel(t *testing.T) {
	checkPathNamespaces(t, false, true, true, false)
}

func checkPathNamespaces(t *testing.T, snat, handoff, blackhole, production bool) {
	t.Helper()

	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run with NET_ADMIN")
	}
	if os.Geteuid() != 0 {
		t.Skip("creating private network namespaces needs root and NET_ADMIN")
	}
	budget := 35 * time.Second
	if handoff {
		budget = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	defer cancel()
	a, b := fmt.Sprintf("dockwell-probe-a-%d-%t", os.Getpid(), snat), fmt.Sprintf("dockwell-probe-b-%d-%t", os.Getpid(), snat)
	for _, ns := range []string{a, b} {
		out, err := exec.CommandContext(ctx, "ip", "netns", "add", ns).CombinedOutput()
		if err != nil {
			t.Fatalf("create network namespace: %v: %s", err, out)
		}
		t.Cleanup(func() {
			if out, err := exec.Command("ip", "netns", "delete", ns).CombinedOutput(); err != nil {
				t.Errorf("remove network namespace: %v: %s", err, out)
			}
		})
	}
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
	}
	wan := []string{"198.51.100.1", "198.51.100.2"}
	tail := []string{"100.64.0.1", "100.64.0.2"}
	ip("link", "add", "wan0", "netns", a, "type", "veth", "peer", "name", "wan0", "netns", b)
	ip("link", "add", "tailscale0", "netns", a, "type", "veth", "peer", "name", "tailscale0", "netns", b)
	for i, ns := range []string{a, b} {
		ip("-n", ns, "link", "set", "lo", "up")
		ip("-n", ns, "addr", "add", wan[i]+"/24", "dev", "wan0")
		ip("-n", ns, "link", "set", "wan0", "up")
		ip("-n", ns, "addr", "add", tail[i]+"/10", "dev", "tailscale0")
		ip("-n", ns, "link", "set", "tailscale0", "mtu", "1280", "up")
	}
	egress := []string{"198.51.100.11", "198.51.100.12"}
	if snat {
		for i, ns := range []string{a, b} {
			ip("-n", ns, "addr", "add", egress[i]+"/24", "dev", "wan0")
			rules := fmt.Sprintf(`table ip isp {
				chain out {
					type nat hook postrouting priority srcnat; policy accept;
					ip saddr %s ip daddr %s udp dport 51820 snat to %s
				}
			}`, wan[i], wan[1-i], egress[i])
			pathNamespaceNFT(ctx, t, ns, rules)
		}
	} else if !handoff {
		blockMeshWAN(ctx, t, a, b)
	}

	ids := []string{"a", "b"}
	db, rev, control := startPathFixtureControl(ctx, t, ids, wan)
	if production {
		verifyProductionHandoff(ctx, t, []string{a, b}, ids, db, rev, control)
		return
	}
	grants := make([]chan *agentv1.MeshPathProbeConfig, 2)
	reports := make([]*agentv1.MeshReport, 2)
	policies := make([]chan *agentv1.MeshDesired, 2)
	arrivals := &policyArrivals{}
	var keys [2]wgtypes.Key
	publish := make([]func(*agentv1.MeshReport), 2)
	for i, id := range ids {
		grants[i] = make(chan *agentv1.MeshPathProbeConfig, 1)
		policies[i] = make(chan *agentv1.MeshDesired, 1)
		publish[i] = control.Connect(ctx, id, func(d *agentv1.MeshDesired) error {
			if d.GetListenPort() != 0 {
				arrivals.record(i, d.GetGeneration())
				select {
				case <-policies[i]:
				default:
				}
				policies[i] <- d
			}
			if cfg := d.GetPathProbes(); cfg != nil {
				select {
				case <-grants[i]:
				default:
				}
				grants[i] <- cfg
			}
			return nil
		})
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = key
		pub := key.PublicKey()
		reports[i] = &agentv1.MeshReport{
			PublicKey: pub[:], SupportsPathProbes: true, SupportsPathHandoff: handoff, SupportsPaddedPathProbes: handoff, TailscaleAddresses: []string{tail[i]},
		}
		publish[i](reports[i])
	}
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	if !snat && !handoff {
		legacy := &spec.FleetMesh{Overlay: paths.DefaultOverlay, ContainerPool: paths.DefaultPool}
		for i, id := range ids {
			legacy.Members = append(legacy.Members, &spec.FleetMeshMember{
				ServerId: id, Slot: uint32(i + 1),
				PublicKey: reports[i].GetPublicKey(), OuterAddress: wan[i], Endpoint: wan[i] + ":51820",
			})
		}
		var org string
		if err := db.View(ctx, func(tx *store.Tx) error {
			o, err := tx.Organization(ctx)
			org = o.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		draft, err := rev.Propose(ctx, revision.Proposal{
			Summary: "Old public private network draft", Actor: revision.SystemActor,
			Edits: []revision.Edit{{Ref: resource.Ref{Kind: fleetmesh.Kind, Scope: org, Name: fleetmesh.Name}, Spec: legacy}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := rev.Apply(ctx, draft.Change); !errors.Is(err, revision.ErrStale) {
			t.Fatalf("the old public draft was not refused: %v", err)
		}
	}
	allowed, err := control.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
	if err != nil {
		t.Fatal(err)
	}
	if err := rev.Apply(ctx, allowed.Change); err != nil {
		t.Fatal(err)
	}
	checking, err := control.Status(ctx)
	if err != nil || checking.GetServers()[0].GetState() != "checking_paths" || checking.GetServers()[0].GetAction() != nil {
		t.Fatalf("the approved members were not waiting for path tests: %v, %v", checking, err)
	}
	control.Wake()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ns := []string{a, b}
	activeGrants := make([]*agentv1.MeshPathProbeConfig, 2)
	for i := range ns {
		select {
		case activeGrants[i] = <-grants[i]:
		case <-ctx.Done():
			t.Fatal("the control plane did not issue path grants")
		}
	}
	probeAndReport(ctx, t, exe, ns, activeGrants, reports, publish, nil)
	status, err := control.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := status.GetServers()[0]
	peer := row.GetPeers()[0]
	kind := paths.PathTailscale
	switch {
	case snat:
		kind = paths.PathIPv4
		for _, source := range egress {
			if !slices.ContainsFunc(peer.GetTests(), func(test *v1.ServerMeshPathTest) bool {
				return test.GetKind() == kind && test.GetOutcome() == paths.ProbePassed && test.GetObservedSource() == source
			}) {
				t.Fatalf("the signed probe did not report the source after SNAT: %s: %v", source, peer)
			}
		}
	case handoff:
		kind = paths.PathIPv4
	default:
		for _, from := range ids {
			if !slices.ContainsFunc(peer.GetTests(), func(test *v1.ServerMeshPathTest) bool {
				return test.GetFromServer() == from && test.GetKind() == paths.PathIPv4 && test.GetOutcome() == paths.ProbeNoAnswer
			}) {
				t.Fatalf("the public drop from %s was not reflected in status: %v", from, row)
			}
		}
	}
	var applied [2]*agentv1.MeshDesired
	initiators := 0
	for i, ns := range []string{a, b} {
		select {
		case applied[i] = <-policies[i]:
		case <-ctx.Done():
			t.Fatal("the approved mesh policy was not distributed")
		}
		if applied[i].GetGeneration() != 2 || len(applied[i].GetPeers()) != 1 || !snat && !handoff && applied[i].GetPathMtu() != paths.TailscaleMTU {
			t.Fatalf("one review did not produce the automatic measured policy: %v", applied[i])
		}
		peer := applied[i].GetPeers()[0]
		if peer.GetKeepAlive() {
			initiators++
		}
		if snat && (!peer.GetRoaming() || peer.GetKeepAlive() != (peer.GetEndpoint() != "")) {
			t.Fatalf("the asymmetric source did not produce one initiator and roaming admission: %v", applied[i])
		}
		var port uint16
		if handoff {
			port = handoffEchoPort
		}
		cmd := pathNamespaceHelper(ctx, t, ns, exe, pathNamespaceCase{Desired: applied[i], Key: keys[i], EchoPort: port})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("apply the approved policy in %s: %v: %s", ns, err, out)
		}
	}
	if snat && initiators != 1 {
		t.Fatalf("asymmetric SNAT got %d initiators", initiators)
	}
	for i, ns := range []string{a, b} {
		peer := strings.TrimSuffix(applied[1-i].GetAddress(), "/32")
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, "ping", "-c", "1", "-w", "6", peer)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("inner WireGuard echo from %s: %v: %s", ns, err, out)
		}
		report := proto.CloneOf(reports[i])
		report.Running = true
		report.Applied, report.Generation = paths.PolicyDigest(applied[i]), applied[i].GetGeneration()
		report.PathResults, report.PathReceipts = nil, nil
		report.Peers = []*agentv1.MeshHandshake{{
			ServerId: ids[1-i], LastHandshakeUnix: time.Now().Unix(), ProbePassed: true,
			ProbeEndpoint: applied[i].GetPeers()[0].GetEndpoint(), ProbeGeneration: applied[i].GetGeneration(),
		}}
		reports[i] = report
		publish[i](report)
	}
	status, err = control.Status(ctx)
	if err != nil || !slices.ContainsFunc(status.GetServers(), func(server *v1.ServerMesh) bool {
		return server.GetState() == "running" && len(server.GetPeers()) == 1 && server.GetPeers()[0].GetPath() == kind
	}) {
		t.Fatalf("the measured private network did not reach Running: %v, %v", status, err)
	}
	if handoff {
		verifyLiveHandoff(ctx, t, control, rev, exe, ns, keys, applied, policies, arrivals, grants, activeGrants, reports, publish, blackhole)
	}
}

func startPathFixtureControl(ctx context.Context, t *testing.T, ids, wan []string) (*store.DB, *revision.Engine, *controlmesh.Manager) {
	t.Helper()
	db, _ := storetest.Open(t, store.SQLite)
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	if _, err := revision.Setup(ctx, db, log); err != nil {
		t.Fatal(err)
	}
	hub, err := fleet.New(ctx, db, log)
	if err != nil {
		t.Fatal(err)
	}
	rev := revision.New(db, resource.NewRegistry(fleetmesh.Type{}, &service.Driver{}), nil, nil, log)
	control := controlmesh.New(db, rev, hub, log)
	rev.SetMeshPathCheck(control.CheckPaths)
	for i, id := range ids {
		server := store.Server{ID: id, Name: id, CertSerial: id}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, server) }); err != nil {
			t.Fatal(err)
		}
		hub.Joined(server)
		inventory := &v1.ServerInventory{Addresses: []string{wan[i]}}
		detach, err := hub.Attach(ctx, server, inventory, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
	}
	controlCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		control.Run(controlCtx)
	}()
	t.Cleanup(func() {
		stop()
		<-done
	})
	return db, rev, control
}

func pathNamespaceNFT(ctx context.Context, t *testing.T, ns, rules string) {
	t.Helper()
	for _, flags := range [][]string{{"-c", "-f", "-"}, {"-f", "-"}} {
		cmd := exec.CommandContext(ctx, "nft", flags...)
		if ns != "" {
			cmd = exec.CommandContext(ctx, "ip", append([]string{"netns", "exec", ns, "nft"}, flags...)...)
		}
		cmd.Stdin = strings.NewReader(rules)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("check or install namespace rules: %v: %s", err, out)
		}
	}
}

func pathNamespaceHelper(ctx context.Context, t *testing.T, ns, exe string, fixture pathNamespaceCase) *exec.Cmd {
	t.Helper()
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var cmd *exec.Cmd
	if fixture.AgentCgroup != "" {
		// ip netns exec remounts /sys, hiding the host's cgroup v2 mount.
		cmd = exec.CommandContext(ctx, "nsenter", "--net=/var/run/netns/"+ns, "--", exe, "-test.run=^TestMeshPathNamespaceHelper$")
	} else {
		cmd = exec.CommandContext(ctx, "ip", "netns", "exec", ns, exe, "-test.run=^TestMeshPathNamespaceHelper$")
	}
	cmd.Env = append(os.Environ(), "DOCKWELL_PATH_NAMESPACE="+string(raw), "GORACE=atexit_sleep_ms=0")
	return cmd
}

// pathKernelReadTimeout bounds one kernel health read: the WireGuard and route
// dumps, probePeers' 900 ms inner echo, and a race-built helper starting on a
// loaded runner. A healthy read takes about a second.
const pathKernelReadTimeout = 15 * time.Second

// pathKernelSlowRead is when a read that still finishes is worth a log line.
const pathKernelSlowRead = 5 * time.Second

// readPathKernelHealth reads each namespace's WireGuard peers, routes and inner
// echoes in parallel. Each read has its own deadline under ctx, so a caller's
// phase deadline never kills one in flight, and a read killed by its deadline
// or a signal is tried once more. A slow or failed read names its command, how
// long it ran and what it printed.
func readPathKernelHealth(ctx context.Context, t *testing.T, exe string, ns []string, desired []*agentv1.MeshDesired) []pathKernelHealth {
	t.Helper()
	type read struct {
		ctx            context.Context
		cancel         context.CancelFunc
		cmd            *exec.Cmd
		stdout, stderr bytes.Buffer
		elapsed        time.Duration
		err            error
	}
	const attempts = 2
	health := make([]pathKernelHealth, len(ns))
	pending := make([]int, len(ns))
	for i := range ns {
		pending[i] = i
	}
	for attempt := 1; len(pending) != 0; attempt++ {
		reads := make([]*read, len(pending))
		for j, i := range pending {
			r := &read{}
			r.ctx, r.cancel = context.WithTimeout(ctx, pathKernelReadTimeout)
			r.cmd = pathNamespaceHelper(r.ctx, t, ns[i], exe, pathNamespaceCase{Desired: desired[i], Status: true})
			r.cmd.Stdout, r.cmd.Stderr = &r.stdout, &r.stderr
			reads[j] = r
		}
		var wg sync.WaitGroup
		for _, r := range reads {
			wg.Go(func() {
				defer r.cancel()
				start := time.Now()
				r.err = r.cmd.Run()
				r.elapsed = time.Since(start)
			})
		}
		wg.Wait()
		var retry []int
		for j, i := range pending {
			r := reads[j]
			command := strings.Join(r.cmd.Args, " ")
			elapsed := r.elapsed.Round(time.Millisecond)
			if r.err == nil {
				if err := json.NewDecoder(&r.stdout).Decode(&health[i]); err != nil {
					t.Fatalf("decode kernel health from %s: %v: %s", ns[i], err, &r.stdout)
				}
				if r.elapsed >= pathKernelSlowRead || attempt > 1 {
					t.Logf("kernel health read in %s took %s on attempt %d: %s", ns[i], elapsed, attempt, command)
				}
				continue
			}
			var exit *exec.ExitError
			signaled := errors.As(r.err, &exit) && !exit.Exited()
			ran := fmt.Sprintf("failed (%v)", r.err)
			switch {
			case ctx.Err() != nil:
				ran = fmt.Sprintf("was stopped when the test ran out of time (%v)", r.err)
			case errors.Is(r.ctx.Err(), context.DeadlineExceeded):
				ran = fmt.Sprintf("was killed at its %s deadline (%v)", pathKernelReadTimeout, r.err)
			}
			if ctx.Err() == nil && attempt < attempts && (signaled || errors.Is(r.ctx.Err(), context.DeadlineExceeded)) {
				t.Logf("kernel health read in %s %s after %s, trying once more: %s\nstderr: %s", ns[i], ran, elapsed, command, &r.stderr)
				retry = append(retry, i)
				continue
			}
			t.Fatalf("read kernel health in %s: %s %s after %s on attempt %d of %d\nstdout: %s\nstderr: %s",
				ns[i], command, ran, elapsed, attempt, attempts, &r.stdout, &r.stderr)
		}
		pending = retry
	}
	return health
}

const handoffEchoPort = 18442

// handoffDialTimeout covers SYN resends at 1, 3, 7 and 15 s, so a dial
// outlasts a lost first WireGuard handshake, which is tried again after 5 s.
const handoffDialTimeout = 20 * time.Second

func blockMeshWAN(ctx context.Context, t *testing.T, namespaces ...string) {
	t.Helper()
	for _, ns := range namespaces {
		pathNamespaceNFT(ctx, t, ns, `table inet upstream {
   chain inbound {
    type filter hook prerouting priority -150; policy accept;
    iifname "wan0" udp dport 51820 drop
   }
  }`)
	}
}

// The kernel fixture runs each scheduled round with both responders present.
// The agent's per-candidate schedule controls which packets are actually sent.
func probeAndReport(ctx context.Context, t *testing.T, exe string, ns []string, grants []*agentv1.MeshPathProbeConfig, reports []*agentv1.MeshReport, publish []func(*agentv1.MeshReport), schedules []probeSchedule) []*agentv1.MeshReport {
	t.Helper()
	rounds := make([]*agentv1.MeshPathProbeConfig, len(ns))
	sampled := make([]*agentv1.MeshReport, len(ns))
	for i, report := range reports {
		sampled[i] = proto.CloneOf(report)
		sampled[i].PathResults, sampled[i].PathReceipts = nil, nil
	}
	if schedules != nil {
		now := time.Now()
		for i := range schedules {
			rounds[i] = scheduledProbeRound(&schedules[i], grants[i], now)
		}
		if !slices.ContainsFunc(rounds, func(round *agentv1.MeshPathProbeConfig) bool { return len(round.GetPeers()) > 0 }) {
			for i, report := range sampled {
				publish[i](report)
			}
			return sampled
		}
	}
	dir := t.TempDir()
	names := []string{filepath.Join(dir, "a"), filepath.Join(dir, "b")}
	commands := make([]*exec.Cmd, len(ns))
	output := make([]bytes.Buffer, len(ns))
	for i, name := range ns {
		cmd := pathNamespaceHelper(ctx, t, name, exe, pathNamespaceCase{Self: names[i], Peer: names[1-i], Config: grants[i], ProbeRound: rounds[i]})
		cmd.Stdout, cmd.Stderr = &output[i], &output[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands[i] = cmd
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("namespace %s: %v: %s", ns[i], err, &output[i])
		}
	}
	for i, file := range names {
		report := sampled[i]
		for suffix, into := range map[string]any{".results": &report.PathResults, ".receipts": &report.PathReceipts} {
			data, err := os.ReadFile(file + suffix)
			if err == nil {
				err = json.Unmarshal(data, into)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		publish[i](report)
	}
	return sampled
}

func scheduledProbeRound(schedule *probeSchedule, grant *agentv1.MeshPathProbeConfig, now time.Time) *agentv1.MeshPathProbeConfig {
	schedule.update(grant, now)
	round := &agentv1.MeshPathProbeConfig{ExpiresUnix: grant.GetExpiresUnix()}
	byServer := make(map[string]*agentv1.MeshPathProbePeer)
	for job := schedule.next(now); job != nil; job = schedule.next(now) {
		peer := byServer[job.key.server]
		if peer == nil {
			peer = proto.CloneOf(job.peer)
			peer.Endpoints = nil
			byServer[job.key.server] = peer
			round.Peers = append(round.Peers, peer)
		}
		peer.Endpoints = append(peer.Endpoints, job.target)
	}
	return round
}

func verifyLiveHandoff(ctx context.Context, t *testing.T, control *controlmesh.Manager, rev *revision.Engine, exe string, ns []string, keys [2]wgtypes.Key, applied [2]*agentv1.MeshDesired,
	policies []chan *agentv1.MeshDesired, arrivals *policyArrivals, grants []chan *agentv1.MeshPathProbeConfig, activeGrants []*agentv1.MeshPathProbeConfig,
	reports []*agentv1.MeshReport, publish []func(*agentv1.MeshReport), blackhole bool,
) {
	t.Helper()
	tcpCtx, stop := context.WithCancel(ctx)
	commands := make([]*exec.Cmd, 0, 2)
	defer func() {
		stop()
		for _, cmd := range commands {
			_ = cmd.Wait()
		}
	}()
	dir := t.TempDir()
	count, done := filepath.Join(dir, "count"), filepath.Join(dir, "done")
	server := netip.MustParsePrefix(applied[1].GetAddress()).Addr().String()
	for i, role := range []string{"client", "server"} {
		cmd := pathNamespaceHelper(tcpCtx, t, ns[i], exe, pathNamespaceCase{TCP: role, Self: dir, Peer: server})
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, cmd)
	}
	maxStall := 35 * time.Second
	progress := func() tcpProgress {
		var out tcpProgress
		if raw, err := os.ReadFile(count); err == nil {
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
		}
		if out.MaxStall > maxStall {
			t.Fatalf("the original TCP connection stalled for %s before echo %d (limit %s)", out.MaxStall, out.Received, maxStall)
		}
		return out
	}
	readCount := func(phase string, sent int, wait time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(wait); time.Now().Before(deadline); {
			if row := progress(); row.Received > sent {
				t.Logf("%s: baseline sent frame %d, received frame %d, longest stall %s", phase, sent, row.Received, row.MaxStall)
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		diagnostics, _ := exec.CommandContext(ctx, "ip", "netns", "exec", ns[0], "ss", "-tino").CombinedOutput()
		t.Fatalf("%s: the original connection had no echo of a frame sent after frame %d: %s", phase, sent, diagnostics)
	}
	readCount("initial IPv4", 5, 15*time.Second)
	broken := time.Now()
	blockMeshWAN(ctx, t, ns...)
	t.Log("fallback +0s: blocking the installed IPv4 path")

	delivered := applied
	schedules := make([]probeSchedule, len(ns))
	reviewRecovery := false
	tailnetBlocked := false
	// Issue #1046: time the full-size rollback from the first missed
	// full-size echo on the reviewed path to the restore reaching each agent.
	const rollbackLimit = 20 * time.Second
	var reviewedGeneration uint64
	var firstFullMiss time.Time
	var fullMisses [2]int
	var lastFullMiss [2]time.Time
	var restoreSeen bool
	check := func(kind string, generation uint64, waitUntil time.Time, timeout time.Duration) {
		timingFallback := generation == 3 && waitUntil.IsZero()
		timingRollback := blackhole && reviewedGeneration != 0 && generation > reviewedGeneration
		var previous string
		var lastStatus *v1.GetServerMeshResponse
		var sizeEvidence bool
		var innerMisses [2]int
		var lastInnerMiss [2]time.Time
		var liveProof time.Time
		t.Helper()
		// The phase deadline ends the wait, not the kernel commands in
		// flight: those run under the test's budget, so a phase that runs out
		// reports its state and the controller's status instead of a kill.
		phase, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		for phase.Err() == nil {
			var pending [2]*agentv1.MeshDesired
			var commands [2]*exec.Cmd
			var output [2]bytes.Buffer
			for i, name := range ns {
				select {
				case policy := <-policies[i]:
					if !bytes.Equal(paths.PolicyDigest(policy), paths.PolicyDigest(delivered[i])) {
						lease := policy.GetPathLease()
						if (reviewRecovery || !waitUntil.IsZero()) && lease.GetId() != "" {
							t.Fatalf("a working path allowed an automatic trial: %v", policy.GetPathLease())
						}
						if timingFallback {
							elapsed := time.Since(broken).Round(time.Millisecond)
							switch {
							case lease.GetTrialStart():
								t.Logf("fallback +%s: peer %d received live trial activation", elapsed, i+1)
							case lease.GetId() != "":
								t.Logf("fallback +%s: peer %d received prepare after failure and padded proof checks", elapsed, i+1)
							case policy.GetGeneration() == generation:
								if liveProof.IsZero() {
									t.Fatal("fallback committed before both live proofs")
								}
								commitDelay := time.Since(liveProof).Round(time.Millisecond)
								t.Logf("fallback +%s: peer %d received committed revision %d (%s after both live proofs)", elapsed, i+1, generation, commitDelay)
								if elapsed >= 20*time.Second {
									t.Fatalf("fallback took %s to commit (limit 20s)", elapsed)
								}
								if commitDelay >= 6*time.Second {
									t.Fatalf("committing the verified fallback took %s (limit 6s)", commitDelay)
								}
							}
						}
						if timingRollback && policy.GetGeneration() == generation {
							if firstFullMiss.IsZero() {
								t.Fatal("the reviewed path rolled back before any full-size echo missed")
							}
							// Time the controller's handoff, not when this loop drains it.
							elapsed := arrivals.get(i, generation).Sub(firstFullMiss).Round(time.Millisecond)
							t.Logf("rollback +%s: peer %d received the restored revision %d (test loop read it at +%s)",
								elapsed, i+1, generation, time.Since(firstFullMiss).Round(time.Millisecond))
							if elapsed >= rollbackLimit {
								t.Fatalf("the full-size rollback took %s to reach peer %d (limit %s)", elapsed, i+1, rollbackLimit)
							}
						}
						pending[i] = policy
						commands[i] = pathNamespaceHelper(ctx, t, name, exe, pathNamespaceCase{
							Desired: policy, Previous: applied[i], Key: keys[i], EchoPort: handoffEchoPort,
						})
						commands[i].Stdout, commands[i].Stderr = &output[i], &output[i]
						if err := commands[i].Start(); err != nil {
							t.Fatal(err)
						}
					}
				default:
				}
			}
			for i, cmd := range commands {
				if cmd == nil {
					continue
				}
				if err := cmd.Wait(); err != nil {
					t.Fatalf("apply handoff in %s: %v: %s", ns[i], err, &output[i])
				}
				delivered[i], applied[i] = pending[i], pending[i]
				if timingRollback && pending[i].GetGeneration() == generation {
					t.Logf("rollback +%s: peer %d installed revision %d", time.Since(firstFullMiss).Round(time.Millisecond), i+1, generation)
				}
				if lease := pending[i].GetPathLease(); lease.GetTrialStart() {
					var result kernelTrialResult
					if err := json.NewDecoder(&output[i]).Decode(&result); err != nil {
						t.Fatalf("decode trial outcome: %v: %s", err, &output[i])
					}
					if timingFallback {
						t.Logf("fallback +%s: peer %d live trial passed=%t, kernel test took %s", time.Since(broken).Round(time.Millisecond), i+1, result.Passed, result.Elapsed)
					}
					reports[i].TrialPassedLease, reports[i].TrialFailedLease = "", ""
					if result.Passed {
						reports[i].TrialPassedLease = lease.GetId()
					} else {
						reports[i].TrialFailedLease = lease.GetId()
					}
					applied[i] = lease.GetSettled()
				}
			}
			if timingFallback && liveProof.IsZero() && reports[0].GetTrialPassedLease() != "" &&
				reports[0].GetTrialPassedLease() == reports[1].GetTrialPassedLease() {
				liveProof = time.Now()
				t.Logf("fallback +%s: both live trial proofs are ready", liveProof.Sub(broken).Round(time.Millisecond))
			}
			for i := range ns {
				select {
				case activeGrants[i] = <-grants[i]:
				default:
				}
			}
			for i, health := range readPathKernelHealth(ctx, t, exe, ns, applied[:]) {
				reports[i].Peers = health.Peers
				reports[i].Applied = paths.PolicyDigest(applied[i])
				reports[i].Generation = applied[i].GetGeneration()
				if timingFallback && !health.Peers[0].GetProbePassed() && !health.Peers[0].GetFullProbePassed() &&
					innerMisses[i] < 3 && time.Since(lastInnerMiss[i]) >= paths.PathEchoInterval {
					innerMisses[i]++
					lastInnerMiss[i] = time.Now()
					t.Logf("fallback +%s: peer %d inner echo miss %d", time.Since(broken).Round(time.Millisecond), i+1, innerMisses[i])
				}
				// Count full-size misses on the reviewed path with the controller's
				// 3 s spacing. Small echoes keep passing there.
				if peer := health.Peers[0]; tailnetBlocked && reviewedGeneration != 0 && applied[i].GetGeneration() == reviewedGeneration &&
					peer.GetProbeGeneration() == reviewedGeneration && peer.GetProbeMtu() != 0 {
					switch {
					case peer.GetFullProbePassed():
						if fullMisses[i] != 0 {
							t.Logf("rollback: peer %d full-size echo passed after %d misses", i+1, fullMisses[i])
						}
						fullMisses[i] = 0
					case fullMisses[i] == 0 || health.CheckedAt.Sub(lastFullMiss[i]) >= 3*time.Second:
						// Time each miss when the agent's echo finished. Both
						// namespaces share the host clock, and the reads run in
						// parallel, so a later decode can't delay an earlier miss.
						if firstFullMiss.IsZero() || health.CheckedAt.Before(firstFullMiss) {
							firstFullMiss = health.CheckedAt
						}
						fullMisses[i]++
						lastFullMiss[i] = health.CheckedAt
						t.Logf("rollback +%s: peer %d full-size echo miss %d (small echo passed=%t, test read it at +%s)",
							health.CheckedAt.Sub(firstFullMiss).Round(time.Millisecond), i+1, fullMisses[i], peer.GetProbePassed(),
							time.Since(firstFullMiss).Round(time.Millisecond))
					}
				}
			}
			sampled := probeAndReport(ctx, t, exe, ns, activeGrants, reports, publish, schedules)
			if timingFallback {
				for i, report := range sampled {
					for _, row := range report.GetPathResults() {
						switch {
						case row.GetEndpoint().GetKind() == paths.PathIPv4 && row.GetPayloadSize() == 0:
							t.Logf("fallback +%s: peer %d installed IPv4 probe %s", time.Since(broken).Round(time.Millisecond), i+1, row.GetOutcome())
						case row.GetEndpoint().GetKind() == paths.PathTailscale && row.GetPayloadSize() != 0:
							t.Logf("fallback +%s: peer %d candidate Tailscale padded probe %s", time.Since(broken).Round(time.Millisecond), i+1, row.GetOutcome())
						}
					}
				}
			}
			if !waitUntil.IsZero() {
				normal, padded := false, false
				for _, row := range sampled[1].GetPathResults() {
					if row.GetEndpoint().GetKind() == paths.PathIPv4 && row.GetOutcome() == paths.ProbePassed {
						normal = normal || row.GetPayloadSize() == 0
						padded = padded || row.GetPayloadSize() == paths.PathProbePayload(paths.PathIPv4)
					}
				}
				sizeEvidence = sizeEvidence || normal && !padded
			}
			state := fmt.Sprintf("generation %d/%d, configured %s/%s, observed %s/%s, small echo %t/%t, full echo %t/%t, candidate verified %t/%t",
				applied[0].GetGeneration(), applied[1].GetGeneration(),
				applied[0].GetPeers()[0].GetEndpoint(), applied[1].GetPeers()[0].GetEndpoint(),
				reports[0].GetPeers()[0].GetObservedEndpoint(), reports[1].GetPeers()[0].GetObservedEndpoint(),
				reports[0].GetPeers()[0].GetProbePassed(), reports[1].GetPeers()[0].GetProbePassed(),
				reports[0].GetPeers()[0].GetFullProbePassed(), reports[1].GetPeers()[0].GetFullProbePassed(),
				reports[0].GetTrialPassedLease() != "", reports[1].GetTrialPassedLease() != "")
			if state != previous {
				t.Logf("%s after WAN break: %s", time.Since(broken).Round(time.Millisecond), state)
				previous = state
			}
			status, err := control.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			lastStatus = status
			if !restoreSeen && blackhole && reviewedGeneration != 0 && len(status.GetServers()) != 0 && len(status.GetServers()[0].GetPeers()) != 0 &&
				status.GetServers()[0].GetPeers()[0].GetSwitchState() == "restored" {
				restoreSeen = true
				if firstFullMiss.IsZero() {
					t.Fatal("the controller restored the reviewed path before any full-size echo missed")
				}
				t.Logf("rollback +%s: the controller committed the restore to %s", time.Since(firstFullMiss).Round(time.Millisecond),
					status.GetServers()[0].GetPeers()[0].GetPath())
			}
			if applied[0].GetGeneration() > generation || applied[1].GetGeneration() > generation {
				t.Fatalf("passed revision %d without observing %s: %s, controller status %v", generation, kind, state, status)
			}
			if !waitUntil.IsZero() {
				for _, server := range status.GetServers() {
					if server.GetPeers()[0].GetPath() != kind {
						t.Fatalf("the controller promoted the candidate despite a one-way WireGuard size limit: %v", server.GetPeers()[0])
					}
				}
			}
			if reviewRecovery && status.GetServers()[0].GetPeers()[0].GetPathSwitch().GetKind() == paths.PathIPv4 {
				choice := status.GetServers()[0].GetPeers()[0].GetPathSwitch()
				by := revision.By{Actor: "user:mesh-review", Via: revision.ViaPanel}
				plan, err := control.Plan(ctx, &v1.PlanServerMeshRequest{PathSwitch: choice}, by)
				if err != nil || !rev.TouchesAccess(plan) {
					t.Fatalf("preferred recovery did not require review: %v, %v", plan, err)
				}
				if err := rev.ApplyBy(ctx, plan.Change, by); err != nil {
					t.Fatal(err)
				}
				reviewRecovery = false
				reviewedGeneration = generation
				t.Logf("applied the reviewed switch to public IPv4; the previous path's last echoes before review: %s", state)
				if blackhole {
					// Keep the old path working until review commits. Then isolate
					// the selected path so old ingress can't roam WireGuard back
					// before we measure the installed IPv4 ceiling.
					for _, name := range ns {
						pathNamespaceNFT(ctx, t, name, `table inet reviewed_path_fixture {
							chain inbound { type filter hook prerouting priority -150; policy accept;
								iifname "tailscale0" udp dport 51820 @th,64,32 != 0x44575032 drop
							}
						}`)
					}
					tailnetBlocked = true
				}
			}
			if tailnetBlocked && kind == paths.PathTailscale && len(status.GetServers()) == 2 &&
				!slices.ContainsFunc(status.GetServers(), func(server *v1.ServerMesh) bool {
					return len(server.GetPeers()) != 1 || server.GetPeers()[0].GetPath() != kind ||
						server.GetPeers()[0].GetSwitchState() != "restored"
				}) {
				for _, name := range ns {
					pathNamespaceNFT(ctx, t, name, "delete table inet reviewed_path_fixture")
				}
				tailnetBlocked = false
			}
			if !reviewRecovery && (kind != paths.PathTailscale || !tailnetBlocked) && time.Now().After(waitUntil) &&
				applied[0].GetGeneration() == generation && applied[1].GetGeneration() == generation &&
				len(status.GetServers()) == 2 && !slices.ContainsFunc(status.GetServers(), func(server *v1.ServerMesh) bool {
				if len(server.GetPeers()) != 1 || server.GetPeers()[0].GetPath() != kind || !server.GetPeers()[0].GetRunning() {
					return true
				}
				endpoint, err := netip.ParseAddrPort(server.GetPeers()[0].GetObservedEndpoint())
				return err != nil || paths.IsTailscaleAddress(endpoint.Addr()) != (kind == paths.PathTailscale)
			}) {
				if phase.Err() != nil {
					t.Fatalf("reached %s at revision %d only after %s: %s", kind, generation, timeout, state)
				}
				if !waitUntil.IsZero() && !sizeEvidence {
					t.Fatal("the blocked direction never showed small probe success with missing full-size proof")
				}
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("did not reach %s at revision %d within %s: %s, waiting for review %t, tailnet ingress blocked %t, controller status %v",
			kind, generation, timeout, previous, reviewRecovery, tailnetBlocked, lastStatus)
	}
	check(paths.PathTailscale, 3, time.Time{}, 24*time.Second)
	// New traffic can use the tunnel as soon as both inner echoes pass.
	// The established TCP socket retransmits on its own backed-off timer.
	readCount("Tailscale cutover", progress().Sent, 35*time.Second)
	beginPhase := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "phase"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		readCount(name, progress().Sent, 5*time.Second)
	}
	assertPhase := func(name string, limit time.Duration) {
		t.Helper()
		row := progress()
		if row.Phase != name || row.PhaseMaxStall >= limit {
			t.Fatalf("%s stalled the established TCP socket: %+v", name, row)
		}
	}
	if blackhole {
		maxStall = 120 * time.Second
		for _, name := range ns {
			pathNamespaceNFT(ctx, t, name, `flush chain inet upstream inbound
add rule inet upstream inbound iifname "wan0" udp dport 51820 ip length > 1360 @th,64,32 != 0x44575032 drop
`)
		}
		reviewRecovery = true
		check(paths.PathIPv4, 4, time.Time{}, 65*time.Second)
		for i, report := range reports {
			peer := report.GetPeers()[0]
			if !peer.GetProbePassed() || peer.GetProbeEndpoint() != applied[i].GetPeers()[0].GetEndpoint() ||
				peer.GetProbeGeneration() != applied[i].GetGeneration() || peer.GetProbeMtu() != paths.PathMTUIPv4 || peer.GetFullProbePassed() {
				t.Fatalf("the fixture did not separate small health from the installed ceiling: %v", peer)
			}
		}
		// The rollback needs three full-size misses spaced 3 s apart, one
		// reconcile and the commit: well inside 20 s of the first miss.
		check(paths.PathTailscale, 5, time.Time{}, 30*time.Second)
		t.Logf("rollback +%s: both agents run the restored Tailscale path", time.Since(firstFullMiss).Round(time.Millisecond))
		readCount("traffic recovered over the previous route while large public WireGuard remains blocked", progress().Sent, 55*time.Second)
		if err := os.WriteFile(done, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := commands[0].Wait(); err != nil {
			t.Fatalf("the original TCP client failed: %v", err)
		}
		commands = commands[1:]
		return
	}
	beginPhase("size limit")
	// Discovery and WireGuard handshakes cross WAN in both directions. Only
	// full-size UDP packets bound for the first server are blocked.
	pathNamespaceNFT(ctx, t, ns[0], `flush chain inet upstream inbound
add rule inet upstream inbound iifname "wan0" udp dport 51820 ip length >= 1200 drop`)
	pathNamespaceNFT(ctx, t, ns[1], "flush chain inet upstream inbound")
	check(paths.PathTailscale, 3, time.Now().Add(50*time.Second), 70*time.Second)
	readCount("Tailscale after blocked recovery", progress().Sent, 5*time.Second)
	assertPhase("size limit", time.Second)
	beginPhase("preferred recovery")
	for _, name := range ns {
		pathNamespaceNFT(ctx, t, name, "delete table inet upstream")
	}
	reviewRecovery = true
	check(paths.PathIPv4, 4, time.Time{}, 65*time.Second)
	for _, name := range ns {
		pathNamespaceNFT(ctx, t, name, `table inet upstream {
			chain inbound {
				type filter hook prerouting priority -150; policy accept;
				iifname "tailscale0" udp dport 51820 drop
			}
		}`)
	}
	readCount("IPv4 recovery", progress().Sent, 5*time.Second)
	assertPhase("preferred recovery", 5*time.Second)
	for i, name := range ns {
		route := meshTrialCommand(ctx, t, name, "ip", "route", "show", applied[i].GetPeers()[0].GetAddress())
		if !bytes.Contains(route, []byte("mtu 1440")) {
			t.Fatalf("committed IPv4 recovery did not raise the route ceiling in %s: %s", name, route)
		}
	}
	if err := os.WriteFile(done, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := commands[0].Wait(); err != nil {
		t.Fatalf("the original TCP client failed: %v", err)
	}
	commands = commands[1:]
}

type tcpProgress struct {
	Sent, Received int
	MaxStall       time.Duration
	Phase          string
	PhaseMaxStall  time.Duration
}

func runHandoffTCP(t *testing.T, c pathNamespaceCase) {
	t.Helper()
	port := c.EchoPort
	if port == 0 {
		port = handoffEchoPort
	}
	address := net.JoinHostPort(c.Peer, strconv.Itoa(int(port)))
	ready := filepath.Join(c.Self, "ready")
	if c.TCP == "server" {
		ln, err := net.Listen("tcp4", address)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		if err := os.WriteFile(ready, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.Copy(conn, conn); err != nil {
			t.Fatal(err)
		}
		return
	}
	for deadline := time.Now().Add(8 * time.Second); ; {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the TCP server did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The first connection over a just-installed path can lose its opening
	// packets, for one when WireGuard's first handshake is lost and only tried
	// again after 5 s. One dial keeps resending its SYN well past that, and
	// a slow start names itself.
	dialStart := time.Now()
	conn, err := net.DialTimeout("tcp4", address, handoffDialTimeout)
	if took := time.Since(dialStart).Round(time.Millisecond); err != nil {
		t.Fatalf("dial the TCP echo server at %s failed after %s: %v", address, took, err)
	} else if took >= 2*time.Second {
		fmt.Fprintf(os.Stderr, "dial the TCP echo server at %s took %s\n", address, took)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	count := filepath.Join(c.Self, "count")
	var progress tcpProgress
	save := func() {
		body, err := json.Marshal(progress)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(count+".next", body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(count+".next", count); err != nil {
			t.Fatal(err)
		}
	}
	lastEcho := time.Now()
	for i := 1; ; i++ {
		if _, err := os.Stat(filepath.Join(c.Self, "done")); err == nil {
			return
		}
		if err := conn.SetDeadline(time.Now().Add(120 * time.Second)); err != nil {
			t.Fatal(err)
		}
		sent := fmt.Sprintf("%06d %s\n", i, strings.Repeat("x", 8192))
		progress.Sent = i
		save()
		if _, err := io.WriteString(conn, sent); err != nil {
			t.Fatal(err)
		}
		received, err := reader.ReadString('\n')
		if err != nil || received != sent {
			t.Fatalf("the original TCP connection lost frame %d: %v", i, err)
		}
		now := time.Now()
		progress.Received = i
		progress.MaxStall = max(progress.MaxStall, now.Sub(lastEcho))
		if phase, err := os.ReadFile(filepath.Join(c.Self, "phase")); err == nil && string(phase) != progress.Phase {
			progress.Phase = string(phase)
			progress.PhaseMaxStall = 0
		}
		progress.PhaseMaxStall = max(progress.PhaseMaxStall, now.Sub(lastEcho))
		lastEcho = now
		save()
		time.Sleep(50 * time.Millisecond)
	}
}

type testUnderlay struct {
	iface, center, edge, bits string
	mtu                       int
	pathMTU                   uint32
}

func mixedUnderlays(ctx context.Context, t *testing.T) ([]string, [3]wgtypes.Key, []testUnderlay, []*agentv1.MeshDesired, string) {
	t.Helper()
	names := []string{
		fmt.Sprintf("dockwell-mtu-a-%d", os.Getpid()),
		fmt.Sprintf("dockwell-mtu-b-%d", os.Getpid()),
		fmt.Sprintf("dockwell-mtu-c-%d", os.Getpid()),
	}
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
	}
	var keys [3]wgtypes.Key
	for i, ns := range names {
		ip("netns", "add", ns)
		ip("netns", "exec", ns, "sysctl", "-qw", "net.ipv6.conf.all.accept_dad=0", "net.ipv6.conf.default.accept_dad=0")
		t.Cleanup(func() {
			if out, err := exec.Command("ip", "netns", "delete", ns).CombinedOutput(); err != nil {
				t.Errorf("remove namespace %s: %v: %s", ns, err, out)
			}
		})
		ip("-n", ns, "link", "set", "lo", "up")
		key, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = key
	}
	links := []testUnderlay{
		{"wan0", "198.51.100.1", "198.51.100.2", "/24", 1500, paths.PathMTUIPv4},
		{"tailscale0", "100.64.0.1", "100.64.0.2", "/10", 1280, paths.TailscaleMTU},
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	overlay, pool, err := paths.Ranges(paths.DefaultOverlay, paths.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	address := func(index int) (netip.Prefix, netip.Prefix) {
		return paths.Server(overlay, pool, uint32(index+1))
	}
	desired := make([]*agentv1.MeshDesired, len(names))
	for i := range names {
		own, block := address(i)
		desired[i] = &agentv1.MeshDesired{
			Address: own.String(), ContainerBlock: block.String(), ListenPort: paths.Port,
			OverlayRange: overlay.String(), ContainerPool: pool.String(),
		}
	}
	connect := func(from, to int, endpoint string, mtu uint32) {
		remote, block := address(to)
		key := keys[to].PublicKey()
		desired[from].Peers = append(desired[from].Peers, &agentv1.MeshPeer{
			ServerId: names[to], Address: remote.String(), ContainerBlock: block.String(), PublicKey: key[:],
			Endpoint: net.JoinHostPort(endpoint, strconv.Itoa(paths.Port)), OuterAddress: endpoint, RouteMtu: mtu,
		})
	}
	for i, link := range links {
		edge := names[i+1]
		ip("link", "add", link.iface, "netns", names[0], "type", "veth", "peer", "name", link.iface, "netns", edge)
		for _, end := range []struct{ ns, ip string }{{names[0], link.center}, {edge, link.edge}} {
			ip("-n", end.ns, "addr", "add", end.ip+link.bits, "dev", link.iface)
			ip("-n", end.ns, "link", "set", link.iface, "mtu", strconv.Itoa(link.mtu), "up")
		}
		connect(0, i+1, link.edge, link.pathMTU)
		connect(i+1, 0, link.center, link.pathMTU)
	}
	return names, keys, links, desired, exe
}

func TestMeshPeerRouteMTUForMixedUnderlays(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("creating private network namespaces needs DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	names, keys, links, desired, exe := mixedUnderlays(ctx, t)

	for i, ns := range names {
		cmd := pathNamespaceHelper(ctx, t, ns, exe, pathNamespaceCase{Desired: desired[i], Key: keys[i], EchoPort: handoffEchoPort})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("configure the peer routes in %s: %v: %s", ns, err, out)
		}
	}
	for i, link := range links {
		remote := netip.MustParsePrefix(desired[i+1].GetAddress())
		size := strconv.Itoa(int(link.pathMTU) - 28) // IPv4 and ICMP echo headers
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", names[0], "ping", "-M", "do", "-s", size, "-c", "1", "-w", "6", remote.Addr().String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s cannot carry a %d byte inner packet: %v: %s", link.iface, link.pathMTU, err, out)
		}
	}
	remote := netip.MustParsePrefix(desired[2].GetAddress())
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", names[0], "ping", "-M", "do", "-s", "1193", "-c", "1", "-w", "2", remote.Addr().String())
	if out, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(out, []byte("mtu=1220")) {
		t.Fatalf("the tailnet pair did not enforce its 1220 byte route MTU: %v: %s", err, out)
	}
	verifyTransportRollback(ctx, t, exe, names, keys[0], desired[0])
}

func TestMeshLeaseExpiryKeepsUnrelatedRoamingOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("creating private network namespaces needs DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	names, keys, links, desired, exe := mixedUnderlays(ctx, t)
	learned := []string{"198.51.100.3", "100.64.0.3"}
	desired[0].Peers[1].AlternateOuterAddresses = []string{learned[1]}
	settled := desired[0]
	leased := proto.CloneOf(settled)
	leased.Peers[0].AlternateOuterAddresses = []string{learned[0]}
	leased.PathLease = &agentv1.MeshPathLease{ExpiresUnix: time.Now().Add(time.Minute).Unix(), Settled: settled}
	desired[0] = leased
	ip := func(args ...string) {
		t.Helper()
		if out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v: %s", args, err, out)
		}
	}
	helper := func(i int, c pathNamespaceCase) []byte {
		t.Helper()
		cmd := pathNamespaceHelper(ctx, t, names[i], exe, c)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("namespace %s: %v: %s", names[i], err, out)
		}
		return out
	}
	for i := range names {
		helper(i, pathNamespaceCase{Desired: desired[i], Key: keys[i]})
	}
	for i, link := range links {
		ip("-n", names[i+1], "addr", "add", learned[i]+link.bits, "dev", link.iface)
		pathNamespaceNFT(ctx, t, names[i+1], fmt.Sprintf(`table ip roam {
			chain outbound {
				type nat hook postrouting priority srcnat; policy accept;
				ip daddr %s udp sport 51820 snat to %s
			}
		}`, link.center, learned[i]))
		// An authenticated packet from the alternate source updates the real kernel peer.
		ip("netns", "exec", names[i+1], "ping", "-c", "1", "-w", "6", netip.MustParsePrefix(settled.GetAddress()).Addr().String())
	}
	observation := func(desired *agentv1.MeshDesired) pathKernelHealth {
		t.Helper()
		return readPathKernelHealth(ctx, t, exe, names[:1], []*agentv1.MeshDesired{desired})[0]
	}
	for i, row := range observation(leased).Peers {
		if row.GetObservedEndpoint() != net.JoinHostPort(learned[i], "51820") || !row.GetProbePassed() {
			t.Fatalf("the kernel did not learn a live alternate for peer %d: %v", i, row)
		}
	}
	pathNamespaceNFT(ctx, t, names[1], "delete table ip roam")
	ip("-n", names[1], "addr", "del", learned[0]+links[0].bits, "dev", links[0].iface)
	ip("netns", "exec", names[1], "conntrack", "-F")
	leased.PathLease.ExpiresUnix = time.Now().Add(-time.Second).Unix()
	helper(0, pathNamespaceCase{Expire: true, Desired: leased, Key: keys[0]})
	want := []string{settled.GetPeers()[0].GetEndpoint(), net.JoinHostPort(learned[1], "51820")}
	// One inner echo can be lost, so a peer counts as working on any of a few
	// reads in a row. Its endpoint must be right on every one.
	working := make([]bool, len(want))
	var last pathKernelHealth
	for range 5 {
		last = observation(settled)
		for i, row := range last.Peers {
			if row.GetObservedEndpoint() != want[i] {
				t.Fatalf("peer %d after lease expiry is at %s, want %s: %v", i, row.GetObservedEndpoint(), want[i], row)
			}
			working[i] = working[i] || row.GetProbePassed()
		}
		if !slices.Contains(working, false) {
			return
		}
	}
	for i, ok := range working {
		if !ok {
			t.Fatalf("peer %d after lease expiry stayed at %s, but no inner echo passed in 5 reads: %v", i, want[i], last.Peers[i])
		}
	}
}

func verifyTransportRollback(ctx context.Context, t *testing.T, exe string, namespaces []string, key wgtypes.Key, active *agentv1.MeshDesired) {
	t.Helper()
	ctx, stop := context.WithCancel(ctx)
	var commands []*exec.Cmd
	defer func() {
		stop()
		for _, cmd := range commands {
			if cmd.ProcessState == nil {
				_ = cmd.Wait()
			}
		}
	}()
	start := func(namespace string, c pathNamespaceCase) *exec.Cmd {
		cmd := pathNamespaceHelper(ctx, t, namespace, exe, c)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, cmd)
		return cmd
	}
	read := func(dir string) tcpProgress {
		var row tcpProgress
		if raw, err := os.ReadFile(filepath.Join(dir, "count")); err == nil {
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
		}
		return row
	}
	await := func(label string, ready func() bool) {
		t.Helper()
		for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); {
			if ready() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal(label)
	}
	var dirs [2]string
	var clients [2]*exec.Cmd
	for i, peer := range active.GetPeers() {
		dirs[i] = t.TempDir()
		address := netip.MustParsePrefix(peer.GetAddress()).Addr().String()
		start(namespaces[i+1], pathNamespaceCase{TCP: "server", Self: dirs[i], Peer: address})
		clients[i] = start(namespaces[0], pathNamespaceCase{TCP: "client", Self: dirs[i], Peer: address})
	}
	await("the two TCP sessions did not start", func() bool {
		return read(dirs[0]).Received > 0 && read(dirs[1]).Received > 0
	})
	dir := t.TempDir()
	next := proto.CloneOf(active)
	next.Peers[0].Endpoint = "198.51.100.99:51820"
	next.Peers[0].OuterAddress = "198.51.100.99"
	apply := start(namespaces[0], pathNamespaceCase{Key: key, Desired: active, FailApply: next, Self: dir, EchoPort: handoffEchoPort})
	await("the failed path took no effect", func() bool {
		_, err := os.Stat(filepath.Join(dir, "changed"))
		return err == nil
	})
	sent := read(dirs[1]).Sent
	await("the unrelated TCP peer stopped during the failed install", func() bool {
		return read(dirs[1]).Received > sent
	})
	if err := os.WriteFile(filepath.Join(dir, "retry"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := apply.Wait(); err != nil {
		t.Fatal(err)
	}
	first, second := read(dirs[0]).Sent, read(dirs[1]).Sent
	await("the original TCP sessions did not continue after rollback", func() bool {
		return read(dirs[0]).Received > first && read(dirs[1]).Received > second
	})
	for i, cmd := range clients {
		if err := os.WriteFile(filepath.Join(dirs[i], "done"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
}
