// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetaddr installs the kernel state for direct fleet upstreams.
package fleetaddr

import (
	"context"
	"errors"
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

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/netif"
)

const routeProtocol = 187

// Target names one service replica's reviewed address and app ports.
type Target struct {
	Address       string   `json:"address"`
	Environment   string   `json:"environment"`
	Service       string   `json:"service"`
	Container     string   `json:"container,omitempty"`
	DockerAddress string   `json:"docker_address,omitempty"`
	Ports         []uint32 `json:"ports"`
	Draining      bool     `json:"draining,omitempty"`
}

// Stamp holds the kernel route's owner and the attached Docker bridge.
type Stamp struct {
	Container string
	Bridge    int
}

func prefix(addr netip.Addr) *net.IPNet {
	return &net.IPNet{IP: addr.AsSlice(), Mask: net.CIDRMask(32, 32)}
}

// Probe verifies namespace setup and route and neighbor privileges on a scratch
// network. It leaves the host's network state alone.
func Probe() error {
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
		err = probeNetwork()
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

func route(addr netip.Addr, bridge int, mac net.HardwareAddr) error {
	n := &netlink.Neigh{LinkIndex: bridge, Family: unix.AF_INET, State: netlink.NUD_PERMANENT, IP: addr.AsSlice(), HardwareAddr: mac}
	if err := netlink.NeighSet(n); err != nil {
		return err
	}
	return netlink.RouteReplace(&netlink.Route{Dst: prefix(addr), LinkIndex: bridge, Scope: netlink.SCOPE_LINK, Protocol: routeProtocol})
}

// Install stamps an address into the current running instance of a managed
// service. A previous running instance keeps its address through a rollout.
func Install(ctx context.Context, client *docker.Client, target Target, was Stamp) (Stamp, error) {
	addr, err := netip.ParseAddr(target.Address)
	if err != nil || !addr.Is4() || !addr.IsPrivate() || target.Environment == "" || target.Service == "" {
		return Stamp{}, errors.New("the fleet target has no valid private IPv4 address or service")
	}
	project := docker.Project(target.Environment)
	preferred := was.Container
	if preferred == "" {
		preferred = target.Container
	}
	c, err := container(ctx, client, project, target.Service, preferred)
	if err != nil {
		return Stamp{}, err
	}
	bridge, mac, err := attachment(ctx, client, c, target.DockerAddress)
	if err != nil {
		return Stamp{}, err
	}
	ns, err := namespace(ctx, client, c)
	if err != nil {
		return Stamp{}, err
	}
	defer ns.Close()
	if _, err := netif.InNetwork(int(ns.Fd()), func() (struct{}, error) {
		lo, err := netlink.LinkByName("lo")
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, netlink.AddrReplace(lo, &netlink.Addr{IPNet: prefix(addr)})
	}); err != nil {
		return Stamp{}, err
	}
	if err := route(addr, bridge, mac); err != nil {
		return Stamp{}, err
	}
	return Stamp{Container: c.ID, Bridge: bridge}, nil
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
	return 0, nil, errors.New("the fleet replica has no suitable Docker bridge")
}

// Remove deletes the owned host mapping and the address in its old namespace.
func Remove(ctx context.Context, client *docker.Client, address string, was Stamp) error {
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is4() {
		return nil
	}
	var routeErr, neighErr, addrErr error
	if was.Bridge != 0 {
		routeErr = ignoreGone(netlink.RouteDel(&netlink.Route{Dst: prefix(addr), LinkIndex: was.Bridge, Protocol: routeProtocol}))
		neighErr = ignoreGone(netlink.NeighDel(&netlink.Neigh{LinkIndex: was.Bridge, Family: unix.AF_INET, IP: addr.AsSlice()}))
	}
	if was.Container != "" {
		c, err := client.InspectContainer(ctx, was.Container)
		if err == nil && c.ID == was.Container && c.State.Running {
			ns, err := namespace(ctx, client, c)
			if err == nil {
				defer ns.Close()
				_, addrErr = netif.InNetwork(int(ns.Fd()), func() (struct{}, error) {
					lo, err := netlink.LinkByName("lo")
					if err != nil {
						return struct{}{}, err
					}
					return struct{}{}, ignoreGone(netlink.AddrDel(lo, &netlink.Addr{IPNet: prefix(addr)}))
				})
			}
		}
	}
	return errors.Join(routeErr, neighErr, addrErr)
}

func ignoreGone(err error) error {
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EADDRNOTAVAIL) {
		return nil
	}
	return err
}

type connections struct {
	count int
	peers []string
}

// openConnections reads live TCP streams on the stamped IP and app ports in
// the replica's namespace. An absent container has no open sockets.
func openConnections(ctx context.Context, client *docker.Client, target Target, stamp Stamp) (connections, error) {
	if stamp.Container == "" {
		return connections{}, nil
	}
	c, err := client.InspectContainer(ctx, stamp.Container)
	if docker.IsNotFound(err) || err == nil && !c.State.Running {
		return connections{}, nil
	}
	if err != nil {
		return connections{}, err
	}
	ns, err := namespace(ctx, client, c)
	if err != nil {
		return connections{}, err
	}
	defer ns.Close()
	addr, err := netip.ParseAddr(target.Address)
	if err != nil || !addr.Is4() {
		return connections{}, errors.New("the stamped fleet address is invalid")
	}
	return netif.InNetwork(int(ns.Fd()), func() (connections, error) {
		const (
			timeWait = 6
			closed   = 7
			listen   = 10
		)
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
				a, _ := netip.AddrFromSlice(socket.ID.Source)
				if a.Unmap() == addr && slices.Contains(target.Ports, uint32(socket.ID.SourcePort)) &&
					socket.State != timeWait && socket.State != closed && socket.State != listen {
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
