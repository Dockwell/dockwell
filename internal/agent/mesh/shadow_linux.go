// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"github.com/dockwell/dockwell/internal/netif"
)

// shadowInterface is the WireGuard link's name inside a shadow namespace.
// Each shadow has its own namespace, so the name never clashes.
const shadowInterface = "dw-shadow"

// shadowTunnel is a WireGuard interface in an unnamed network namespace that
// only this process holds, through a close-on-exec descriptor. Its UDP socket
// lives in the namespace that created it, so nothing but that socket appears
// there. Spike for #1031: no production code calls it yet.
type shadowTunnel struct {
	namespace  *os.File
	listenPort int
}

// openShadow creates a shadow tunnel with the given lease key, a /32 address
// and the MTU. The calling goroutine's network namespace owns the UDP socket:
// WireGuard binds it in the namespace of the netlink socket that sends
// RTM_NEWLINK, while IFLA_NET_NS_FD puts the interface in the shadow.
func openShadow(address netip.Addr, mtu int, key *wgtypes.Key) (*shadowTunnel, error) {
	if !address.Is4() {
		return nil, fmt.Errorf("give the shadow tunnel an IPv4 address, not %s", address)
	}
	namespace, err := newShadowNamespace()
	if err != nil {
		return nil, err
	}
	link := &netlink.GenericLink{
		LinkAttrs: netlink.LinkAttrs{
			Name: shadowInterface, MTU: mtu, Namespace: netlink.NsFd(namespace.Fd()),
		},
		LinkType: "wireguard",
	}
	// Pin the thread so the netlink socket LinkAdd opens is in the same
	// namespace as the caller; that namespace becomes WireGuard's
	// creating_net and owns the UDP socket.
	runtime.LockOSThread()
	err = netlink.LinkAdd(link)
	runtime.UnlockOSThread()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create WireGuard in the shadow namespace: %w", err), namespace.Close())
	}

	port, err := netif.InNetwork(int(namespace.Fd()), func() (int, error) {
		return configureShadow(address, key)
	})
	if err != nil {
		return nil, errors.Join(err, namespace.Close())
	}
	return &shadowTunnel{namespace: namespace, listenPort: port}, nil
}

// ListenPort is the UDP port WireGuard bound in the creating namespace.
func (s *shadowTunnel) ListenPort() int { return s.listenPort }

// Close drops this process's hold on the namespace. When no descriptor or
// task refers to it any more, the kernel tears it down, deletes the
// interface and with it the UDP socket.
func (s *shadowTunnel) Close() error {
	return s.namespace.Close()
}

func newShadowNamespace() (*os.File, error) {
	type result struct {
		ns  *os.File
		err error
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		host, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			runtime.UnlockOSThread()
			done <- result{err: fmt.Errorf("open the current network namespace: %w", err)}
			return
		}
		defer host.Close()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			done <- result{err: fmt.Errorf("create the shadow network namespace: %w", err)}
			return
		}
		// os.Open sets O_CLOEXEC atomically. The namespace has no name or
		// bind mount, so this descriptor is its only reference once the
		// thread leaves.
		ns, openErr := os.Open("/proc/thread-self/ns/net")
		if err := unix.Setns(int(host.Fd()), unix.CLONE_NEWNET); err != nil {
			if ns != nil {
				_ = ns.Close()
			}
			// A goroutine exiting with its thread locked retires that thread,
			// so the thread stuck in the shadow is never reused.
			done <- result{err: fmt.Errorf("leave the shadow network namespace: %w", err)}
			return
		}
		runtime.UnlockOSThread()
		if openErr != nil {
			done <- result{err: fmt.Errorf("hold the shadow network namespace: %w", openErr)}
			return
		}
		done <- result{ns: ns}
	}()
	r := <-done
	return r.ns, r.err
}

// configureShadow runs inside the shadow namespace.
func configureShadow(address netip.Addr, key *wgtypes.Key) (int, error) {
	// A new namespace may inherit IPv4 forwarding from the initial one.
	for _, name := range []string{"/proc/sys/net/ipv4/ip_forward", "/proc/sys/net/ipv6/conf/all/forwarding"} {
		if err := os.WriteFile(name, []byte("0\n"), 0o600); err != nil && (!errors.Is(err, os.ErrNotExist) || name == "/proc/sys/net/ipv4/ip_forward") {
			return 0, fmt.Errorf("turn off forwarding in the shadow namespace through %s: %w", name, err)
		}
	}
	link, err := netlink.LinkByName(shadowInterface)
	if err != nil {
		return 0, fmt.Errorf("find the WireGuard link in the shadow namespace: %w", err)
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(address.AsSlice()), Mask: net.CIDRMask(32, 32)}}
	if err := netlink.AddrAdd(link, addr); err != nil {
		return 0, fmt.Errorf("give the shadow tunnel its address: %w", err)
	}
	client, err := wgctrl.New()
	if err != nil {
		return 0, fmt.Errorf("open WireGuard control in the shadow namespace: %w", err)
	}
	defer client.Close()
	// Port 0 asks the kernel to choose; the socket only exists once the
	// interface is up, so the port reads as 0 until then.
	var automaticPort int
	if err := client.ConfigureDevice(shadowInterface, wgtypes.Config{PrivateKey: key, ListenPort: &automaticPort}); err != nil {
		return 0, fmt.Errorf("set the shadow lease key and an automatic port: %w", err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return 0, fmt.Errorf("bring up the shadow tunnel: %w", err)
	}
	device, err := client.Device(shadowInterface)
	if err != nil {
		return 0, fmt.Errorf("read the shadow tunnel's UDP port: %w", err)
	}
	if device.ListenPort == 0 {
		return 0, errors.New("the shadow tunnel is up without a UDP port")
	}
	return device.ListenPort, nil
}
