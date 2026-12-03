// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"time"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func probeKernel() error {
	if _, err := ownedLink(); err == nil {
		return nil
	} else if _, missing := errors.AsType[netlink.LinkNotFoundError](err); !missing {
		return err
	}
	probe := &netlink.GenericLink{
		LinkAttrs: netlink.LinkAttrs{Name: fmt.Sprintf("dwm%x", os.Getpid())},
		LinkType:  "wireguard",
	}
	if err := netlink.LinkAdd(probe); err != nil {
		return fmt.Errorf("the kernel won't create a WireGuard interface, so this server can't join. Enable WireGuard and give the agent network administration access: %w", err)
	}
	if err := netlink.LinkDel(probe); err != nil {
		return fmt.Errorf("the kernel won't delete the test interface: %w", err)
	}
	return nil
}

func ownedLink() (netlink.Link, error) {
	return ownedMeshLink(fleet.Interface, fleet.InterfaceAlias)
}

var errForeignMeshLink = errors.New("the mesh interface name is in use")

func ownedMeshLink(name, alias string) (netlink.Link, error) {
	link, err := netlink.LinkByName(name)
	if err == nil && (link.Type() != "wireguard" || link.Attrs().Alias != alias) {
		return nil, fmt.Errorf("%w. Free %s on this server", errForeignMeshLink, name)
	}
	return link, err
}

func removeLink() error {
	return errors.Join(removeMeshLink(fleet.Interface, fleet.InterfaceAlias),
		removeMeshLink(fleet.TransitInterface, fleet.TransitAlias))
}

func removeMeshLink(name, alias string) error {
	link, err := ownedMeshLink(name, alias)
	if errors.As(err, &netlink.LinkNotFoundError{}) || name == fleet.TransitInterface && errors.Is(err, errForeignMeshLink) {
		return nil
	}
	if err != nil {
		return err
	}
	return netlink.LinkDel(link)
}

// transitKey separates the relay identity from the primary WireGuard identity.
func transitKey(primary *wgtypes.Key) wgtypes.Key {
	h := hmac.New(sha256.New, primary[:])
	_, _ = h.Write([]byte("Dockwell mesh relay key v1"))
	var key wgtypes.Key
	h.Sum(key[:0])
	key[0] &= 248
	key[31] = key[31]&127 | 64
	return key
}

func configureKernel(desired *agentv1.MeshDesired, key *wgtypes.Key) error {
	return (&Manager{}).configureKernelFrom(desired, nil, key)
}

func (m *Manager) configureKernelFrom(desired, previous *agentv1.MeshDesired, key *wgtypes.Key) error {
	var journal *trialRouteJournal
	if hasVerification(desired.GetPathLease()) {
		var err error
		journal, err = m.readTrialRoutes()
		if err != nil {
			return err
		}
	}
	transit := desired.GetTransit()
	if transit == nil {
		if err := removeMeshLink(fleet.TransitInterface, fleet.TransitAlias); err != nil {
			return err
		}
	} else {
		relayKey := transitKey(key)
		defer clear(relayKey[:])
		peers := slices.Concat(transitPeers(transit), desired.GetPathLease().GetVerifyTransit().GetRestrictedPeers())
		if err := configureMeshLink(fleet.TransitInterface, fleet.TransitAlias, fleet.TransitMTU, fleet.TransitPort, transit.GetAddress(), "", peers, transitPeers(previous.GetTransit()), transit.GetForward(), trialPeerAddresses(desired.GetPathLease().GetVerifyTransit().GetRestrictedPeers()), &relayKey, journal); err != nil {
			return err
		}
	}
	mtu := fleet.MTU
	if transit != nil && !slices.ContainsFunc(transitPeers(transit), func(p *agentv1.MeshPeer) bool { return p.GetRoaming() }) {
		mtu = fleet.RelayedMTU
	}
	if desired.GetPathMtu() == fleet.TailscaleMTU {
		mtu = min(mtu, fleet.TailscaleMTU)
	} else if slices.ContainsFunc(desired.GetPeers(), func(p *agentv1.MeshPeer) bool { return p.GetRouteMtu() != 0 }) {
		mtu = fleet.PathMTUIPv4
	}
	if err := configureMeshLink(fleet.Interface, fleet.InterfaceAlias, mtu, int(desired.GetListenPort()), desired.GetAddress(), desired.GetPathLease().GetEchoReceiverAddress(), slices.Concat(desired.GetPeers(), desired.GetPathLease().GetEchoReceivers()), previous.GetPeers(), nil, trialPeerAddresses(desired.GetPathLease().GetEchoReceivers()), key, journal); err != nil {
		return err
	}
	return configureVerification(desired.GetPathLease(), journal)
}

