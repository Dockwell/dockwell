// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// shadowInterface is the WireGuard link's name inside a shadow namespace.
// Each shadow has its own namespace, so the name never clashes.
const shadowInterface = "dw-shadow"

var errShadowClosed = errors.New("the shadow tunnel is closed")

// shadowTunnel is a WireGuard interface in an unnamed network namespace that
// only one locked thread of this process holds (#1031). No descriptor refers
// to the namespace between operations, so a child caught between fork and
// exec, which copies the descriptor table and only the forking thread, holds
// nothing of it. Its UDP socket lives in the namespace that created it, so
// nothing but that socket appears there.
type shadowTunnel struct {
	mu         sync.Mutex
	closed     bool
	work       chan func()
	done       chan struct{}
	thread     int
	listenPort int
}

// openShadow creates a shadow tunnel with the given lease key, a /32 address
// and the MTU. The calling goroutine's network namespace owns the UDP socket:
// WireGuard binds it in the namespace of the netlink socket that sends
// RTM_NEWLINK, while IFLA_NET_NS_PID puts the interface in the shadow.
func openShadow(address netip.Addr, mtu int, key *wgtypes.Key) (*shadowTunnel, error) {
	if !address.Is4() {
		return nil, fmt.Errorf("give the shadow tunnel an IPv4 address, not %s", address)
	}
	s := &shadowTunnel{work: make(chan func()), done: make(chan struct{})}
	ready := make(chan error, 1)
	go s.hold(ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	link := &netlink.GenericLink{
		LinkAttrs: netlink.LinkAttrs{Name: shadowInterface, MTU: mtu, Namespace: netlink.NsPid(s.thread)},
		LinkType:  "wireguard",
	}
	// Pin the thread so the netlink socket LinkAdd opens is in the same
	// namespace as the caller; that namespace becomes WireGuard's
	// creating_net and owns the UDP socket. LinkAdd then looks the name up
	// in the caller's namespace, so its index is never used.
	runtime.LockOSThread()
	err := netlink.LinkAdd(link)
	runtime.UnlockOSThread()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create WireGuard in the shadow namespace held by thread %d: %w", s.thread, err), s.Close())
	}
	port, err := shadowDo(s, func() (int, error) { return configureShadow(address, key) })
	if err != nil {
		return nil, errors.Join(err, s.Close())
	}
	s.listenPort = port
	return s, nil
}

// hold moves a locked thread into a new network namespace and runs work
// there until Close. The goroutine returns with the thread still locked, so
// Go retires the thread and with it the last reference to the namespace.
func (s *shadowTunnel) hold(ready chan<- error) {
	runtime.LockOSThread()
	if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
		ready <- fmt.Errorf("create the shadow network namespace: %w", err)
		return
	}
	s.thread = unix.Gettid()
	ready <- nil
	defer close(s.done)
	for fn := range s.work {
		fn()
	}
}

// shadowDo runs fn on the thread inside the shadow namespace. Sockets fn
// opens are in the shadow; it closes them before it returns.
func shadowDo[T any](s *shadowTunnel, fn func() (T, error)) (T, error) {
	var out T
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return out, errShadowClosed
	}
	var err error
	finished := make(chan struct{})
	s.work <- func() {
		defer close(finished)
		out, err = fn()
	}
	<-finished
	return out, err
}

// ListenPort is the UDP port WireGuard bound in the creating namespace.
func (s *shadowTunnel) ListenPort() int { return s.listenPort }

// Thread is the ID of the thread holding the namespace, for
// /proc/self/task/<thread>/ns/net.
func (s *shadowTunnel) Thread() int { return s.thread }

// Close deletes the interface, which closes its UDP socket at once, and lets
// the holding thread go. The kernel then tears the namespace down.
func (s *shadowTunnel) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	var err error
	finished := make(chan struct{})
	s.work <- func() {
		defer close(finished)
		link, lookupErr := netlink.LinkByName(shadowInterface)
		var missing netlink.LinkNotFoundError
		switch {
		case errors.As(lookupErr, &missing):
		case lookupErr != nil:
			err = fmt.Errorf("find the shadow tunnel to delete it: %w", lookupErr)
		default:
			if delErr := netlink.LinkDel(link); delErr != nil {
				err = fmt.Errorf("delete the shadow tunnel: %w", delErr)
			}
		}
	}
	<-finished
	s.closed = true
	close(s.work)
	<-s.done
	return err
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
		return 0, fmt.Errorf("give the shadow tunnel its address %s: %w", address, err)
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

