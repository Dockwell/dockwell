// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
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

func hasVerification(lease *agentv1.MeshPathLease) bool {
	return len(lease.GetVerifyPeers()) != 0 || len(lease.GetEchoReceivers()) != 0 ||
		len(lease.GetVerifyTransit().GetRestrictedPeers()) != 0
}

func trialCleanupRecord(lease *agentv1.MeshPathLease) *agentv1.MeshPathLease {
	if !hasVerification(lease) {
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
	if record.GetId() == "" || record.GetExpiresUnix() <= 0 {
		return nil, errors.New("invalid WireGuard trial journal")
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
	if device.ListenPort != spec.port || device.FirewallMark != 0 {
		// Clear the mark used by earlier builds. Trial routing uses host policy
		// exactly as the production WireGuard sockets do.
		mark := 0
		if err := c.ConfigureDevice(spec.name, wgtypes.Config{ListenPort: &spec.port, FirewallMark: &mark}); err != nil {
			return trialBindError(spec.port, err)
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return trialBindError(spec.port, err)
	}
	return nil
}

type trialPortInUse struct {
	port int
	err  error
}

func (e *trialPortInUse) Error() string {
	return fmt.Sprintf("reserve WireGuard trial UDP port %d: %v", e.port, e.err)
}

func (e *trialPortInUse) Unwrap() error { return e.err }

func trialBindError(port int, err error) error {
	if errors.Is(err, unix.EADDRINUSE) {
		return &trialPortInUse{port: port, err: err}
	}
	return fmt.Errorf("reserve WireGuard trial UDP port %d: %w", port, err)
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
	previous, readErr := m.readTrial()
	journal, routeErr := m.readTrialRoutes()
	if readErr != nil || routeErr != nil || previous != nil && !proto.Equal(previous, next) {
		if err := m.clearVerification(ctx); err != nil {
			return err
		}
		previous, journal = nil, nil
	}
	if err := checkTrialAddresses(lease, journal); err != nil {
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
	err := m.reserveTrialLink(trialLinks[0])
	if err == nil && len(lease.GetVerifyTransit().GetPeers()) != 0 {
		err = m.reserveTrialLink(trialLinks[1])
	}
	if err != nil && previous == nil {
		cleanup := errors.Join(m.removeTrialLink(trialLinks[0]), m.removeTrialLink(trialLinks[1]))
		if cleanup == nil {
			cleanup = os.Remove(m.file(trialFile))
		}
		m.trialCleanupPending = cleanup != nil
		err = errors.Join(err, cleanup)
	}
	return err
}

func (m *Manager) clearVerification(ctx context.Context) (err error) {
	defer func() { m.trialCleanupPending = err != nil }()
	if m.Fake {
		return nil
	}
	record, readErr := m.readTrial()
	routes, routeErr := m.readTrialRoutes()
	haveTrial := record != nil || readErr != nil || routeErr != nil || len(routes.recorded()) != 0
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
	err = m.runNft(ctx, cleanup.String(), false)
	for _, spec := range trialLinks {
		err = errors.Join(err, m.removeTrialLink(spec))
	}
	err = errors.Join(err,
		removeTrialPeers(fleet.Interface, fleet.InterfaceAlias, record.GetEchoReceivers(), routes),
		removeTrialPeers(fleet.TransitInterface, fleet.TransitAlias, record.GetVerifyTransit().GetRestrictedPeers(), routes),
		routes.remove(),
	)
	if err != nil {
		return err
	}
	// An unreadable record is evidence of interrupted optional work. Once
	// the kernel admissions are closed, move it aside and restore production.
	for name, bad := range map[string]error{trialFile: readErr, trialRoutesFile: routeErr} {
		var removeErr error
		if bad != nil {
			removeErr = os.Rename(m.file(name), m.file(name+".bad"))
		} else {
			removeErr = os.Remove(m.file(name))
		}
		if !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func removeTrialPeers(name, alias string, peers []*agentv1.MeshPeer, routes *trialRouteJournal) error {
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
	for i := range device.Peers {
		peer := &device.Peers[i]
		recorded := slices.ContainsFunc(peers, func(row *agentv1.MeshPeer) bool {
			return bytes.Equal(row.GetPublicKey(), peer.PublicKey[:])
		})
		if recorded || routes.ownsPeer(link.Attrs().Index, peer) {
			cfg.Peers = append(cfg.Peers, wgtypes.PeerConfig{PublicKey: peer.PublicKey, Remove: true})
		}
	}
	if len(cfg.Peers) != 0 {
		err = c.ConfigureDevice(name, cfg)
	}
	addrs, readErr := netlink.AddrList(link, netlink.FAMILY_V4)
	err = errors.Join(err, readErr)
	for _, addr := range addrs {
		if addr.Label == name+":t" {
			err = errors.Join(err, netlink.AddrDel(link, &addr))
		}
	}
	return err
}

// The verification block is reserved during enrollment, but a later host
// address, route, or policy route may have taken part of it.
func checkTrialAddresses(lease *agentv1.MeshPathLease, journal *trialRouteJournal) error {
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
	// Routes are installed in main. Other policy tables and VRFs do not
	// conflict with their creation. The actual echo still proves reachability.
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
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
			ours := prefix == p && expect.linkIndex == route.LinkIndex && journal.owns(route)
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
