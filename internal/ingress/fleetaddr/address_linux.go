// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetaddr installs the kernel state for direct fleet upstreams.
package fleetaddr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/netif"
)

// Fleet routes live in a dedicated table with per-range destination rules.
const (
	routeTable    = 24629
	routeProtocol = 242 // Dockwell-owned objects in the fleet table and RPDB
)

// Target names one service replica's reviewed address and app ports.
type Target struct {
	Address       string   `json:"address"`
	Environment   string   `json:"environment"`
	Service       string   `json:"service"`
	Container     string   `json:"container,omitempty"`
	DockerAddress string   `json:"docker_address,omitempty"`
	Ports         []uint32 `json:"ports"`
	Draining      bool     `json:"draining,omitempty"`
	// LocalLegacyDials are read from Caddy before reconciling a handoff.
	LocalLegacyDials []string `json:"-"`
}

// Stamp holds the kernel route's owner and the attached Docker bridge.
type Stamp struct {
	Container string
	Bridge    int
	Link      string
	MAC       string
	Device    uint64
	Namespace uint64
}

func prefix(addr netip.Addr) *net.IPNet {
	return &net.IPNet{IP: addr.AsSlice(), Mask: net.CIDRMask(32, 32)}
}

// Probe verifies namespace setup and route and neighbor privileges on a scratch
// network. It leaves the host's network state alone.
func Probe() error { return inScratchNetwork(probeNetwork) }

func inScratchNetwork(work func() error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		own, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			runtime.UnlockOSThread()
			done <- err
			return
		}
		defer unix.Close(own)
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			done <- err
			return
		}
		err = work()
		if restore := unix.Setns(own, unix.CLONE_NEWNET); restore != nil {
			done <- errors.Join(err, restore)
			return
		}
		runtime.UnlockOSThread()
		done <- err
	}()
	return <-done
}

func probeNetwork() error {
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err
	}
	addr := netip.MustParseAddr("192.0.2.1")
	if err := netlink.AddrReplace(lo, &netlink.Addr{IPNet: prefix(addr)}); err != nil {
		return err
	}
	attrs := netlink.NewLinkAttrs()
	attrs.Name = "dw-fleet-probe"
	attrs.HardwareAddr = net.HardwareAddr{2, 0, 0, 0, 0, 1}
	var link netlink.Link = &netlink.Bridge{LinkAttrs: attrs}
	if err := netlink.LinkAdd(link); err != nil {
		return err
	}
	link, err = netlink.LinkByName(attrs.Name)
	if err != nil {
		return err
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return err
	}
	return route(addr, link.Attrs().Index, net.HardwareAddr{2, 0, 0, 0, 0, 2})
}

func endpointRoute(addr netip.Addr, bridge int) *netlink.Route {
	return &netlink.Route{
		Dst: prefix(addr), LinkIndex: bridge, Scope: netlink.SCOPE_LINK,
		Table: routeTable, Protocol: routeProtocol, Type: unix.RTN_UNICAST,
	}
}

func route(addr netip.Addr, bridge int, mac net.HardwareAddr) error {
	n := &netlink.Neigh{LinkIndex: bridge, Family: unix.AF_INET, State: netlink.NUD_PERMANENT, IP: addr.AsSlice(), HardwareAddr: mac}
	if err := netlink.NeighAdd(n); err != nil {
		return err
	}
	if err := netlink.RouteAdd(endpointRoute(addr, bridge)); err != nil {
		return errors.Join(err, ignoreGone(netlink.NeighDel(n)))
	}
	return nil
}

// inspectStamp holds the namespace open while the journal and kernel change.
func inspectStamp(ctx context.Context, client *docker.Client, target Target, was Stamp) (Stamp, *os.File, error) {
	addr, err := netip.ParseAddr(target.Address)
	if err != nil || !addr.Is4() || !addr.IsPrivate() || target.Environment == "" || target.Service == "" {
		return Stamp{}, nil, errors.New("the fleet target has no valid private IPv4 address or service")
	}
	project := docker.Project(target.Environment)
	preferred := was.Container
	if preferred == "" {
		preferred = target.Container
	}
	c, err := container(ctx, client, project, target.Service, preferred)
	if err != nil {
		return Stamp{}, nil, err
	}
	bridge, mac, err := attachment(ctx, client, c, target.DockerAddress)
	if err != nil {
		return Stamp{}, nil, err
	}
	link, err := netlink.LinkByIndex(bridge)
	if err != nil {
		return Stamp{}, nil, err
	}
	ns, err := namespace(ctx, client, c)
	if err != nil {
		return Stamp{}, nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(ns.Fd()), &st); err != nil {
		_ = ns.Close()
		return Stamp{}, nil, err
	}
	return Stamp{Container: c.ID, Bridge: bridge, Link: link.Attrs().Name, MAC: mac.String(), Device: st.Dev, Namespace: st.Ino}, ns, nil
}

