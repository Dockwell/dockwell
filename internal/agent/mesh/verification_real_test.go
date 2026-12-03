// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// Runs inside the private namespace of the real-kernel lease expiry test.
func checkVerificationResources(t *testing.T, m *Manager) {
	t.Helper()
	ctx := t.Context()
	m.Dir = t.TempDir()
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	peerKey, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := peerKey.PublicKey()
	lease := &agentv1.MeshPathLease{
		Id: "test", ExpiresUnix: time.Now().Add(time.Minute).Unix(), VerifyAddress: "10.127.192.1/32",
		VerifyPrivateKey: key[:],
		VerifyPeers:      []*agentv1.MeshPathVerificationPeer{{PublicKey: pub[:], Endpoint: "192.0.2.1:51820", EchoAddress: "10.127.193.2/32", Mtu: fleet.PathMTUIPv4}},
	}
	for _, port := range []int{verificationPort, verificationRelayPort} {
		policy := proto.CloneOf(lease)
		if port == verificationRelayPort {
			policy.VerifyTransit = &agentv1.MeshTransit{
				Address: "10.127.194.1/32",
				Peers:   []*agentv1.MeshPeer{{PublicKey: pub[:], Endpoint: "192.0.2.1:51821", Address: "10.127.194.3/32", KeepAlive: true}},
			}
		}
		checkIncumbentTrialPort(t, m, policy, port)
	}

	loopback, err := netlink.LinkByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	host, addrErr := netlink.ParseAddr(lease.GetVerifyAddress())
	if addrErr != nil {
		t.Fatal(addrErr)
	}
	if err := netlink.AddrAdd(loopback, host); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareVerification(ctx, lease); err == nil || !strings.Contains(err.Error(), "overlaps host address") {
		t.Fatalf("the trial took a host address: %v", err)
	}
	if err := netlink.AddrDel(loopback, host); err != nil {
		t.Fatal(err)
	}
	_, remote, err := net.ParseCIDR(lease.GetVerifyPeers()[0].GetEchoAddress())
	if err != nil {
		t.Fatal(err)
	}
	foreign := netlink.Route{LinkIndex: loopback.Attrs().Index, Dst: remote, Scope: netlink.SCOPE_LINK}
	if err := netlink.RouteAdd(&foreign); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareVerification(ctx, lease); err == nil || !strings.Contains(err.Error(), "overlaps host route") {
		t.Fatalf("the trial took a host route: %v", err)
	}
	if err := netlink.RouteDel(&foreign); err != nil {
		t.Fatalf("the host route disappeared: %v", err)
	}

	foreign.Table = 10001
	if err := netlink.RouteAdd(&foreign); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareVerification(ctx, lease); err != nil {
		t.Fatalf("a route in an unused table blocked the trial: %v", err)
	}
	if err := m.clearVerification(ctx); err != nil {
		t.Fatal(err)
	}
	if err := netlink.RouteDel(&foreign); err != nil {
		t.Fatalf("the unused-table route disappeared: %v", err)
	}

	const interrupted = "dwt012345abcdef"
	if err := writeFile(m.file(trialLinks[0].intent), []byte(interrupted)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{interrupted, verificationRelay} {
		if err := netlink.LinkAdd(&netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: name}, LinkType: "wireguard"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeFile(m.file("desired.pb"), []byte{0xff}); err != nil {
		t.Fatal(err)
	}
	if err := m.Restore(ctx); err == nil {
		t.Fatal("expected the corrupt checkpoint to be reported")
	}
	if _, err := netlink.LinkByName(interrupted); !errors.As(err, &netlink.LinkNotFoundError{}) {
		t.Fatalf("the unaliased link survived restart: %v", err)
	}
	if _, err := netlink.LinkByName(verificationRelay); err != nil {
		t.Fatalf("the foreign WireGuard link was removed: %v", err)
	}
	if err := os.Remove(m.file("desired.pb")); err != nil {
		t.Fatal(err)
	}

	settled := &agentv1.MeshDesired{Address: "10.111.255.1/32", ListenPort: fleet.Port}
	leased := proto.CloneOf(settled)
	lease.Settled = settled
	leased.PathLease = lease
	lease.EchoReceiverAddress = "10.127.193.1/32"
	lease.EchoReceivers = []*agentv1.MeshPeer{{PublicKey: pub[:], Address: "10.127.192.2/32", RouteMtu: fleet.PathMTUIPv4}}
	install := func() {
		t.Helper()
		if err := m.prepareVerification(ctx, lease); err != nil {
			t.Fatal(err)
		}
		if err := m.runNft(ctx, firewall(leased, nil, true, ingressSockets{}, nil), false); err != nil {
			t.Fatal(err)
		}
		if err := m.configureKernelFrom(leased, nil, &key); err != nil {
			t.Fatal(err)
		}
	}
	install()
	if err := m.prepareVerification(ctx, lease); err != nil {
		t.Fatalf("the live trial could not retain its own addresses: %v", err)
	}
	client, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	dev, err := client.Device(verificationLink)
	client.Close()
	if err != nil || dev.FirewallMark != 0 {
		t.Fatalf("the trial UDP socket changes host routing: %v %v", dev, err)
	}
	// A crash can leave the link, real-listener peer and nft rules in
	// place with no readable production policy.
	if err := m.Restore(ctx); err != nil {
		t.Fatal(err)
	}
	assertVerificationClosed(t, m, lease)

	install()
	lease.ExpiresUnix = time.Now().Add(-time.Second).Unix()
	m.desired, m.running, m.key = leased, true, key
	m.repair(ctx)
	if !m.running || m.desired.GetPathLease() != nil {
		t.Fatalf("the trial did not expire with Docker unavailable: %s", m.probeProblem)
	}
	assertVerificationClosed(t, m, lease)
	checkWithdrawalAndBadTrialJournal(t, m, key, lease)
}

func checkWithdrawalAndBadTrialJournal(t *testing.T, m *Manager, key wgtypes.Key, trial *agentv1.MeshPathLease) {
	t.Helper()
	ctx := t.Context()
	engine := dockertest.New(t)
	engine.APIVersion, engine.EngineVersion = "1.50", "28.2.0"
	m.Docker = engine.Client()
	result, err := m.iptablesCommand(ctx, iptables, "-N", "DOCKER-USER")
	if err != nil || result.Code != 0 {
		t.Fatalf("create the namespace's Docker forwarding chain: %v %v", err, result)
	}
	scope := id.New(id.Environment)
	const local, remote = "10.112.0.0/26", "10.112.16.64/26"
	engine.AddNetwork(docker.Network{
		Name: "mesh-test", Driver: "bridge",
		Labels: map[string]string{labelSubnet: local, labelScope: scope},
		IPAM:   docker.IPAM{Config: []docker.IPAMConfig{{Subnet: local}}},
	})
	other, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	public, peer := key.PublicKey(), other.PublicKey()
	active := &agentv1.MeshDesired{
		PublicKey: public[:], Address: "10.111.255.1/32", ListenPort: fleet.Port, Generation: 8,
		ContainerBlock: "10.112.0.0/20", OverlayRange: fleet.DefaultOverlay, ContainerPool: fleet.DefaultPool,
		Peers: []*agentv1.MeshPeer{{
			ServerId: "second", PublicKey: peer[:], Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20",
			Networks: []*agentv1.MeshNetwork{{Scope: scope, Subnet: remote}},
		}},
	}
	if err := m.Apply(ctx, active); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.lastFirewall, remote) {
		t.Fatal("fixture did not install the admission it is about to withdraw")
	}
	next := proto.CloneOf(active)
	next.Generation++
	next.Peers[0].Networks = nil
	leased := proto.CloneOf(next)
	leased.PathLease = proto.CloneOf(trial)
	leased.PathLease.ExpiresUnix = time.Now().Add(time.Minute).Unix()
	leased.PathLease.Settled = next
	incumbent, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: verificationPort})
	if err != nil {
		t.Fatal(err)
	}
	defer incumbent.Close()
	if err := m.Apply(ctx, leased); err == nil || !errors.As(err, new(*trialPortInUse)) {
		t.Fatalf("expected an occupied trial port: %v", err)
	}
	if !m.running || !proto.Equal(m.desired, next) || strings.Contains(m.lastFirewall, remote) ||
		!bytes.Equal(m.applied, fleet.PolicyDigest(next)) || m.blockedTrialPort != verificationPort {
		t.Fatalf("the port conflict prevented the settled withdrawal: %s", m.lastFirewall)
	}
	if err := incumbent.Close(); err != nil {
		t.Fatal(err)
	}

	// A competing route can even share the old protocol, prefix and link.
	// The exact journal identity is the one thing that authorizes deletion.
	if err := m.Apply(ctx, leased); err != nil {
		t.Fatal(err)
	}
	installed, err := m.readTrialRoutes()
	if err != nil {
		t.Fatal(err)
	}
	link, err := ownedLink()
	if err != nil {
		t.Fatal(err)
	}
	var foreign netlink.Route
	for i := range installed.routes {
		if route := &installed.routes[i]; route.LinkIndex == link.Attrs().Index {
			foreign = *route
			foreign.Priority--
			break
		}
	}
	if foreign.Dst == nil {
		t.Fatal("fixture did not journal a trial route on the production link")
	}
	if err := netlink.RouteAdd(&foreign); err != nil {
		t.Fatal(err)
	}
	saved, err := proto.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(m.file("desired.pb"), saved); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(m.file(trialFile), []byte{0xff}); err != nil {
		t.Fatal(err)
	}
	restarted := &Manager{Dir: m.Dir, Docker: m.Docker, Tools: m.Tools, key: key}
	if err := restarted.Restore(ctx); err != nil {
		t.Fatalf("corrupt trial journal stopped the settled mesh: %v", err)
	}
	if !restarted.running || !proto.Equal(restarted.desired, next) {
		t.Fatal("the settled mesh did not recover")
	}
	if _, err := os.Stat(m.file(trialFile + ".bad")); err != nil {
		t.Fatalf("the corrupt trial journal was not quarantined: %v", err)
	}
	if err := netlink.RouteDel(&foreign); err != nil {
		t.Fatalf("the competing route disappeared: %v", err)
	}
	if remaining, err := netlink.RouteList(link, netlink.FAMILY_V4); err != nil || len(remaining) != 2 {
		t.Fatalf("trial routes survived or production routes disappeared: %v %v", remaining, err)
	}
}

