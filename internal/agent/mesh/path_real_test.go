// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type pathNamespaceCase struct {
	Self, Peer string
	Config     *agentv1.MeshPathProbeConfig
	Desired    *agentv1.MeshDesired
	Key        wgtypes.Key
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

	m := &Manager{Tools: &hosttool.Runner{}}
	if c.Desired != nil {
		if err := m.runNft(t.Context(), firewall(c.Desired, nil, true, ingressSockets{}, nil), false); err != nil {
			t.Fatal(err)
		}
		if err := configureKernel(c.Desired, &c.Key); err != nil {
			t.Fatal(err)
		}
		return
	}
	l := new(pathListener)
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
	results := probeRound(t.Context(), c.Config, false)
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
			return
		}
		if time.Now().After(until) {
			t.Fatal("the other namespace did not finish probing")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMeshChoosesTailnetWhenPublicUDPIsDropped(t *testing.T) {
	t.Run("tailnet", func(t *testing.T) { checkPathNamespaces(t, false) })
	t.Run("asymmetric_snat", func(t *testing.T) { checkPathNamespaces(t, true) })
}

func checkPathNamespaces(t *testing.T, snat bool) {
	t.Helper()

	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run with NET_ADMIN")
	}
	if os.Geteuid() != 0 {
		t.Skip("creating private network namespaces needs root and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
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
	} else {
		for _, ns := range []string{a, b} {
			pathNamespaceNFT(ctx, t, ns, `table inet upstream {
			chain inbound {
				type filter hook prerouting priority -150; policy accept;
				iifname "wan0" udp dport 51820 drop
			}
		}`)
		}
	}

	db, _ := storetest.Open(t, store.SQLite)
	log := slog.New(slog.DiscardHandler)
	if _, err := revision.Setup(ctx, db, log); err != nil {
		t.Fatal(err)
	}
	hub, err := fleet.New(ctx, db, log)
	if err != nil {
		t.Fatal(err)
	}
	rev := revision.New(db, resource.NewRegistry(fleetmesh.Type{}), nil, nil, log)
	control := controlmesh.New(db, rev, hub, log)
	rev.SetMeshPathCheck(control.CheckPaths)
	go control.Run(ctx)
	ids := []string{"a", "b"}
	grants := make([]chan *agentv1.MeshPathProbeConfig, 2)
	reports := make([]*agentv1.MeshReport, 2)
	policies := make([]chan *agentv1.MeshDesired, 2)
	var keys [2]wgtypes.Key
	publish := make([]func(*agentv1.MeshReport), 2)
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
		grants[i] = make(chan *agentv1.MeshPathProbeConfig, 1)
		policies[i] = make(chan *agentv1.MeshDesired, 1)
		publish[i] = control.Connect(ctx, id, func(d *agentv1.MeshDesired) error {
			if d.GetListenPort() != 0 {
				select {
				case policies[i] <- d:
				default:
				}
			}
			if cfg := d.GetPathProbes(); cfg != nil {
				select {
				case grants[i] <- cfg:
				default:
				}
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
			PublicKey: pub[:], SupportsPathProbes: true, TailscaleAddresses: []string{tail[i]},
		}
		publish[i](reports[i])
	}
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	if !snat {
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
	dir := t.TempDir()
	var commands []*exec.Cmd
	var output [2]bytes.Buffer
	for i, ns := range []string{a, b} {
		var grant *agentv1.MeshPathProbeConfig
		select {
		case grant = <-grants[i]:
		case <-ctx.Done():
			t.Fatal("the control plane did not issue path grants")
		}
		raw, err := json.Marshal(pathNamespaceCase{Self: filepath.Join(dir, ids[i]), Peer: filepath.Join(dir, ids[1-i]), Config: grant})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, exe, "-test.run=^TestMeshPathNamespaceHelper$")
		cmd.Env = append(os.Environ(), "DOCKWELL_PATH_NAMESPACE="+string(raw))
		cmd.Stdout, cmd.Stderr = &output[i], &output[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, cmd)
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Errorf("namespace %s: %v: %s", ids[i], err, &output[i])
		}
	}
	if t.Failed() {
		return
	}
	for i, id := range ids {
		raw, err := os.ReadFile(filepath.Join(dir, id+".results"))
		if err != nil {
			t.Fatal(err)
		}
		report := proto.CloneOf(reports[i])
		if err := json.Unmarshal(raw, &report.PathResults); err != nil {
			t.Fatal(err)
		}
		reports[i] = report
		publish[i](report)
	}
	status, err := control.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := status.GetServers()[0]
	peer := row.GetPeers()[0]
	kind := paths.PathTailscale
	if snat {
		kind = paths.PathIPv4
		for _, source := range egress {
			if !slices.ContainsFunc(peer.GetTests(), func(test *v1.ServerMeshPathTest) bool {
				return test.GetKind() == kind && test.GetOutcome() == paths.ProbePassed && test.GetObservedSource() == source
			}) {
				t.Fatalf("the signed probe did not report the source after SNAT: %s: %v", source, peer)
			}
		}
	} else {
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
		if applied[i].GetGeneration() != 2 || len(applied[i].GetPeers()) != 1 || !snat && applied[i].GetPathMtu() != paths.TailscaleMTU {
			t.Fatalf("one review did not produce the automatic measured policy: %v", applied[i])
		}
		peer := applied[i].GetPeers()[0]
		if peer.GetKeepAlive() {
			initiators++
		}
		if snat && (!peer.GetRoaming() || peer.GetKeepAlive() != (peer.GetEndpoint() != "")) {
			t.Fatalf("the asymmetric source did not produce one initiator and roaming admission: %v", applied[i])
		}
		cmd := pathNamespaceHelper(ctx, t, ns, exe, pathNamespaceCase{Desired: applied[i], Key: keys[i]})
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
		report.Peers = []*agentv1.MeshHandshake{{ServerId: ids[1-i], LastHandshakeUnix: time.Now().Unix(), ProbePassed: true}}
		publish[i](report)
	}
	status, err = control.Status(ctx)
	if err != nil || !slices.ContainsFunc(status.GetServers(), func(server *v1.ServerMesh) bool {
		return server.GetState() == "running" && len(server.GetPeers()) == 1 && server.GetPeers()[0].GetPath() == kind
	}) {
		t.Fatalf("the measured private network did not reach Running: %v, %v", status, err)
	}
}

func pathNamespaceNFT(ctx context.Context, t *testing.T, ns, rules string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install namespace rules: %v: %s", err, out)
	}
}

func pathNamespaceHelper(ctx context.Context, t *testing.T, ns, exe string, fixture pathNamespaceCase) *exec.Cmd {
	t.Helper()
	raw, err := json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, exe, "-test.run=^TestMeshPathNamespaceHelper$")
	cmd.Env = append(os.Environ(), "DOCKWELL_PATH_NAMESPACE="+string(raw))
	return cmd
}
