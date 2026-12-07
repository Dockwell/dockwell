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

// Pause forwarding without giving a foreign service a still-filtered port.
func pauseMesh() error {
	return errors.Join(removeMeshLink(fleet.Interface, fleet.InterfaceAlias), pauseTransit())
}

func pauseTransit() error {
	_, err := ownedMeshLink(fleet.TransitInterface, fleet.TransitAlias)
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
	device, err := c.Device(fleet.TransitInterface)
	if err != nil || len(device.Peers) == 0 {
		return err
	}
	if err := c.ConfigureDevice(fleet.TransitInterface, wgtypes.Config{ReplacePeers: true}); err != nil {
		return err
	}
	device, err = c.Device(fleet.TransitInterface)
	if err != nil {
		return err
	}
	if len(device.Peers) != 0 {
		return errors.New("the transit WireGuard interface still has peers")
	}
	return nil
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
	return configureKernelFrom(desired, nil, key)
}

func configureKernelFrom(desired, previous *agentv1.MeshDesired, key *wgtypes.Key) error {
	_, err := configureKernelKeyed(desired, previous, key)
	return err
}

// configureKernelKeyed is configureKernelFrom that also says when it asked
// WireGuard to give the mesh interface a new private key, which drops every
// session on it, or zero if it didn't. It says so even with an error.
func configureKernelKeyed(desired, previous *agentv1.MeshDesired, key *wgtypes.Key) (keySet time.Time, err error) {
	transit := desired.GetTransit()
	if transit == nil {
		if err := removeMeshLink(fleet.TransitInterface, fleet.TransitAlias); err != nil {
			return time.Time{}, err
		}
	} else {
		relayKey := transitKey(key)
		defer clear(relayKey[:])
		if _, err := configureMeshLink(fleet.TransitInterface, fleet.TransitAlias, fleet.TransitMTU, fleet.TransitPort, transit.GetAddress(), transitPeers(transit), transitPeers(previous.GetTransit()), transit.GetForward(), desired.GetPathLease().GetTrialPeers(), &relayKey); err != nil {
			return time.Time{}, err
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
	return configureMeshLink(fleet.Interface, fleet.InterfaceAlias, mtu, int(desired.GetListenPort()), desired.GetAddress(), desired.GetPeers(), previous.GetPeers(), nil, desired.GetPathLease().GetTrialPeers(), key)
}

func ensureMeshLink(name, alias string, mtu int) (netlink.Link, error) {
	link, err := ownedMeshLink(name, alias)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		l := &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: name, MTU: mtu}, LinkType: "wireguard"}
		if err := netlink.LinkAdd(l); err != nil {
			return nil, err
		}
		// The kernel ignores an alias on a link it creates (only a set applies one), so mark the
		// interface as Dockwell's in a second step, or ownedLink would refuse it as someone else's.
		created, findErr := netlink.LinkByName(name)
		if findErr != nil {
			return nil, findErr
		}
		if err := netlink.LinkSetAlias(created, alias); err != nil {
			_ = netlink.LinkDel(created)
			return nil, fmt.Errorf("can't mark the mesh interface as Dockwell's: %w", err)
		}
		link, err = ownedMeshLink(name, alias)
	}
	return link, err
}

// Bind the real kernel listener before installing anything that matches the
// name or port. A newly created interface has no forwarding peers yet.
func reserveTransit() (bool, error) {
	prior, findErr := ownedMeshLink(fleet.TransitInterface, fleet.TransitAlias)
	link, err := ensureMeshLink(fleet.TransitInterface, fleet.TransitAlias, fleet.TransitMTU)
	if err != nil {
		return false, err
	}
	created := prior == nil && errors.As(findErr, &netlink.LinkNotFoundError{})
	if err := bindTransit(link); err != nil {
		if created {
			err = errors.Join(err, netlink.LinkDel(link))
		}
		return false, fmt.Errorf("reserve the fleet relay listener on UDP %d: %w", fleet.TransitPort, err)
	}
	return created, nil
}

func bindTransit(link netlink.Link) error {
	c, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer c.Close()
	d, err := c.Device(fleet.TransitInterface)
	if err != nil {
		return err
	}
	if port := fleet.TransitPort; port != d.ListenPort {
		if err := c.ConfigureDevice(fleet.TransitInterface, wgtypes.Config{ListenPort: &port}); err != nil {
			return err
		}
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		return netlink.LinkSetUp(link)
	}
	return nil
}