func checkIncumbentTrialPort(t *testing.T, m *Manager, policy *agentv1.MeshPathLease, port int) {
	t.Helper()
	ctx := t.Context()
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	before, err := m.firewallState(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareVerification(ctx, policy); err == nil || !strings.Contains(err.Error(), "reserve WireGuard trial UDP port") {
		t.Fatalf("the trial took UDP port %d: %v", port, err)
	}
	if after, err := m.firewallState(ctx); err != nil || after != before {
		t.Fatalf("the failed port reservation changed firewall rules: %v", err)
	}
	for _, link := range trialLinks {
		if _, err := netlink.LinkByName(link.name); !errors.As(err, &netlink.LinkNotFoundError{}) {
			t.Fatalf("failed reservation left %s behind: %v", link.name, err)
		}
	}
	sender, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	if _, err := sender.Write([]byte("incumbent")); err != nil {
		t.Fatal(err)
	}
	if err := listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if n, _, err := listener.ReadFromUDP(buf); err != nil || string(buf[:n]) != "incumbent" {
		t.Fatalf("the incumbent listener lost its traffic: %v", err)
	}
}

func assertVerificationClosed(t *testing.T, m *Manager, lease *agentv1.MeshPathLease) {
	t.Helper()
	if _, err := netlink.LinkByName(verificationLink); !errors.As(err, &netlink.LinkNotFoundError{}) {
		t.Fatalf("the scratch interface survived cleanup: %v", err)
	}
	client, err := wgctrl.New()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	device, err := client.Device(fleet.Interface)
	if err != nil || len(device.Peers) != 0 {
		t.Fatalf("the trial peer survived or the production link was removed: %v %v", device, err)
	}
	link, err := ownedLink()
	if err != nil {
		t.Fatal(err)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil || len(addrs) != 1 || addrs[0].IPNet.String() != "10.111.255.1/32" {
		t.Fatalf("trial addresses survived or the production address was lost: %v %v", addrs, err)
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil || len(routes) != 0 {
		t.Fatalf("trial routes survived on the production link: %v %v", routes, err)
	}
	rules, err := m.Tools.Run(t.Context(), nftables.Tool, 5*time.Second, nil, "list", "chain", "inet", "dockwell_mesh", "trial_input")
	if err != nil || rules.Code != 0 || strings.Contains(string(rules.Out), strings.TrimSuffix(lease.GetEchoReceiverAddress(), "/32")) {
		t.Fatalf("trial firewall admissions survived cleanup: %v %s", err, rules.Out)
	}
}