func configureMeshLink(name, alias string, mtu, port int, local, extraLocal string, rows, previous []*agentv1.MeshPeer, forward, trialRoutes []string, key *wgtypes.Key, journal *trialRouteJournal) error {
	link, err := ownedMeshLink(name, alias)
	scratch := name == verificationLink || name == verificationRelay
	if errors.As(err, &netlink.LinkNotFoundError{}) && !scratch {
		l := &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: name, MTU: mtu}, LinkType: "wireguard"}
		if err := netlink.LinkAdd(l); err != nil {
			return err
		}
		// The kernel ignores an alias on a link it creates (only a set applies one), so mark the
		// interface as Dockwell's in a second step, or ownedLink would refuse it as someone else's.
		created, findErr := netlink.LinkByName(name)
		if findErr != nil {
			return findErr
		}
		if err := netlink.LinkSetAlias(created, alias); err != nil {
			_ = netlink.LinkDel(created)
			return fmt.Errorf("can't mark the mesh interface as Dockwell's: %w", err)
		}
		link, err = ownedMeshLink(name, alias)
	}
	if err != nil {
		return err
	}
	if link.Attrs().MTU != mtu {
		if err := netlink.LinkSetMTU(link, mtu); err != nil {
			return err
		}
	}
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer client.Close()
	device, err := client.Device(name)
	if err != nil {
		return err
	}
	config := wgtypes.Config{}
	if device.PublicKey != key.PublicKey() {
		config.PrivateKey = key
	}
	if device.ListenPort != port {
		config.ListenPort = &port
	}
	installed := make(map[wgtypes.Key]*wgtypes.Peer, len(device.Peers))
	for i := range device.Peers {
		peer := &device.Peers[i]
		installed[peer.PublicKey] = peer
	}
	priorPeers := make(map[string]*agentv1.MeshPeer, len(previous))
	for _, peer := range previous {
		priorPeers[string(peer.GetPublicKey())] = peer
	}
	peers := make(map[wgtypes.Key]bool)
	var updates []wgtypes.PeerConfig
	var routes []netlink.Route
	for _, peer := range rows {
		pub, err := wgtypes.NewKey(peer.GetPublicKey())
		if err != nil {
			return errors.New("a peer has an invalid public key. Review the mesh plan again")
		}
		rawIPs := []string{peer.GetAddress()}
		if peer.GetContainerBlock() != "" {
			rawIPs = append(rawIPs, peer.GetContainerBlock())
		}
		if (name == fleet.TransitInterface || name == verificationRelay) && peer.GetKeepAlive() {
			rawIPs = append(rawIPs, forward...)
		}
		allowed := make([]net.IPNet, 0, len(rawIPs))
		for _, raw := range rawIPs {
			_, ip, err := net.ParseCIDR(raw)
			if err != nil || ip.IP.To4() == nil {
				return errors.New("a peer has an invalid mesh address. Review the mesh plan again")
			}
			allowed = append(allowed, *ip)
		}
		pc := wgtypes.PeerConfig{PublicKey: pub, ReplaceAllowedIPs: true, AllowedIPs: allowed}
		if raw := peer.GetEndpoint(); raw != "" {
			ep, err := fleet.Endpoint(raw)
			if err != nil {
				return err
			}
			pc.Endpoint = net.UDPAddrFromAddrPort(ep)
		}
		var keepalive time.Duration
		if peer.GetKeepAlive() {
			keepalive = 25 * time.Second
		}
		pc.PersistentKeepaliveInterval = &keepalive
		peers[pub] = true
		if prior := installed[pub]; prior != nil {
			if len(prior.AllowedIPs) == len(allowed) && !slices.ContainsFunc(allowed, func(want net.IPNet) bool {
				return !slices.ContainsFunc(prior.AllowedIPs, func(ip net.IPNet) bool { return ip.String() == want.String() })
			}) {
				pc.AllowedIPs, pc.ReplaceAllowedIPs = nil, false
			}
			if prior.PersistentKeepaliveInterval == keepalive {
				pc.PersistentKeepaliveInterval = nil
			}
			past := priorPeers[string(peer.GetPublicKey())]
			if pc.Endpoint != nil && prior.Endpoint != nil &&
				(prior.Endpoint.String() == pc.Endpoint.String() || past.GetEndpoint() == peer.GetEndpoint() && !withdrewIngress(past, peer)) {
				// An unchanged peer can keep roaming unless this update withdraws its overlap.
				pc.Endpoint = nil
			}
		}
		if installed[pub] == nil || pc.ReplaceAllowedIPs || pc.Endpoint != nil || pc.PersistentKeepaliveInterval != nil {
			updates = append(updates, pc)
		}
		mtu := int(peer.GetRouteMtu())
		if mtu < 576 || mtu > fleet.PathMTUIPv4 {
			mtu = 0
		}
		for _, ip := range allowed {
			route := netlink.Route{LinkIndex: link.Attrs().Index, Dst: &ip, Scope: netlink.SCOPE_LINK, MTU: mtu}
			if mtu != 0 {
				route.AdvMSS = mtu - 40
			}
			if scratch || slices.Contains(trialRoutes, ip.String()) {
				route.Protocol = verificationRouteProtocol
			}
			routes = append(routes, route)
		}
	}

	for i := range device.Peers {
		previous := &device.Peers[i]
		if !peers[previous.PublicKey] {
			config.Peers = append(config.Peers, wgtypes.PeerConfig{PublicKey: previous.PublicKey, Remove: true})
		}
	}
	config.Peers = append(config.Peers, updates...)
	if len(config.Peers) != 0 || config.PrivateKey != nil || config.ListenPort != nil {
		if err := client.ConfigureDevice(name, config); err != nil {
			return err
		}
	}
	addresses := make([]*netlink.Addr, 0, 2)
	for _, raw := range []string{local, extraLocal} {
		if raw == "" {
			continue
		}
		address, err := netlink.ParseAddr(raw)
		if err != nil {
			return err
		}
		if scratch || raw == extraLocal {
			address.Label = name + ":t"
		}
		addresses = append(addresses, address)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, old := range addrs {
		if !slices.ContainsFunc(addresses, func(address *netlink.Addr) bool { return old.Equal(*address) }) {
			if err := netlink.AddrDel(link, &old); err != nil {
				return err
			}
		}
	}
	for _, address := range addresses {
		exact := slices.IndexFunc(addrs, func(old netlink.Addr) bool { return old.Equal(*address) })
		if exact >= 0 && address.Label != "" && addrs[exact].Label != address.Label {
			return fmt.Errorf("WireGuard trial address %s is already in use", address.IPNet)
		}
		if exact < 0 {
			install := netlink.AddrReplace
			if address.Label != "" {
				install = netlink.AddrAdd
			}
			if err := install(link, address); err != nil {
				return err
			}
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return err
	}
	return replaceRoutes(link, routes, journal)
}

func withdrewIngress(previous, next *agentv1.MeshPeer) bool {
	return previous.GetRoaming() && !next.GetRoaming() ||
		slices.ContainsFunc(previous.GetAlternateOuterAddresses(), func(address string) bool {
			return address != next.GetOuterAddress() && !slices.Contains(next.GetAlternateOuterAddresses(), address)
		})
}

func replaceRoutes(link netlink.Link, wanted []netlink.Route, journal *trialRouteJournal) error {
	current, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for i := range current {
		route := &current[i]
		if route.Dst != nil && route.Protocol != verificationRouteProtocol && !inTrialBlock(route) && !slices.ContainsFunc(wanted, func(n netlink.Route) bool { return n.Dst.String() == route.Dst.String() }) {
			if err := netlink.RouteDel(route); err != nil {
				return err
			}
		}
	}
	for i := range wanted {
		route := &wanted[i]
		exact := slices.IndexFunc(current, func(r netlink.Route) bool {
			return r.Dst != nil && r.Dst.String() == route.Dst.String()
		})
		var old *netlink.Route
		if exact >= 0 {
			old = &current[exact]
		}
		if route.Protocol == verificationRouteProtocol {
			if err := installTrialRoute(journal, old, route); err != nil {
				return err
			}
			continue
		}
		if old != nil && old.MTU == route.MTU && old.AdvMSS == route.AdvMSS {
			continue
		}
		if err := netlink.RouteReplace(route); err != nil {
			return fmt.Errorf("install route to %s: %w", route.Dst.String(), err)
		}
	}
	return nil
}

func readKernel(desired *agentv1.MeshDesired) ([]*agentv1.MeshHandshake, error) {
	c, err := wgctrl.New()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	d, err := c.Device(fleet.Interface)
	if err != nil {
		return nil, err
	}
	link, err := ownedLink()
	if err != nil {
		return nil, err
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		return nil, err
	}
	out := make([]*agentv1.MeshHandshake, 0, len(desired.GetPeers()))
	for _, peer := range desired.GetPeers() {
		row := &agentv1.MeshHandshake{ServerId: peer.GetServerId()}
		index := slices.IndexFunc(d.Peers, func(p wgtypes.Peer) bool { return bytes.Equal(p.PublicKey[:], peer.GetPublicKey()) })
		switch {
		case index < 0:
			row.Problem = "key"
		case !hasRoute(routes, peer.GetAddress()) || !hasRoute(routes, peer.GetContainerBlock()):
			row.Problem = "route"
		default:
			p := d.Peers[index]
			if p.Endpoint != nil {
				row.ObservedEndpoint = p.Endpoint.String()
			}
			if !p.LastHandshakeTime.IsZero() {
				row.LastHandshakeUnix = p.LastHandshakeTime.Unix()
			}
			row.ReceivedBytes = uint64(max(p.ReceiveBytes, 0))
			row.SentBytes = uint64(max(p.TransmitBytes, 0))
		}
		out = append(out, row)
	}
	return out, nil
}

func hasRoute(routes []netlink.Route, cidr string) bool {
	return slices.ContainsFunc(routes, func(r netlink.Route) bool {
		return r.Dst != nil && r.Dst.String() == cidr
	})
}

func occupied() ([]string, error) {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil, err
	}
	link, _ := ownedLink()
	var out []string
	for i := range routes {
		r := &routes[i]
		if r.Dst == nil || link != nil && r.LinkIndex == link.Attrs().Index {
			continue
		}
		p, err := netip.ParsePrefix(r.Dst.String())
		if err == nil && p.Bits() != 0 && plausiblePrivateRoute(p) {
			out = append(out, p.String())
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Retain routes broad enough to overlap any supported RFC1918 selection.
func plausiblePrivateRoute(p netip.Prefix) bool {
	return p.Overlaps(netip.MustParsePrefix("10.0.0.0/8")) ||
		p.Overlaps(netip.MustParsePrefix("172.16.0.0/12")) ||
		p.Overlaps(netip.MustParsePrefix("192.168.0.0/16"))
}