// configureMeshLink says when it asked for a new private key, as
// configureDevice does, even when that or a later step fails.
func configureMeshLink(name, alias string, mtu, port int, local string, rows, previous []*agentv1.MeshPeer, forward []string, trial []*agentv1.MeshPathTrialPeer, key *wgtypes.Key) (keySet time.Time, err error) {
	link, err := ensureMeshLink(name, alias, mtu)
	if err != nil {
		return time.Time{}, err
	}
	if link.Attrs().MTU != mtu {
		if err := netlink.LinkSetMTU(link, mtu); err != nil {
			return time.Time{}, err
		}
	}
	client, err := wgctrl.New()
	if err != nil {
		return time.Time{}, err
	}
	defer client.Close()
	device, err := client.Device(name)
	if err != nil {
		return time.Time{}, err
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
			return time.Time{}, errors.New("a peer has an invalid public key. Review the mesh plan again")
		}
		rawIPs := []string{peer.GetAddress()}
		if peer.GetContainerBlock() != "" {
			rawIPs = append(rawIPs, peer.GetContainerBlock())
		}
		if name == fleet.TransitInterface && peer.GetKeepAlive() {
			rawIPs = append(rawIPs, forward...)
		}
		allowed := make([]net.IPNet, 0, len(rawIPs))
		for _, raw := range rawIPs {
			_, ip, err := net.ParseCIDR(raw)
			if err != nil || ip.IP.To4() == nil {
				return time.Time{}, errors.New("a peer has an invalid mesh address. Review the mesh plan again")
			}
			allowed = append(allowed, *ip)
		}
		pc := wgtypes.PeerConfig{PublicKey: pub, ReplaceAllowedIPs: true, AllowedIPs: allowed}
		if raw := peer.GetEndpoint(); raw != "" {
			ep, err := fleet.Endpoint(raw)
			if err != nil {
				return time.Time{}, err
			}
			pc.Endpoint = net.UDPAddrFromAddrPort(ep)
		}
		var keepalive time.Duration
		if peer.GetKeepAlive() {
			keepalive = 25 * time.Second
		}
		if slices.ContainsFunc(trial, func(p *agentv1.MeshPathTrialPeer) bool {
			if name == fleet.TransitInterface {
				return peer.GetKeepAlive() && p.GetRelayEndpoint() != ""
			}
			return p.GetServerId() == peer.GetServerId()
		}) {
			keepalive = time.Second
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
				(prior.Endpoint.String() == pc.Endpoint.String() || past.GetEndpoint() == peer.GetEndpoint() &&
					!past.GetPinEndpoint() && !peer.GetPinEndpoint() && !withdrewIngress(past, peer)) {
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
	if keySet, err = configureDevice(client, name, config); err != nil {
		return keySet, err
	}
	address, err := netlink.ParseAddr(local)
	if err != nil {
		return keySet, err
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return keySet, err
	}
	for _, old := range addrs {
		if !old.Equal(*address) {
			if err := netlink.AddrDel(link, &old); err != nil {
				return keySet, err
			}
		}
	}
	if !slices.ContainsFunc(addrs, func(old netlink.Addr) bool { return old.Equal(*address) }) {
		if err := netlink.AddrReplace(link, address); err != nil {
			return keySet, err
		}
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return keySet, err
	}
	return keySet, replaceRoutes(link, routes)
}

// wireGuardDevice is the part of a WireGuard control client that writes a
// device.
type wireGuardDevice interface {
	ConfigureDevice(name string, config wgtypes.Config) error
}

// configureDevice writes config, if it changes anything, and returns when it
// asked for a new private key, or zero if it didn't. It returns that time
// with an error too: the kernel sets the key before it reads the peers, and
// wgctrl sends the key in the first of several messages, so a write that
// fails can still have changed the key.
func configureDevice(client wireGuardDevice, name string, config wgtypes.Config) (time.Time, error) {
	if len(config.Peers) == 0 && config.PrivateKey == nil && config.ListenPort == nil {
		return time.Time{}, nil
	}
	var keySet time.Time
	if config.PrivateKey != nil {
		keySet = time.Now()
	}
	return keySet, client.ConfigureDevice(name, config)
}

func withdrewIngress(previous, next *agentv1.MeshPeer) bool {
	return previous.GetRoaming() && !next.GetRoaming() ||
		slices.ContainsFunc(previous.GetAlternateOuterAddresses(), func(address string) bool {
			return address != next.GetOuterAddress() && !slices.Contains(next.GetAlternateOuterAddresses(), address)
		})
}

func replaceRoutes(link netlink.Link, wanted []netlink.Route) error {
	current, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for i := range current {
		route := &current[i]
		if route.Dst != nil && !slices.ContainsFunc(wanted, func(n netlink.Route) bool { return n.Dst.String() == route.Dst.String() }) {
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
		if old != nil && old.MTU == route.MTU && old.AdvMSS == route.AdvMSS {
			continue
		}
		if err := netlink.RouteReplace(route); err != nil {
			return fmt.Errorf("install route to %s: %w", route.Dst.String(), err)
		}
	}
	return nil
}

// Restore only the fixed endpoints named by a live overlap. Previous ingress
// stays available to peers that are still applying the move.
func repinOverlap(desired *agentv1.MeshDesired) error {
	lease := desired.GetPathLease()
	if lease == nil || lease.GetId() != "" || settledPolicy(desired, time.Now()) != desired {
		return nil
	}
	return repinMovedPeers(desired)
}

func repinMovedPeers(desired *agentv1.MeshDesired) error {
	primary, transit := desired.GetPeers(), transitPeers(desired.GetTransit())
	primaryPins := slices.ContainsFunc(primary, (*agentv1.MeshPeer).GetPinEndpoint)
	transitPins := slices.ContainsFunc(transit, (*agentv1.MeshPeer).GetPinEndpoint)
	if !primaryPins && !transitPins {
		return nil
	}
	c, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer c.Close()
	if transitPins {
		if err := repinMeshLink(c, fleet.TransitInterface, fleet.TransitAlias, transit); err != nil {
			return err
		}
	}
	if primaryPins {
		return repinMeshLink(c, fleet.Interface, fleet.InterfaceAlias, primary)
	}
	return nil
}

func repinMeshLink(c *wgctrl.Client, name, alias string, peers []*agentv1.MeshPeer) error {
	if _, err := ownedMeshLink(name, alias); err != nil {
		return err
	}
	device, err := c.Device(name)
	if err != nil {
		return err
	}
	if updates := roamedEndpointUpdates(device, peers); len(updates) != 0 {
		return c.ConfigureDevice(name, wgtypes.Config{Peers: updates})
	}
	return nil
}

func roamedEndpointUpdates(device *wgtypes.Device, peers []*agentv1.MeshPeer) []wgtypes.PeerConfig {
	var updates []wgtypes.PeerConfig
	for _, peer := range peers {
		if !peer.GetPinEndpoint() {
			continue
		}
		key, keyErr := wgtypes.NewKey(peer.GetPublicKey())
		endpoint, endpointErr := fleet.Endpoint(peer.GetEndpoint())
		if keyErr != nil || endpointErr != nil {
			continue
		}
		i := slices.IndexFunc(device.Peers, func(installed wgtypes.Peer) bool { return installed.PublicKey == key })
		if i >= 0 && (device.Peers[i].Endpoint == nil || device.Peers[i].Endpoint.String() != endpoint.String()) {
			updates = append(updates, wgtypes.PeerConfig{PublicKey: key, UpdateOnly: true, Endpoint: net.UDPAddrFromAddrPort(endpoint)})
		}
	}
	return updates
}

func readKernel(desired *agentv1.MeshDesired) ([]*agentv1.MeshHandshake, error) {
	if err := repinOverlap(desired); err != nil {
		return nil, fmt.Errorf("restore the selected mesh endpoint: %w", err)
	}
	rows, _, err := readKernelPath(desired, false)
	return rows, err
}

// readKernelPath observes the routes and endpoints without changing them.
func readKernelPath(desired *agentv1.MeshDesired, relay bool) ([]*agentv1.MeshHandshake, string, error) {
	c, err := wgctrl.New()
	if err != nil {
		return nil, "", err
	}
	defer c.Close()
	d, err := c.Device(fleet.Interface)
	if err != nil {
		return nil, "", err
	}
	link, err := ownedLink()
	if err != nil {
		return nil, "", err
	}
	routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		return nil, "", err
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
	var relayEndpoint string
	if relay {
		relayEndpoint = relayProbeEndpoint(c, desired)
	}
	return out, relayEndpoint, nil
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

// A renamed ownership alias must not disarm a running BPF guard or prevent
// repair from pausing it. Only reclaim a WireGuard link with our private key.
func (m *Manager) restoreGuardAliases() error {
	if m.key == (wgtypes.Key{}) {
		return nil
	}
	relay := transitKey(&m.key)
	defer clear(relay[:])
	return errors.Join(
		restoreGuardAlias(fleet.Interface, fleet.InterfaceAlias, m.key.PublicKey()),
		restoreGuardAlias(fleet.TransitInterface, fleet.TransitAlias, relay.PublicKey()),
	)
}

func restoreGuardAlias(name, alias string, key wgtypes.Key) error {
	link, err := netlink.LinkByName(name)
	if _, missing := errors.AsType[netlink.LinkNotFoundError](err); missing {
		return nil
	}
	if err != nil {
		return err
	}
	if link.Type() != "wireguard" || link.Attrs().Alias == alias {
		return nil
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
	if device.PublicKey != key {
		return nil
	}
	if err := netlink.LinkSetAlias(link, alias); err != nil {
		return fmt.Errorf("can't restore the ownership alias on %s: %w", name, err)
	}
	return nil
}

// With no reserved WireGuard link, there is no packet path for pins to guard.
func reapIdleBPFGuard() error {
	for _, name := range []string{fleet.Interface, fleet.TransitInterface} {
		link, err := netlink.LinkByName(name)
		if _, missing := errors.AsType[netlink.LinkNotFoundError](err); missing {
			continue
		}
		if err != nil || link.Type() == "wireguard" {
			return err
		}
	}
	dir, err := guardPinDir()
	if err != nil {
		return err
	}
	return errors.Join(removeBPFGuard(dir), removeBPFProbe(dir+"_probe"))
}
