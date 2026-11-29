// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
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
	link, err := netlink.LinkByName(fleet.Interface)
	if err == nil && (link.Type() != "wireguard" || link.Attrs().Alias != fleet.InterfaceAlias) {
		return nil, errors.New("the mesh interface name is in use. Free dockwell-mesh on this server")
	}
	return link, err
}

func removeLink() error {
	link, err := ownedLink()
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil
	}
	if err != nil {
		return err
	}
	return netlink.LinkDel(link)
}

func configureKernel(desired *agentv1.MeshDesired, key *wgtypes.Key) error {
	link, err := ownedLink()
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		l := &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: fleet.Interface, Alias: fleet.InterfaceAlias, MTU: fleet.MTU}, LinkType: "wireguard"}
		if err := netlink.LinkAdd(l); err != nil {
			return err
		}
		// The kernel ignores an alias on a link it creates (only a set applies one), so mark the
		// interface as Dockwell's in a second step, or ownedLink would refuse it as someone else's.
		created, findErr := netlink.LinkByName(fleet.Interface)
		if findErr != nil {
			return findErr
		}
		if err := netlink.LinkSetAlias(created, fleet.InterfaceAlias); err != nil {
			_ = netlink.LinkDel(created)
			return fmt.Errorf("can't mark the mesh interface as Dockwell's: %w", err)
		}
		link, err = ownedLink()
	}
	if err != nil {
		return err
	}
	client, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer client.Close()
	device, err := client.Device(fleet.Interface)
	if err != nil {
		return err
	}
	port := int(desired.GetListenPort())
	config := wgtypes.Config{PrivateKey: key, ListenPort: &port}
	peers := make(map[wgtypes.Key]bool)
	var updates []wgtypes.PeerConfig
	var routes []net.IPNet
	for _, peer := range desired.GetPeers() {
		pub, err := wgtypes.NewKey(peer.GetPublicKey())
		if err != nil {
			return errors.New("a peer has an invalid public key. Review the mesh plan again")
		}
		allowed := make([]net.IPNet, 0, 2)
		for _, raw := range []string{peer.GetAddress(), peer.GetContainerBlock()} {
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
		updates = append(updates, pc)
		routes = append(routes, allowed...)
	}
	for i := range device.Peers {
		previous := &device.Peers[i]
		if !peers[previous.PublicKey] {
			config.Peers = append(config.Peers, wgtypes.PeerConfig{PublicKey: previous.PublicKey, Remove: true})
		}
	}
	config.Peers = append(config.Peers, updates...)
	if err := client.ConfigureDevice(fleet.Interface, config); err != nil {
		return err
	}
	address, err := netlink.ParseAddr(desired.GetAddress())
	if err != nil {
		return err
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, old := range addrs {
		if !old.Equal(*address) {
			if err := netlink.AddrDel(link, &old); err != nil {
				return err
			}
		}
	}
	if err := netlink.AddrReplace(link, address); err != nil {
		return err
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return err
	}
	return replaceRoutes(link, routes)
}

func replaceRoutes(link netlink.Link, wanted []net.IPNet) error {
	current, err := netlink.RouteList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for i := range current {
		route := &current[i]
		if route.Dst != nil && !slices.ContainsFunc(wanted, func(n net.IPNet) bool { return n.String() == route.Dst.String() }) {
			if err := netlink.RouteDel(route); err != nil {
				return err
			}
		}
	}
	for _, ip := range wanted {
		if slices.ContainsFunc(current, func(r netlink.Route) bool { return r.Dst != nil && r.Dst.String() == ip.String() }) {
			continue
		}
		if err := netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: &ip, Scope: netlink.SCOPE_LINK}); err != nil {
			return fmt.Errorf("install route to %s: %w", ip.String(), err)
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
