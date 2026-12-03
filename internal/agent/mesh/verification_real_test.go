// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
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
		if err := configureKernel(leased, &key); err != nil {
			t.Fatal(err)
		}
	}
	install()
	if err := m.prepareVerification(ctx, lease); err != nil {
		t.Fatalf("the live trial could not retain its own addresses: %v", err)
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
