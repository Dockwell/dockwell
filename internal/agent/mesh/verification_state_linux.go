// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	verificationMark          = 0x0800
	verificationRouteProtocol = 99
	trialFile                 = "trial.pb"
)

type trialLink struct {
	name, alias, intent string
	port                int
}

var trialLinks = [...]trialLink{
	{verificationLink, verificationAlias, "trial-inner", verificationPort},
	{verificationRelay, verificationRelayAlias, "trial-outer", verificationRelayPort},
}

func trialCleanupRecord(lease *agentv1.MeshPathLease) *agentv1.MeshPathLease {
	if len(lease.GetVerifyPeers()) == 0 && len(lease.GetEchoReceivers()) == 0 &&
		len(lease.GetVerifyTransit().GetRestrictedPeers()) == 0 {
		return nil
	}
	record := &agentv1.MeshPathLease{Id: lease.GetId(), ExpiresUnix: lease.GetExpiresUnix(), EchoReceiverAddress: lease.GetEchoReceiverAddress()}
	for _, p := range lease.GetEchoReceivers() {
		record.EchoReceivers = append(record.EchoReceivers, &agentv1.MeshPeer{Address: p.GetAddress(), PublicKey: p.GetPublicKey()})
	}
	for _, p := range lease.GetVerifyTransit().GetRestrictedPeers() {
		if record.VerifyTransit == nil {
			record.VerifyTransit = &agentv1.MeshTransit{}
		}
		record.VerifyTransit.RestrictedPeers = append(record.VerifyTransit.RestrictedPeers, &agentv1.MeshPeer{Address: p.GetAddress(), PublicKey: p.GetPublicKey()})
	}
	return record
}

func (m *Manager) readTrial() (*agentv1.MeshPathLease, error) {
	body, err := m.readFile(trialFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var record agentv1.MeshPathLease
	if err := proto.Unmarshal(body, &record); err != nil {
		return nil, err
	}
	return &record, nil
}

// Journal a random creation name before LinkAdd. Creation under that name
// makes even an unaliased link identifiable after a crash. The public names
// are used only once the alias marks the link as ours.
func (m *Manager) createTrialLink(spec trialLink) (netlink.Link, error) {
	var token [6]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	name := "dwt" + hex.EncodeToString(token[:])
	if _, err := netlink.LinkByName(name); !errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil, errors.New("can't reserve a new WireGuard trial interface name")
	}
	if err := writeFile(m.file(spec.intent), []byte(name)); err != nil {
		return nil, err
	}
	if err := netlink.LinkAdd(&netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: name}, LinkType: "wireguard"}); err != nil {
		if errors.Is(err, unix.EEXIST) {
			err = errors.Join(err, os.Remove(m.file(spec.intent)))
		}
		return nil, err
	}
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, err
	}
	if err := netlink.LinkSetAlias(link, spec.alias); err != nil {
		return nil, err
	}
	if err := netlink.LinkSetName(link, spec.name); err != nil {
		return nil, err
	}
	return ownedMeshLink(spec.name, spec.alias)
}