func namespaceAddress(ns *os.File, address netip.Addr, change func(netlink.Link, *netlink.Addr) error) error {
	_, err := netif.InNetwork(int(ns.Fd()), func() (struct{}, error) {
		lo, err := netlink.LinkByName("lo")
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, change(lo, &netlink.Addr{IPNet: prefix(address)})
	})
	return err
}

func stampNeighbor(addr netip.Addr, stamp Stamp) (*netlink.Neigh, error) {
	link, err := netlink.LinkByName(stamp.Link)
	var missing netlink.LinkNotFoundError
	if errors.As(err, &missing) || err == nil && (link.Attrs().Index != stamp.Bridge || link.Type() != "bridge") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	neighbors, err := netlink.NeighList(stamp.Bridge, unix.AF_INET)
	if err != nil {
		return nil, err
	}
	for i := range neighbors {
		if neighbors[i].IP.Equal(addr.AsSlice()) {
			return &neighbors[i], nil
		}
	}
	return nil, nil
}

func sameNeighbor(n *netlink.Neigh, stamp Stamp) bool {
	mac, err := net.ParseMAC(stamp.MAC)
	return err == nil && n.State == netlink.NUD_PERMANENT && bytes.Equal(n.HardwareAddr, mac)
}

func checkStamp(addr netip.Addr, next, old Stamp, ns *os.File) error {
	n, err := stampNeighbor(addr, next)
	if err != nil {
		return err
	}
	if n != nil && (old.Bridge != next.Bridge || old.Link != next.Link || !sameNeighbor(n, old)) {
		return fmt.Errorf("bridge %s already has a neighbor for fleet address %s. Remove the conflicting neighbor and retry", next.Link, addr)
	}
	if old.Namespace == next.Namespace && old.Device == next.Device {
		return nil
	}
	return namespaceAddress(ns, addr, func(lo netlink.Link, expected *netlink.Addr) error {
		list, err := netlink.AddrList(lo, unix.AF_INET)
		if err != nil {
			return err
		}
		for _, a := range list {
			if a.IP.Equal(expected.IP) {
				return fmt.Errorf("the replica namespace already has fleet address %s. Remove the conflicting address and retry", addr)
			}
		}
		return nil
	})
}

