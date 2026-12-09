// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	"github.com/vishvananda/netlink"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// shadowRecoveryCase drives one agent's end of a shadow proof inside a
// stand-in host namespace (#1031).
type shadowRecoveryCase struct {
	Mode     string // "table", "admit", "proof" or "cancel"
	Self     int
	Dir      string
	Prepared *agentv1.MeshDesired
}

type shadowRecoveryResult struct {
	Passed  bool
	Problem string
	Moved   []string
	Port    int
	// Open says the shadow's UDP port was still listed right after Close.
	Open bool
	// Started is each production peer's endpoint, by public key, when the
	// proof started; Ended is how long the proof ran. No commit happens
	// while this helper runs.
	Started map[string]string
	Ended   time.Duration
	// Conclusive is the proof's verdict flag; ZoneFlows counts conntrack
	// flows left in the shadow zone after the proof's cleanup.
	Conclusive bool
	ZoneFlows  int
}

// The fixture's packet filter, one statement a line as nft requires.
const (
	recoveryFixtureReset = "table inet recovery_fixture {}\ndelete table inet recovery_fixture\n"
	recoveryFixtureDrop  = `table inet recovery_fixture {
	chain input {
		type filter hook prerouting priority -350; policy accept;
		%s drop
	}
}
`
)

// TestMeshShadowRecoveryHelper runs inside a stand-in host namespace.
func TestMeshShadowRecoveryHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_SHADOW_RECOVERY")
	if raw == "" {
		t.Skip("started by TestMeshShadowRecoveryOnRealKernel")
	}
	var c shadowRecoveryCase
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	m := &Manager{Tools: &hosttool.Runner{}}
	if err := m.loadPathRules(t.Context(), []string{"ipv4"}, pathLease); err != nil {
		t.Fatal(err)
	}
	// The fallback load leaves the shadow sets out; the proof needs them.
	if out, err := exec.Command("nft", "list", "set", "inet", "dockwell_mesh_probe", "shadow_in4").CombinedOutput(); err != nil {
		t.Fatalf("the probe table has no shadow steering: %v: %s", err, out)
	}
	if c.Mode == "table" {
		return
	}
	lease := c.Prepared.GetPathLease()
	if err := m.runNft(t.Context(), shadowAdmission(c.Prepared), false); err != nil {
		t.Fatal(err)
	}
	if c.Mode == "admit" {
		return
	}
	legs, err := parseShadowLegs(lease.GetShadowLegs(), false)
	if err != nil {
		t.Fatal(err)
	}
	private, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	tunnel, err := openShadow(legs[0].inner, legs[0].mtu, &private)
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	public := private.PublicKey()
	clear(private[:])
	own := filepath.Join(c.Dir, strconv.Itoa(c.Self))
	peer := filepath.Join(c.Dir, strconv.Itoa(1-c.Self))
	if err := os.WriteFile(own+".port", fmt.Append(nil, tunnel.ListenPort()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(own+".key", public[:], 0o600); err != nil {
		t.Fatal(err)
	}
	var far []byte
	for until := time.Now().Add(10 * time.Second); len(far) != 32; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the other end did not report its shadow key")
		}
		far, _ = os.ReadFile(peer + ".key")
	}
	if legs[0].key, err = wgtypes.NewKey(far); err != nil {
		t.Fatal(err)
	}

	// Watch every production peer's endpoint at 50 ms against where it
	// started; the proof must never move one. A sample names its peer and
	// its time from the proof's start.
	var moved atomic.Pointer[[]string]
	var starting atomic.Pointer[map[string]string]
	stop := make(chan struct{})
	watched := make(chan struct{})
	proofStart := time.Now()
	go func() {
		defer close(watched)
		var seen []string
		defer func() { moved.Store(&seen) }()
		client, err := wgctrl.New()
		if err != nil {
			seen = append(seen, "open WireGuard control: "+err.Error())
			return
		}
		defer client.Close()
		read := func() (map[string]string, error) {
			device, err := client.Device(fleet.Interface)
			if err != nil {
				return nil, err
			}
			out := make(map[string]string, len(device.Peers))
			for i := range device.Peers {
				if device.Peers[i].Endpoint != nil {
					out[device.Peers[i].PublicKey.String()] = device.Peers[i].Endpoint.String()
				}
			}
			return out, nil
		}
		start, err := read()
		if err != nil {
			seen = append(seen, "read the production device: "+err.Error())
			return
		}
		starting.Store(&start)
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			now, err := read()
			at := time.Since(proofStart).Round(time.Millisecond)
			if err != nil {
				seen = append(seen, fmt.Sprintf("+%s: %v", at, err))
				continue
			}
			for key, endpoint := range now {
				if endpoint != start[key] {
					seen = append(seen, fmt.Sprintf("+%s: peer %s at %s, started at %s", at, key[:8], endpoint, start[key]))
				}
			}
		}
	}()

	proof := &shadowProof{lease: lease.GetId(), tunnel: tunnel, cancel: make(chan struct{})}
	if c.Mode == "cancel" {
		// A removal or withdrawn approval: the next policy closes the shadow
		// and reloads the settled firewall without the candidate admission.
		time.AfterFunc(5*time.Second, func() {
			close(proof.cancel)
			_ = tunnel.Close()
			// A reload for the next policy carries no candidate admission.
			_ = m.runNft(context.Background(), "flush set "+table+" trial_allow4\nflush set "+table+" trial_allow6\n", false)
		})
	}
	started := time.Now()
	passed, conclusive, proofErr := m.proveShadow(t.Context(), proof, legs, started, started.Add(shadowLifetime))
	m.steering.Store(nil)
	if err := m.runNft(t.Context(), shadowSteerClear(), false); err != nil {
		t.Fatal(err)
	}
	if err := clearShadowConntrack(); err != nil {
		t.Fatal(err)
	}
	flows, err := netlink.ConntrackTableList(netlink.ConntrackTable, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}
	zoneFlows := 0
	for _, flow := range flows {
		if flow.Zone == shadowZone {
			zoneFlows++
		}
	}
	close(stop)
	<-watched
	result := shadowRecoveryResult{
		Passed: passed && proofErr == nil, Moved: *moved.Load(), Port: tunnel.ListenPort(), Ended: time.Since(proofStart),
		Conclusive: conclusive, ZoneFlows: zoneFlows,
	}
	if start := starting.Load(); start != nil {
		result.Started = *start
	}
	if proofErr != nil {
		listed, _ := exec.Command("nft", "list", "table", "inet", "dockwell_mesh_probe").CombinedOutput()
		tracked, trackErr := exec.Command("conntrack", "-L", "-w", strconv.Itoa(shadowZone)).CombinedOutput()
		if trackErr != nil {
			tracked = fmt.Appendf(tracked, " (%v)", trackErr)
		}
		result.Problem = proofErr.Error() + "\nprobe table after the proof:\n" + string(listed) + "\nshadow zone conntrack:\n" + string(tracked)
	}
	if err := tunnel.Close(); err != nil {
		t.Fatal(err)
	}
	listed, err := exec.Command("ss", "-H", "-u", "-a", "-n").Output()
	if err != nil {
		t.Fatal(err)
	}
	result.Open = shadowHasPort(listed, result.Port)
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		t.Fatal(err)
	}
}