// shadowPeer is the far end of one leg inside the shadow.
type shadowPeer struct {
	key       wgtypes.Key
	endpoint  netip.AddrPort
	inner     netip.Addr
	keepalive bool
}

// addShadowPeer gives the shadow a peer at its candidate endpoint and a /32
// route to its inner address. The shadow has no other route.
func (s *shadowTunnel) addShadowPeer(p shadowPeer) error {
	_, err := shadowDo(s, func() (struct{}, error) {
		client, err := wgctrl.New()
		if err != nil {
			return struct{}{}, fmt.Errorf("open WireGuard control in the shadow namespace: %w", err)
		}
		defer client.Close()
		var keepalive time.Duration
		if p.keepalive {
			keepalive = time.Second
		}
		inner := net.IPNet{IP: net.IP(p.inner.AsSlice()), Mask: net.CIDRMask(32, 32)}
		peer := wgtypes.PeerConfig{
			PublicKey: p.key, AllowedIPs: []net.IPNet{inner}, ReplaceAllowedIPs: true, PersistentKeepaliveInterval: &keepalive,
		}
		if p.endpoint.Port() != 0 {
			peer.Endpoint = net.UDPAddrFromAddrPort(p.endpoint)
		}
		if err := client.ConfigureDevice(shadowInterface, wgtypes.Config{Peers: []wgtypes.PeerConfig{peer}}); err != nil {
			return struct{}{}, fmt.Errorf("add shadow peer %s at %s: %w", p.inner, p.endpoint, err)
		}
		link, err := netlink.LinkByName(shadowInterface)
		if err != nil {
			return struct{}{}, fmt.Errorf("find the shadow tunnel: %w", err)
		}
		route := &netlink.Route{LinkIndex: link.Attrs().Index, Dst: &inner, Scope: netlink.SCOPE_LINK}
		if err := netlink.RouteReplace(route); err != nil {
			return struct{}{}, fmt.Errorf("route %s through the shadow tunnel: %w", p.inner, err)
		}
		return struct{}{}, nil
	})
	return err
}

// shadowPeerState is what the shadow's WireGuard reports for one peer.
type shadowPeerState struct {
	endpoint  string
	handshake time.Time
	rx, tx    int64
}

func (s *shadowTunnel) peers() (map[wgtypes.Key]shadowPeerState, error) {
	return shadowDo(s, func() (map[wgtypes.Key]shadowPeerState, error) {
		client, err := wgctrl.New()
		if err != nil {
			return nil, fmt.Errorf("open WireGuard control in the shadow namespace: %w", err)
		}
		defer client.Close()
		device, err := client.Device(shadowInterface)
		if err != nil {
			return nil, fmt.Errorf("read the shadow tunnel: %w", err)
		}
		out := make(map[wgtypes.Key]shadowPeerState, len(device.Peers))
		for i := range device.Peers {
			p := &device.Peers[i]
			state := shadowPeerState{handshake: p.LastHandshakeTime, rx: p.ReceiveBytes, tx: p.TransmitBytes}
			if p.Endpoint != nil {
				state.endpoint = p.Endpoint.String()
			}
			out[p.PublicKey] = state
		}
		return out, nil
	})
}

// restartShadowPeer removes and adds a peer again. WireGuard sends at most
// one handshake initiation per peer every 5 s, so an initiation that arrived
// before the far end had steered its tuple would otherwise cost the proof
// its 3 s handshake bound. A new peer initiates at once.
func (s *shadowTunnel) restartShadowPeer(p shadowPeer) error {
	_, err := shadowDo(s, func() (struct{}, error) {
		client, err := wgctrl.New()
		if err != nil {
			return struct{}{}, fmt.Errorf("open WireGuard control in the shadow namespace: %w", err)
		}
		defer client.Close()
		if err := client.ConfigureDevice(shadowInterface, wgtypes.Config{Peers: []wgtypes.PeerConfig{{PublicKey: p.key, Remove: true}}}); err != nil {
			return struct{}{}, fmt.Errorf("remove shadow peer %s to initiate again: %w", p.inner, err)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return err
	}
	return s.addShadowPeer(p)
}
