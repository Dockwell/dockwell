// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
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
	l := new(pathListener)
	l.install(c.Config)
	socket, err := listenPath(t.Context(), "udp4", paths.ProbePort, l)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	m := &Manager{Tools: &hosttool.Runner{}}
	if err := m.runNft(t.Context(), pathRules([]string{"ipv4"}), false); err != nil {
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
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run with NET_ADMIN")
	}
	if os.Geteuid() != 0 {
		t.Skip("creating private network namespaces needs root and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := fmt.Sprintf("dockwell-probe-a-%d", os.Getpid()), fmt.Sprintf("dockwell-probe-b-%d", os.Getpid())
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
	block := exec.CommandContext(ctx, "ip", "netns", "exec", b, "nft", "-f", "-")
	block.Stdin = strings.NewReader(`table inet upstream {
		chain inbound {
			type filter hook prerouting priority -150; policy accept;
			iifname "wan0" udp dport 51820 drop
		}
	}`)
	if out, err := block.CombinedOutput(); err != nil {
		t.Fatalf("install the upstream drop: %v: %s", err, out)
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
	go control.Run(ctx)
	ids := []string{"a", "b"}
	grants := make([]chan *agentv1.MeshPathProbeConfig, 2)
	reports := make([]*agentv1.MeshReport, 2)
	publish := make([]func(*agentv1.MeshReport), 2)
	for i, id := range ids {
		server := store.Server{ID: id, Name: id, CertSerial: id}
		if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, server) }); err != nil {
			t.Fatal(err)
		}
		hub.Joined(server)
		inventory := &v1.ServerInventory{}
		if i == 1 {
			inventory.Addresses = []string{wan[i]}
		}
		detach, err := hub.Attach(ctx, server, inventory, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(detach)
		grants[i] = make(chan *agentv1.MeshPathProbeConfig, 1)
		publish[i] = control.Connect(ctx, id, func(d *agentv1.MeshDesired) error {
			if cfg := d.GetPathProbes(); cfg != nil {
				select {
				case grants[i] <- cfg:
				default:
				}
			}
			return nil
		})
		reports[i] = &agentv1.MeshReport{
			PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), SupportsPathProbes: true, TailscaleAddresses: []string{tail[i]},
		}
		publish[i](reports[i])
	}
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
		publish[i](report)
	}
	status, err := control.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := status.GetServers()[0]
	peer := row.GetPeers()[0]
	if row.GetState() != "not_joined" || row.GetAction().GetKind() != "use_tailscale" || peer.GetPlannedPath() != paths.PathTailscale ||
		!slices.ContainsFunc(peer.GetTests(), func(test *v1.ServerMeshPathTest) bool {
			return test.GetKind() == paths.PathIPv4 && test.GetOutcome() == paths.ProbeNoAnswer
		}) {
		t.Fatalf("the public drop and working tailnet were not reflected in status: %v", row)
	}
	plan, err := control.Plan(ctx, &v1.PlanServerMeshRequest{}, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
	if err != nil || !slices.ContainsFunc(plan.Notes, func(n revision.Note) bool {
		return n.Reason == "mesh_pair_path" && strings.Contains(n.Message, "will use Tailscale") && strings.Contains(n.Message, "no answer")
	}) {
		t.Fatalf("the plan did not select the verified tailnet route: %v, %v", plan, err)
	}
}