func shadowRecoveryHelper(ctx context.Context, t *testing.T, ns, exe string, c shadowRecoveryCase) *exec.Cmd {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, exe, "-test.run=^TestMeshShadowRecoveryHelper$", "-test.v")
	cmd.Env = append(os.Environ(), "DOCKWELL_SHADOW_RECOVERY="+string(raw), "GORACE=atexit_sleep_ms=0")
	return cmd
}

// TestMeshShadowRecoveryOnRealKernel is #1031's tests 1, 2, 3 and 7 on two
// stand-in hosts with a production tunnel carrying TCP: a pass, WireGuard
// dropped both ways, each way and at full size only while padded probes
// pass, an agent SIGKILLed mid-proof, and a lease withdrawn mid-proof. Each
// leaves the host as it found it, and none moves the production endpoint
// or stalls TCP.
func TestMeshShadowRecoveryOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	ns, keys, _, active, exe := mixedUnderlays(ctx, t)
	ns = ns[:2]
	candidates := []string{"198.51.100.11", "198.51.100.12"}
	for i, raw := range candidates {
		meshTrialCommand(ctx, t, ns[i], "ip", "address", "add", raw+"/24", "dev", "wan0")
		meshTrialCommand(ctx, t, ns[i], "ip", "route", "add", candidates[1-i]+"/32", "dev", "wan0", "src", raw)
		pub := keys[i].PublicKey()
		active[i].PublicKey = pub[:]
	}
	for i := range ns {
		cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{Desired: active[i], Key: keys[i], EchoPort: handoffEchoPort})
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("install production mesh in %s: %v: %s", ns[i], err, out)
		}
		if out, err := shadowRecoveryHelper(ctx, t, ns[i], exe, shadowRecoveryCase{Mode: "table"}).CombinedOutput(); err != nil {
			t.Fatalf("load the probe table in %s: %v: %s", ns[i], err, out)
		}
	}
	for _, name := range ns {
		fd, err := unix.Open("/run/netns/"+name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(fd) })
		watchShadowLinks(t, name, fd, func(l netlink.Link) bool {
			n := l.Attrs().Name
			return n == "lo" || n == "wan0" || n == "tailscale0" || n == fleet.Interface
		})
	}
	watchShadowLinks(t, "the test's own namespace", -1, func(l netlink.Link) bool {
		return l.Type() != "wireguard" && !strings.HasPrefix(l.Attrs().Name, shadowInterface)
	})

	tcpDir := t.TempDir()
	var tcp []*exec.Cmd
	for i, role := range []string{"client", "server"} {
		cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{TCP: role, Self: tcpDir, Peer: strings.TrimSuffix(active[1].GetAddress(), "/32")})
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		tcp = append(tcp, cmd)
	}
	defer func() {
		cancel()
		for _, cmd := range tcp {
			_ = cmd.Wait()
		}
	}()
	progress := func() tcpProgress {
		var row tcpProgress
		if raw, err := os.ReadFile(filepath.Join(tcpDir, "count")); err == nil {
			_ = json.Unmarshal(raw, &row)
		}
		return row
	}
	for until := time.Now().Add(12 * time.Second); progress().Received < 3; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("TCP over the production tunnel did not start")
		}
	}
	// Settle conntrack and neighbor state before the baselines.
	assertTrialOuterProof(ctx, t, ns, exe, candidates)
	baseline := [2]string{trialHostSnapshot(ctx, t, ns[0]), trialHostSnapshot(ctx, t, ns[1])}

	prepare := func(i int, id string, expires time.Time) *agentv1.MeshDesired {
		prepared := makeTrial(active[i], active[i].GetPeers()[0], id, net.JoinHostPort(candidates[1-i], "51820"), "", fleet.PathMTUIPv4, i == 0)
		lease := prepared.GetPathLease()
		lease.Shadow, lease.ExpiresUnix = true, expires.Unix()
		inner := []string{"192.0.2.1", "192.0.2.2"}
		lease.ShadowLegs = []*agentv1.MeshShadowLeg{{
			ServerId: ns[1-i], Remote: net.JoinHostPort(candidates[1-i], "51820"), Local: net.JoinHostPort(candidates[i], "51820"),
			Address: inner[i], PeerAddress: inner[1-i], Mtu: fleet.PathMTUIPv4, Initiate: i == 0,
		}}
		return prepared
	}
	run := func(t *testing.T, mode string, kill int, expires time.Duration, check func(*testing.T)) [2]shadowRecoveryResult {
		t.Helper()
		dir := t.TempDir()
		until := time.Now().Add(expires)
		var cmds [2]*exec.Cmd
		var out [2]bytes.Buffer
		for i := range ns {
			cmds[i] = shadowRecoveryHelper(ctx, t, ns[i], exe, shadowRecoveryCase{
				Mode: mode, Self: i, Dir: dir, Prepared: prepare(i, t.Name(), until),
			})
			cmds[i].Stdout, cmds[i].Stderr = &out[i], &out[i]
			if err := cmds[i].Start(); err != nil {
				t.Fatal(err)
			}
		}
		before := progress()
		var results [2]shadowRecoveryResult
		if kill >= 0 {
			portFile := filepath.Join(dir, strconv.Itoa(kill)+".port")
			var port int
			for deadline := time.Now().Add(10 * time.Second); port == 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the helper in %s never opened its shadow: %s", ns[kill], &out[kill])
				}
				if raw, err := os.ReadFile(portFile); err == nil {
					_, _ = fmt.Sscan(string(raw), &port)
				}
			}
			time.Sleep(6 * time.Second) // mid-proof: handshaken and echoing
			killed := time.Now()
			if err := cmds[kill].Process.Signal(syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			_ = cmds[kill].Wait()
			gone := false
			for time.Since(killed) < time.Second {
				if !shadowHasPort(meshTrialCommand(ctx, t, ns[kill], "ss", "-H", "-u", "-a", "-n"), port) {
					gone = true
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !gone {
				t.Fatalf("UDP %d in %s outlived the SIGKILLed agent by a second", port, ns[kill])
			}
			t.Logf("UDP %d in %s closed %s after SIGKILL", port, ns[kill], time.Since(killed).Round(time.Millisecond))
			for time.Since(killed) < shadowSteerTime+500*time.Millisecond {
				time.Sleep(50 * time.Millisecond)
			}
			for _, set := range []string{"shadow_in4", "shadow_port4", "shadow_out4_51820"} {
				kind := "set"
				if strings.Contains(set, "port") {
					kind = "map"
				}
				if listed := meshTrialCommand(ctx, t, ns[kill], "nft", "list", kind, "inet", "dockwell_mesh_probe", set); bytes.Contains(listed, []byte("198.51.100")) {
					t.Fatalf("steering outlived the SIGKILLed agent by 4 s: %s", listed)
				}
			}
		}
		for i, cmd := range cmds {
			if i == kill {
				continue
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("the proof in %s: %v: %s", ns[i], err, &out[i])
			}
			text := out[i].String()
			start := strings.Index(text, "{\"Passed\"")
			if start < 0 || json.Unmarshal([]byte(text[start:strings.Index(text[start:], "\n")+start]), &results[i]) != nil {
				t.Fatalf("no result from %s: %s", ns[i], text)
			}
			if results[i].ZoneFlows != 0 {
				t.Fatalf("%d flows stayed in conntrack zone %d in %s after the proof", results[i].ZoneFlows, shadowZone, ns[i])
			}
			if results[i].Open {
				t.Fatalf("UDP %d stayed open in %s after the shadow closed", results[i].Port, ns[i])
			}
			if len(results[i].Moved) != 0 {
				t.Fatalf("the proof moved %s's production endpoint. It started at %v; the proof ran %s and no commit happened in it; samples:\n%s",
					ns[i], results[i].Started, results[i].Ended.Round(time.Millisecond), strings.Join(results[i].Moved, "\n"))
			}
			t.Logf("%s: passed %v, %s", ns[i], results[i].Passed, results[i].Problem)
		}
		if after := progress(); after.Received <= before.Received || after.MaxStall >= time.Second {
			t.Fatalf("TCP over the production tunnel stalled: %+v then %+v", before, after)
		}
		if check != nil {
			check(t)
		}
		// Admission ends with the lease. The probe table goes at stream close,
		// as shipped; until then it holds no steering element. Then the host
		// is as it was.
		time.Sleep(time.Until(until.Add(time.Second)))
		for i := range ns {
			listed := meshTrialCommand(ctx, t, ns[i], "nft", "list", "table", "inet", "dockwell_mesh_probe")
			if bytes.Contains(listed, []byte("198.51.100")) || bytes.Contains(listed, []byte("192.0.2.")) {
				t.Fatalf("steering outlived the proof in %s: %s", ns[i], listed)
			}
			pathNamespaceNFT(ctx, t, ns[i], "delete table inet dockwell_mesh_probe")
			// A drop case's own fixture isn't part of the host.
			pathNamespaceNFT(ctx, t, ns[i], recoveryFixtureReset)
			if got := trialHostSnapshot(ctx, t, ns[i]); got != baseline[i] {
				t.Fatalf("%s changed:\nbefore:\n%s\nafter:\n%s", ns[i], baseline[i], got)
			}
		}
		return results
	}
	dropWireGuard := func(t *testing.T, ends [2]bool, larger int) {
		t.Helper()
		for i := range ns {
			rule := fmt.Sprintf("ip daddr %s udp dport 51820 @th,64,32 != 0x44575032", candidates[i])
			if larger > 0 {
				rule += fmt.Sprintf(" udp length > %d", larger)
			}
			script := recoveryFixtureReset
			if ends[i] {
				script += fmt.Sprintf(recoveryFixtureDrop, rule)
			}
			pathNamespaceNFT(ctx, t, ns[i], script)
		}
		t.Cleanup(func() {
			for i := range ns {
				pathNamespaceNFT(ctx, t, ns[i], recoveryFixtureReset)
			}
		})
		assertTrialOuterProof(ctx, t, ns, exe, candidates)
	}

	t.Run("pass", func(t *testing.T) {
		for i, r := range run(t, "proof", -1, 37*time.Second, nil) {
			if !r.Passed {
				t.Fatalf("the shadow proof failed in %s: %s", ns[i], r.Problem)
			}
		}
	})
	// The first proof's flows must not block a second on the same tuple.
	t.Run("pass again on the same tuple", func(t *testing.T) {
		for i, r := range run(t, "proof", -1, 37*time.Second, nil) {
			if !r.Passed {
				t.Fatalf("a second proof on the same tuple failed in %s: %s", ns[i], r.Problem)
			}
		}
	})
	for _, c := range []struct {
		name   string
		ends   [2]bool
		larger int
	}{
		{"WireGuard dropped both ways", [2]bool{true, true}, 0},
		{"WireGuard dropped forward", [2]bool{false, true}, 0},
		{"WireGuard dropped reverse", [2]bool{true, false}, 0},
		{"full size dropped", [2]bool{true, true}, 1300},
	} {
		t.Run(c.name, func(t *testing.T) {
			dropWireGuard(t, c.ends, c.larger)
			for i, r := range run(t, "proof", -1, 12*time.Second, nil) {
				if r.Passed {
					t.Fatalf("the shadow proof passed in %s with WireGuard dropped", ns[i])
				}
				// Small packets pass, so the handshake does, and the echoes fail with a verdict.
				if c.larger > 0 && (!r.Conclusive || !strings.Contains(r.Problem, "shadow echoes")) {
					t.Fatalf("full-size drops in %s didn't fail on the echoes after a handshake: %s", ns[i], r.Problem)
				}
			}
		})
	}
	t.Run("agent killed mid-proof", func(t *testing.T) {
		r := run(t, "proof", 0, 12*time.Second, nil)[1]
		if r.Passed {
			t.Fatal("the far end passed although its peer died mid-proof")
		}
		if !r.Conclusive || !strings.Contains(r.Problem, "shadow echoes") {
			t.Fatalf("the kill didn't land after the handshake: %s", r.Problem)
		}
	})
	t.Run("withdrawn mid-proof", func(t *testing.T) {
		results := run(t, "cancel", -1, 20*time.Second, func(t *testing.T) {
			for i := range ns {
				allowed := meshTrialCommand(ctx, t, ns[i], "nft", "list", "set", "inet", "dockwell_mesh", "trial_allow4")
				if bytes.Contains(allowed, []byte(candidates[1-i])) {
					t.Fatalf("a withdrawn lease kept its candidate admission in %s: %s", ns[i], allowed)
				}
			}
		})
		for i, r := range results {
			if r.Passed {
				t.Fatalf("a withdrawn proof passed in %s", ns[i])
			}
			if r.Problem == "" || strings.Contains(r.Problem, "handshake") {
				t.Fatalf("the withdrawal in %s didn't land after the handshake: %s", ns[i], r.Problem)
			}
		}
	})

	// Test 4: after a pass, the move. Each end admits both paths before either
	// endpoint is written; the first mover writes its endpoint and has no
	// agent left (this stand installs and exits), and the follower writes its
	// own 2 s later. TCP on the production tunnel never stalls a second.
	//
	// The old path stays admitted through the move, so WireGuard can roam an
	// end back to it: a packet the follower sent on the old path just after
	// the first mover's commit roams the first mover back, and its next
	// packet roams the follower back too (#1135). The controller pins the
	// moved endpoint for that, with a lease that ends the overlap, and the
	// agent writes the pinned endpoint back on every echo and repair tick.
	// The commit here is that policy, and the test waits on each end's own
	// report, as the controller does, before it reads the kernel.
	t.Run("move with a 2 s stagger", func(t *testing.T) {
		until := time.Now().Add(30 * time.Second)
		for i := range ns {
			cmd := shadowRecoveryHelper(ctx, t, ns[i], exe, shadowRecoveryCase{Mode: "admit", Self: i, Prepared: prepare(i, t.Name(), until)})
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("prepare admission in %s: %v: %s", ns[i], err, out)
			}
		}
		before := progress()
		var committed [2]*agentv1.MeshDesired
		returned := [2]string{net.JoinHostPort(candidates[1], "51820"), net.JoinHostPort(candidates[0], "51820")}
		for i := range ns {
			committed[i] = returnedPolicy(active[i], candidates[1-i], until)
			cmd := pathNamespaceHelper(ctx, t, ns[i], exe, pathNamespaceCase{Desired: committed[i], Previous: active[i], Key: keys[i], EchoPort: handoffEchoPort})
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("commit the return in %s: %v: %s", ns[i], err, out)
			}
			if i == 0 {
				time.Sleep(2 * time.Second)
			}
		}
		// Before any agent writes a pin back: both ends on the old path here
		// is WireGuard's roam back, not a slow commit.
		t.Logf("right after both commits: %s at %v, %s at %v", ns[0], trialEndpoints(ctx, t, ns[0], exe, fleet.Interface),
			ns[1], trialEndpoints(ctx, t, ns[1], exe, fleet.Interface))
		var reports []string
		for deadline := time.Now().Add(15 * time.Second); ; {
			health := readPathKernelHealth(ctx, t, exe, ns, committed[:])
			settled := true
			var report []string
			for i := range ns {
				row := health[i].Peers[0]
				settled = settled && row.GetObservedEndpoint() == returned[i] && row.GetProbePassed() && row.GetProbeEndpoint() == returned[i]
				report = append(report, fmt.Sprintf("%s observed %s, echo passed %v on %q", ns[i], row.GetObservedEndpoint(), row.GetProbePassed(), row.GetProbeEndpoint()))
			}
			reports = append(reports, strings.Join(report, "; "))
			if settled {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the agents did not report the returned path within 15 s; reports:\n%s", strings.Join(reports, "\n"))
			}
		}
		if len(reports) > 1 {
			t.Logf("the agents reported the returned path after %d reads; before it:\n%s", len(reports), strings.Join(reports[:len(reports)-1], "\n"))
		}
		for deadline := time.Now().Add(5 * time.Second); progress().Received <= before.Received+3; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("TCP did not continue after the move: %+v then %+v", before, progress())
			}
		}
		if after := progress(); after.MaxStall >= time.Second {
			t.Fatalf("TCP stalled %s across the staggered move", after.MaxStall)
		}
		// ns[0] also keeps its unrelated Tailscale peer in the third namespace;
		// only the moved pair's endpoints change.
		for i := range ns {
			got := trialEndpoints(ctx, t, ns[i], exe, fleet.Interface)
			if !slices.Contains(got, returned[i]) || slices.Contains(got, active[i].GetPeers()[0].GetEndpoint()) {
				t.Fatalf("%s did not settle on the returned path: %v (previous %s)", ns[i], got, active[i].GetPeers()[0].GetEndpoint())
			}
		}
	})
}