func (m *Manager) reserveTrialLink(spec trialLink) error {
	link, err := ownedMeshLink(spec.name, spec.alias)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		link, err = m.createTrialLink(spec)
	}
	if err != nil {
		return err
	}
	c, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer c.Close()
	device, err := c.Device(spec.name)
	if err != nil {
		return err
	}
	mark := verificationMark
	if device.ListenPort != spec.port || device.FirewallMark != mark {
		if err := c.ConfigureDevice(spec.name, wgtypes.Config{ListenPort: &spec.port, FirewallMark: &mark}); err != nil {
			return fmt.Errorf("reserve WireGuard trial UDP port %d: %w", spec.port, err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("reserve WireGuard trial UDP port %d: %w", spec.port, err)
	}
	return nil
}

func (m *Manager) removeTrialLink(spec trialLink) error {
	err := removeVerification(spec.name, spec.alias)
	body, readErr := m.readFile(spec.intent)
	if errors.Is(readErr, os.ErrNotExist) {
		return err
	}
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	name := string(body)
	if token, decodeErr := hex.DecodeString(strings.TrimPrefix(name, "dwt")); len(name) != 15 || !strings.HasPrefix(name, "dwt") || len(token) != 6 || decodeErr != nil {
		return errors.Join(err, errors.New("invalid WireGuard trial link journal"))
	}
	link, findErr := netlink.LinkByName(name)
	switch {
	case errors.As(findErr, &netlink.LinkNotFoundError{}):
	case findErr != nil:
		err = errors.Join(err, findErr)
	case link.Type() == "wireguard" && (link.Attrs().Alias == "" || link.Attrs().Alias == spec.alias):
		err = errors.Join(err, netlink.LinkDel(link))
	}
	if err != nil {
		return err
	}
	return os.Remove(m.file(spec.intent))
}

// prepareVerification reserves the actual WireGuard sockets before the
// firewall is changed. LinkSetUp claims the UDP ports, including on a host
// where another listener can race a userspace test bind.
func (m *Manager) prepareVerification(ctx context.Context, lease *agentv1.MeshPathLease) error {
	next := trialCleanupRecord(lease)
	if m.Fake || next == nil {
		return nil
	}
	previous, err := m.readTrial()
	if err != nil {
		return err
	}
	if previous != nil && !proto.Equal(previous, next) {
		if err := m.clearVerification(ctx); err != nil {
			return err
		}
		previous = nil
	}
	if err := checkTrialAddresses(lease); err != nil {
		return err
	}
	if previous == nil {
		raw, err := proto.Marshal(next)
		if err != nil {
			return err
		}
		if err := writeFile(m.file(trialFile), raw); err != nil {
			return err
		}
	}
	if len(lease.GetVerifyPeers()) == 0 {
		return nil
	}
	err = m.reserveTrialLink(trialLinks[0])
	if err == nil && len(lease.GetVerifyTransit().GetPeers()) != 0 {
		err = m.reserveTrialLink(trialLinks[1])
	}
	if err != nil && previous == nil {
		cleanup := errors.Join(m.removeTrialLink(trialLinks[0]), m.removeTrialLink(trialLinks[1]))
		if cleanup == nil {
			cleanup = os.Remove(m.file(trialFile))
		}
		err = errors.Join(err, cleanup)
	}
	return err
}

func (m *Manager) clearVerification(ctx context.Context) error {
	if m.Fake {
		return nil
	}
	record, readErr := m.readTrial()
	haveTrial := record != nil || readErr != nil
	for _, spec := range trialLinks {
		if _, err := ownedMeshLink(spec.name, spec.alias); err == nil {
			haveTrial = true
		}
		if _, err := os.Stat(m.file(spec.intent)); err == nil {
			haveTrial = true
		}
	}
	if !haveTrial {
		return nil
	}
	var cleanup strings.Builder
	// add is idempotent, including when a trial never reached the firewall.
	fmt.Fprintf(&cleanup, "add table %s\n", table)
	for _, chain := range verificationChains {
		fmt.Fprintf(&cleanup, "add chain %s trial_%s\nflush chain %s trial_%s\n", table, chain, table, chain)
	}
	err := m.runNft(ctx, cleanup.String(), false)
	for _, spec := range trialLinks {
		err = errors.Join(err, m.removeTrialLink(spec))
	}
	if record != nil {
		err = errors.Join(err, removeTrialPeers(fleet.Interface, fleet.InterfaceAlias, record.GetEchoReceiverAddress(), record.GetEchoReceivers()),
			removeTrialPeers(fleet.TransitInterface, fleet.TransitAlias, "", record.GetVerifyTransit().GetRestrictedPeers()))
	}
	if err := errors.Join(err, readErr); err != nil {
		return err
	}
	if record != nil {
		return os.Remove(m.file(trialFile))
	}
	return nil
}

func removeTrialPeers(name, alias, local string, peers []*agentv1.MeshPeer) error {
	if len(peers) == 0 {
		return nil
	}
	link, err := ownedMeshLink(name, alias)
	if errors.As(err, &netlink.LinkNotFoundError{}) || errors.Is(err, errForeignMeshLink) {
		return nil
	}
	if err != nil {
		return err
	}
	c, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer c.Close()
	device, err := c.Device(name)
	if err != nil {
		return err
	}
	var cfg wgtypes.Config
	for _, row := range peers {
		pub, err := wgtypes.NewKey(row.GetPublicKey())
		if err != nil {
			return err
		}
		if slices.ContainsFunc(device.Peers, func(p wgtypes.Peer) bool { return p.PublicKey == pub }) {
			cfg.Peers = append(cfg.Peers, wgtypes.PeerConfig{PublicKey: pub, Remove: true})
		}
	}
	if len(cfg.Peers) != 0 {
		err = c.ConfigureDevice(name, cfg)
	}
	addrs, readErr := netlink.AddrList(link, netlink.FAMILY_V4)
	err = errors.Join(err, readErr)
	for _, addr := range addrs {
		if addr.Label == name+":t" && addr.IPNet.String() == local {
			err = errors.Join(err, netlink.AddrDel(link, &addr))
		}
	}
	routes, readErr := netlink.RouteList(link, netlink.FAMILY_V4)
	err = errors.Join(err, readErr)
	for i := range routes {
		route := &routes[i]
		if route.Dst != nil && route.Protocol == verificationRouteProtocol &&
			slices.ContainsFunc(peers, func(p *agentv1.MeshPeer) bool { return p.GetAddress() == route.Dst.String() }) {
			err = errors.Join(err, netlink.RouteDel(route))
		}
	}
	return err
}

// The verification block is reserved during enrollment, but a later host
// address, route, or policy route may have taken part of it.
func checkTrialAddresses(lease *agentv1.MeshPathLease) error {
	type use struct {
		linkIndex int
		label     string
	}
	wanted := map[netip.Prefix]use{}
	for _, item := range []struct {
		name, alias, local string
		routes             []string
	}{
		{verificationLink, verificationAlias, lease.GetVerifyAddress(), trialEchoAddresses(lease)},
		{verificationRelay, verificationRelayAlias, lease.GetVerifyTransit().GetAddress(), trialOuterAddresses(lease.GetVerifyTransit())},
		{fleet.Interface, fleet.InterfaceAlias, lease.GetEchoReceiverAddress(), trialPeerAddresses(lease.GetEchoReceivers())},
		{fleet.TransitInterface, fleet.TransitAlias, "", trialPeerAddresses(lease.GetVerifyTransit().GetRestrictedPeers())},
	} {
		index := 0
		if link, err := ownedMeshLink(item.name, item.alias); err == nil {
			index = link.Attrs().Index
		}
		for _, raw := range append(item.routes, item.local) {
			if raw == "" {
				continue
			}
			p, ok := verificationIPv4(raw)
			if !ok {
				return fmt.Errorf("invalid WireGuard trial address %q", raw)
			}
			if _, exists := wanted[p]; exists {
				return fmt.Errorf("duplicate WireGuard trial address %s", p)
			}
			expect := use{linkIndex: index}
			if raw == item.local {
				expect.label = item.name + ":t"
			}
			wanted[p] = expect
		}
	}
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.IPNet.String())
		if err != nil {
			continue
		}
		for p, expect := range wanted {
			ours := prefix == p && expect.label != "" && expect.linkIndex == addr.LinkIndex && addr.Label == expect.label
			if prefix.Overlaps(p) && !ours {
				return fmt.Errorf("WireGuard trial address %s overlaps host address %s", p, prefix)
			}
		}
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: unix.RT_TABLE_UNSPEC}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return err
	}
	for i := range routes {
		route := &routes[i]
		if route.Dst == nil {
			continue
		}
		prefix, err := netip.ParsePrefix(route.Dst.String())
		if err != nil || prefix.Bits() == 0 {
			continue
		}
		for p, expect := range wanted {
			ours := prefix == p && expect.linkIndex == route.LinkIndex &&
				(route.Protocol == verificationRouteProtocol || expect.label != "" && route.Table == unix.RT_TABLE_LOCAL)
			if prefix.Overlaps(p) && !ours {
				return fmt.Errorf("WireGuard trial address %s overlaps host route %s", p, prefix)
			}
		}
	}
	return nil
}

func trialPeerAddresses(peers []*agentv1.MeshPeer) []string {
	var addresses []string
	for _, peer := range peers {
		addresses = append(addresses, peer.GetAddress())
	}
	return addresses
}

func trialOuterAddresses(transit *agentv1.MeshTransit) []string {
	return append(trialPeerAddresses(transit.GetPeers()), transit.GetForward()...)
}

func trialEchoAddresses(lease *agentv1.MeshPathLease) []string {
	var addresses []string
	for _, peer := range lease.GetVerifyPeers() {
		addresses = append(addresses, peer.GetEchoAddress())
	}
	return addresses
}