func ensureStamp(addr netip.Addr, stamp Stamp, ns *os.File) (retErr error) {
	var addedAddress, addedNeighbor bool
	defer func() {
		if retErr == nil {
			return
		}
		if addedNeighbor {
			n, err := stampNeighbor(addr, stamp)
			if err == nil && n != nil && sameNeighbor(n, stamp) {
				err = ignoreGone(netlink.NeighDel(n))
			}
			retErr = errors.Join(retErr, err)
		}
		if addedAddress {
			err := namespaceAddress(ns, addr, func(lo netlink.Link, expected *netlink.Addr) error {
				return ignoreGone(netlink.AddrDel(lo, expected))
			})
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := namespaceAddress(ns, addr, func(lo netlink.Link, expected *netlink.Addr) error {
		err := netlink.AddrAdd(lo, expected)
		addedAddress = err == nil
		if errors.Is(err, unix.EEXIST) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	n, err := stampNeighbor(addr, stamp)
	if err != nil {
		return err
	}
	if n == nil {
		mac, err := net.ParseMAC(stamp.MAC)
		if err != nil {
			return err
		}
		n = &netlink.Neigh{LinkIndex: stamp.Bridge, Family: unix.AF_INET, State: netlink.NUD_PERMANENT, IP: addr.AsSlice(), HardwareAddr: mac}
		if err := netlink.NeighAdd(n); err != nil {
			return err
		}
		addedNeighbor = true
	} else if !sameNeighbor(n, stamp) {
		return fmt.Errorf("the neighbor for fleet address %s changed. Restore the owned neighbor or remove the conflict and retry", addr)
	}
	return addFleetRoute(endpointRoute(addr, stamp.Bridge))
}

func container(ctx context.Context, client *docker.Client, project, service, previous string) (*docker.Container, error) {
	if len(previous) == 64 {
		prev, err := client.InspectContainer(ctx, previous)
		if err == nil && localContainer(prev, project, service) && prev.ID == previous {
			return prev, nil
		}
		if err != nil && !docker.IsNotFound(err) {
			return nil, err
		}
	}
	c, err := client.ServiceContainer(ctx, project, service)
	if err != nil {
		return nil, err
	}
	if !localContainer(c, project, service) {
		return nil, errors.New("the service has no running container with a private network namespace")
	}
	return c, nil
}

func localContainer(c *docker.Container, project, service string) bool {
	return len(c.ID) == 64 && c.State.Running && c.State.Pid > 0 &&
		c.Config.Labels[docker.LabelProject] == project && c.Config.Labels[docker.LabelService] == service &&
		c.Config.Labels[docker.LabelOneoff] != "True" &&
		c.HostConfig.NetworkMode != "host" && c.HostConfig.NetworkMode != "none" &&
		!strings.HasPrefix(c.HostConfig.NetworkMode, "container:")
}

// liveStampedContainer distinguishes a known disappearance from incomplete
// engine state. Only the former can release a stamp or establish an empty drain.
func liveStampedContainer(ctx context.Context, client *docker.Client, id string) (*docker.Container, error) {
	c, err := client.InspectContainer(ctx, id)
	switch {
	case docker.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case c.ID != id || c.State.Status == "":
		return nil, fmt.Errorf("the Docker engine returned incomplete state for replica %s", id)
	case !c.State.Running:
		return nil, nil
	}
	return c, nil
}

func namespace(ctx context.Context, client *docker.Client, c *docker.Container) (*os.File, error) {
	ns, err := os.Open("/proc/" + strconv.Itoa(c.State.Pid) + "/ns/net")
	if err != nil {
		return nil, err
	}
	after, err := client.InspectContainer(ctx, c.ID)
	if err != nil || after.ID != c.ID || !after.State.Running ||
		after.State.Pid != c.State.Pid || !after.State.StartedAt.Equal(c.State.StartedAt) {
		_ = ns.Close()
		return nil, errors.New("the fleet replica changed while opening its network namespace")
	}
	return ns, nil
}

func attachment(ctx context.Context, client *docker.Client, c *docker.Container, dockerAddr string) (int, net.HardwareAddr, error) {
	names := make([]string, 0, len(c.NetworkSettings.Networks))
	for n := range c.NetworkSettings.Networks {
		names = append(names, n)
	}
	slices.Sort(names)
	reviewed, _ := netip.ParseAddr(dockerAddr)
	var replacementBridge int
	var replacementMAC net.HardwareAddr
	for _, name := range names {
		ep := c.NetworkSettings.Networks[name]
		if ep == nil || ep.IPAddress == "" || ep.NetworkID == "" {
			continue
		}
		mac, err := net.ParseMAC(ep.MACAddress)
		if err != nil {
			continue
		}
		nw, err := client.InspectNetwork(ctx, ep.NetworkID)
		if err != nil || nw.Driver != "bridge" || len(ep.NetworkID) < 12 {
			continue
		}
		if reviewed.IsValid() && !slices.ContainsFunc(nw.IPAM.Config, func(ipam docker.IPAMConfig) bool {
			subnet, _ := netip.ParsePrefix(ipam.Subnet)
			return subnet.Contains(reviewed)
		}) {
			continue
		}
		bridge := nw.Options["com.docker.network.bridge.name"]
		if bridge == "" {
			bridge = "br-" + ep.NetworkID[:12]
		}
		link, err := netlink.LinkByName(bridge)
		if err == nil && link.Type() == "bridge" {
			if !reviewed.IsValid() || ep.IPAddress == dockerAddr {
				return link.Attrs().Index, mac, nil
			}
			replacementBridge, replacementMAC = link.Attrs().Index, mac
		}
	}
	if replacementBridge != 0 {
		return replacementBridge, replacementMAC, nil
	}
	return 0, nil, bridgeless(ctx, client, c, names)
}

// bridgeless says why a replica has no bridge to stamp: on none at all, as on
// macvlan, ipvlan or an overlay alone, a lasting state with its code and the
// networks it's on (#1060); otherwise, as a bridge it's on changes under it, the
// words alone, as the next reconcile may find it.
func bridgeless(ctx context.Context, client *docker.Client, c *docker.Container, names []string) error {
	on := make([]*dockwellv1.FleetReplicaNetwork, 0, len(names))
	for _, name := range names {
		ep := c.NetworkSettings.Networks[name]
		if ep == nil || ep.NetworkID == "" {
			continue
		}
		nw, err := client.InspectNetwork(ctx, ep.NetworkID)
		if err != nil || nw.Driver == "bridge" {
			return errors.New(problemNoBridge)
		}
		on = append(on, &dockwellv1.FleetReplicaNetwork{Name: name, Driver: nw.Driver})
	}
	return &noBridge{networks: on}
}

// stampRemoval holds a verified removal across inventory reads.
type stampRemoval struct {
	addr     netip.Addr
	stamp    Stamp
	neighbor *netlink.Neigh
	ns       *os.File
}

func readStampRemoval(ctx context.Context, client *docker.Client, address string, was Stamp) (stampRemoval, error) {
	if was.Namespace == 0 {
		return stampRemoval{}, nil
	}
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is4() {
		return stampRemoval{}, errors.New("the journaled fleet address is invalid")
	}
	n, err := stampNeighbor(addr, was)
	if err != nil {
		return stampRemoval{}, err
	}
	r := stampRemoval{addr: addr, stamp: was, neighbor: n}
	c, err := liveStampedContainer(ctx, client, was.Container)
	if err != nil {
		return stampRemoval{}, err
	}
	if c == nil {
		return r, nil
	}
	ns, err := namespace(ctx, client, c)
	if err != nil {
		return stampRemoval{}, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(ns.Fd()), &st); err != nil {
		_ = ns.Close()
		return stampRemoval{}, err
	}
	if st.Dev == was.Device && st.Ino == was.Namespace {
		r.ns = ns
	} else {
		_ = ns.Close()
	}
	return r, nil
}

func (r stampRemoval) close() {
	if r.ns != nil {
		_ = r.ns.Close()
	}
}

func (r stampRemoval) remove() error {
	if !r.addr.IsValid() {
		return nil
	}
	if err := deleteFleetRoute(endpointRoute(r.addr, r.stamp.Bridge)); err != nil {
		return err
	}
	if r.neighbor != nil && sameNeighbor(r.neighbor, r.stamp) {
		if err := ignoreGone(netlink.NeighDel(r.neighbor)); err != nil {
			return err
		}
	}
	if r.ns == nil {
		return nil
	}
	return namespaceAddress(r.ns, r.addr, func(lo netlink.Link, address *netlink.Addr) error {
		return ignoreGone(netlink.AddrDel(lo, address))
	})
}

func removeStamp(ctx context.Context, client *docker.Client, address string, was Stamp) error {
	r, err := readStampRemoval(ctx, client, address, was)
	if err != nil {
		return err
	}
	defer r.close()
	return r.remove()
}

func ignoreGone(err error) error {
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EADDRNOTAVAIL) {
		return nil
	}
	return err
}

var errNamespaceChanged = errors.New("the replica namespace changed during the drain")

type connections struct {
	count int
	peers []string
}

// openConnections reads live TCP streams on the stamped IP and app ports in
// the replica's namespace. An absent container has no open sockets.
func openConnections(ctx context.Context, client *docker.Client, target Target, stamp Stamp, legacy func(socketPair) bool) (connections, error) {
	if stamp.Container == "" {
		return connections{}, nil
	}
	c, err := liveStampedContainer(ctx, client, stamp.Container)
	if err != nil || c == nil {
		return connections{}, err
	}
	ns, err := namespace(ctx, client, c)
	if err != nil {
		return connections{}, err
	}
	defer ns.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(ns.Fd()), &st); err != nil {
		return connections{}, err
	}
	if st.Dev != stamp.Device || st.Ino != stamp.Namespace {
		return connections{}, errNamespaceChanged
	}
	addr, err := netip.ParseAddr(target.Address)
	if err != nil || !addr.Is4() {
		return connections{}, errors.New("the stamped fleet address is invalid")
	}
	return netif.InNetwork(int(ns.Fd()), func() (connections, error) {
		var open connections
		peers := map[string]bool{}
		for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
			sockets, err := netlink.SocketDiagTCP(family)
			if family == unix.AF_INET6 && errors.Is(err, unix.EAFNOSUPPORT) {
				continue
			}
			if err != nil {
				return connections{}, err
			}
			for _, socket := range sockets {
				pair := tcpPair(socket)
				if (pair.local.Addr() == addr || legacy != nil && legacy(pair)) && (len(target.Ports) == 0 || slices.Contains(target.Ports, uint32(socket.ID.SourcePort))) &&
					liveSocket(socket.State) {
					open.count++
					if peer, ok := netip.AddrFromSlice(socket.ID.Destination); ok {
						peers[peer.Unmap().String()] = true
					}
				}
			}
		}
		open.peers = slices.Sorted(maps.Keys(peers))
		return open, nil
	})
}