// returnedPolicy is the policy the controller sends for a return to the
// candidate path while the old path's ingress is kept: the moved peer's
// endpoint is the candidate, the old outer address stays admitted, the
// endpoint is pinned against roaming, and an ID-less lease until expires
// settles on the candidate alone.
func returnedPolicy(active *agentv1.MeshDesired, candidate string, expires time.Time) *agentv1.MeshDesired {
	settled := proto.CloneOf(active)
	peer := settled.GetPeers()[0]
	peer.Endpoint, peer.OuterAddress = net.JoinHostPort(candidate, "51820"), candidate
	committed := proto.CloneOf(settled)
	moved := committed.GetPeers()[0]
	moved.AlternateOuterAddresses = []string{active.GetPeers()[0].GetOuterAddress()}
	moved.PinEndpoint = true
	committed.PathLease = &agentv1.MeshPathLease{ExpiresUnix: expires.Unix(), Settled: settled}
	return committed
}

// The stand's return is a policy the agent writes the pinned endpoint back
// for while the overlap lasts, and leaves to roam once the lease settles it.
func TestReturnedPolicyPinsTheMovedEndpoint(t *testing.T) {
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	public := key.PublicKey()
	active := &agentv1.MeshDesired{Peers: []*agentv1.MeshPeer{{
		ServerId: "b", PublicKey: public[:], Endpoint: "198.51.100.2:51820", OuterAddress: "198.51.100.2",
	}}}
	now := time.Now()
	committed := returnedPolicy(active, "198.51.100.12", now.Add(30*time.Second))
	moved := committed.GetPeers()[0]
	if moved.GetEndpoint() != "198.51.100.12:51820" || !slices.Equal(moved.GetAlternateOuterAddresses(), []string{"198.51.100.2"}) || !moved.GetPinEndpoint() {
		t.Fatalf("the returned peer: %v", moved)
	}
	if committed.GetPathLease().GetId() != "" || settledPolicy(committed, now) != committed {
		t.Fatalf("the agent would not keep the overlap: %v", committed.GetPathLease())
	}
	// Traffic on the old path roamed the peer back.
	roamed := &wgtypes.Device{Peers: []wgtypes.Peer{{PublicKey: public, Endpoint: &net.UDPAddr{IP: net.ParseIP("198.51.100.2"), Port: 51820}}}}
	updates := roamedEndpointUpdates(roamed, committed.GetPeers())
	if len(updates) != 1 || updates[0].Endpoint.String() != "198.51.100.12:51820" {
		t.Fatalf("the agent would not write the pin back: %v", updates)
	}
	settled := settledPolicy(committed, now.Add(31*time.Second))
	if settled != committed.GetPathLease().GetSettled() || len(roamedEndpointUpdates(roamed, settled.GetPeers())) != 0 ||
		settled.GetPeers()[0].GetEndpoint() != "198.51.100.12:51820" || len(settled.GetPeers()[0].GetAlternateOuterAddresses()) != 0 {
		t.Fatalf("the settled policy: %v", settled)
	}
	if active.GetPeers()[0].GetEndpoint() != "198.51.100.2:51820" {
		t.Fatalf("returnedPolicy changed the active policy: %v", active)
	}
}
