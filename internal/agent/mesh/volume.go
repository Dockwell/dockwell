// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockwell/dockwell/internal/agent/fleethttp"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netguard"
)

// VolumeBandwidth is the upper limit, in bytes per second, of a volume copy.
const VolumeBandwidth = 16 << 20

// volumeConnections is how many connections a publication serves at once:
// the copy, and a retry that hears the copy is still running.
const volumeConnections = 4

// volumePath pins a reviewed peer and both addresses for one publication or range.
type volumePath struct {
	server      string
	local, peer netip.Addr
}

// VolumeEndpoints resolves only the endpoints of a currently approved pair.
func (m *Manager) VolumeEndpoints(server string) (local, remote netip.Addr, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.volumeEndpoints(server)
}

func (m *Manager) volumeEndpoints(server string) (local, remote netip.Addr, err error) {
	if !m.running || m.Fake {
		return local, remote, errors.New("the private network is unavailable. Check the network on both servers")
	}
	p, _ := netip.ParsePrefix(m.desired.GetAddress())
	for _, peer := range m.desired.GetPeers() {
		q, _ := netip.ParsePrefix(peer.GetAddress())
		if peer.GetServerId() == server && p.Bits() == 32 && q.Bits() == 32 && p.Addr().Is4() && q.Addr().Is4() && p.Addr() != q.Addr() {
			return p.Addr(), q.Addr(), nil
		}
	}
	return local, remote, errors.New("the servers are not approved peers. Review the private network from Servers")
}

// approvesVolumePath is called with m.mu held. A policy update can revoke a
// route, even if the transfer that requested it is still running.
func (m *Manager) approvesVolumePath(path volumePath) bool {
	if path.server == "" {
		return false
	}
	local, peer, err := m.volumeEndpoints(path.server)
	return err == nil && path.local == local && path.peer == peer
}

func (m *Manager) openVolumePath(ctx context.Context, path volumePath, pull bool) (func() error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.approvesVolumePath(path) {
		return nil, errors.New("the reviewed volume peer is no longer reachable on the private network")
	}
	slot := &m.volumeSource
	if pull {
		slot = &m.volumePull
	}
	if slot.server != "" {
		return nil, errors.New("another volume transfer already holds this server's mesh path")
	}
	*slot = path
	release := func() error {
		*slot = volumePath{}
		if !m.running {
			return nil
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return m.applyFirewall(cleanup, m.lastLocal, false, m.dnsRules)
	}
	err := m.applyFirewall(ctx, m.lastLocal, false, m.dnsRules)
	if loaded := m.loaded.Load(); err == nil && (loaded == nil || loaded.agent.match() == "" || !loaded.agent.current()) {
		err = errors.New("the firewall couldn't identify the agent's cgroup. Run the agent in a dedicated cgroup v2 service")
	}
	if err != nil {
		return nil, errors.Join(err, release())
	}
	return sync.OnceValue(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		return release()
	}), nil
}

func writeVolumeRules(b *strings.Builder, iface string, sockets ingressSockets, output bool) {
	who := sockets.agent.match()
	if who == "" {
		return
	}
	const accept = "meta mark set meta mark | %#x accept\n"
	for _, pull := range []bool{false, true} {
		path := sockets.volumeSource
		if pull {
			path = sockets.volumePull
		}
		if path.server == "" {
			continue
		}
		hook, from, to := "iifname", path.peer, path.local
		if output {
			hook, from, to = "oifname", path.local, path.peer
		}
		endpoints := fmt.Sprintf("%s %s ip saddr %s ip daddr %s", hook, iface, from, to)
		if pull == output {
			request := fmt.Sprintf("%s tcp dport %d ct direction original", endpoints, fleet.VolumePort)
			// The handshake ACK can still see a request socket. Check the
			// cgroup on the first SYN and conntrack on subsequent packets.
			fmt.Fprintf(b, "%s ct state new tcp flags & (fin | syn | rst | ack) == syn %s "+accept, request, who, nftables.MeshIngressMark)
			fmt.Fprintf(b, "%s ct state established,related "+accept, request, nftables.MeshIngressMark)
		} else {
			fmt.Fprintf(b, "%s tcp sport %d ct state established ct direction reply "+accept, endpoints, fleet.VolumePort, nftables.MeshIngressMark)
		}
	}
}

// volumeDialer only bypasses the general dial guard for one literal mesh tuple.
// The caller adds the move's ticket to the HTTP request on that connection.
func volumeDialer(local, peer netip.Addr, approved func() bool) netguard.DialFunc {
	to := netip.AddrPortFrom(peer, fleet.VolumePort)
	d := net.Dialer{LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(local, 0)), Timeout: 10 * time.Second}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		asked, err := netip.ParseAddrPort(address)
		if (network != "tcp" && network != "tcp4") || err != nil || asked != to || !approved() {
			return nil, errors.New("the volume dial doesn't match the reviewed private path")
		}
		return d.DialContext(ctx, "tcp4", to.String())
	}
}

func (m *Manager) volumeDialer(path volumePath) netguard.DialFunc {
	return volumeDialer(path.local, path.peer, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.volumePull == path && m.approvesVolumePath(path)
	})
}

// PublishVolume serves exactly one file to an authenticated WireGuard peer for
// the lifetime of the publication. The caller closes it before reusing the port.
func PublishVolume(local, peer netip.Addr, ticket []byte, file io.ReaderAt, size int64) (func(), error) {
	return serveVolume(local, peer, ticket, file, size, nil)
}

func serveVolume(local, peer netip.Addr, ticket []byte, file io.ReaderAt, size int64, sent *atomic.Int64) (func(), error) {
	if !local.Is4() || !peer.Is4() || len(ticket) != sha256.Size {
		return nil, errors.New("invalid volume publication")
	}
	authorization := []byte(base64.RawURLEncoding.EncodeToString(ticket))
	limit := make(chan struct{}, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote, _ := netip.ParseAddrPort(r.RemoteAddr)
		if remote.Addr() != peer || r.Method != http.MethodGet || r.URL.RequestURI() != "/volume" ||
			subtle.ConstantTimeCompare(authorization, []byte(r.Header.Get("Authorization"))) != 1 {
			http.NotFound(w, r)
			return
		}
		select {
		case limit <- struct{}{}:
			defer func() { <-limit }()
		default:
			http.Error(w, "the volume is already being copied", http.StatusTooManyRequests)
			return
		}
		paced := &volumeResponse{ResponseWriter: w, start: time.Now(), ctx: r.Context(), sent: sent}
		fleethttp.ServeRange(paced, r, io.NewSectionReader(file, 0, size))
	})
	// The server a build transfer uses, on the volume port: one bodyless request
	// per connection, and only from the reviewed peer. A second connection still
	// hears that the volume is already being copied.
	s, _, err := fleethttp.Listen(context.Background(), local.String(), fleet.VolumePort, fleethttp.Options{
		Admit:        func(addr netip.Addr) bool { return addr == peer },
		Connections:  volumeConnections,
		WriteTimeout: 20 * time.Minute,
	}, handler)
	if err != nil {
		return nil, fmt.Errorf("can't publish the volume on the private network: %w", err)
	}
	return s.Close, nil
}

func (m *Manager) publishVolume(ctx context.Context, path volumePath, ticket []byte, file io.ReaderAt, size int64, sent *atomic.Int64) (func(), error) {
	closeListener, err := serveVolume(path.local, path.peer, ticket, file, size, sent)
	if err != nil {
		return nil, err
	}
	release, err := m.openVolumePath(ctx, path, false)
	if err != nil {
		closeListener()
		return nil, err
	}
	return sync.OnceFunc(func() {
		_ = release()
		closeListener()
	}), nil
}

// ReceiveVolume appends missing bytes to a partial file. It checks the checksum
// of the entire file, including the saved prefix, before the caller can use it.
func ReceiveVolume(ctx context.Context, local, peer netip.Addr, ticket []byte, file *os.File, size int64, digest []byte) error {
	_, err := receiveVolumeChunk(ctx, peer, ticket, file, size, size, digest, volumeDialer(local, peer, local.Is4))
	return err
}

func receiveVolumeChunk(ctx context.Context, peer netip.Addr, ticket []byte, file *os.File, size, chunk int64, digest []byte, dial netguard.DialFunc) (int64, error) {
	if !peer.Is4() || len(ticket) != sha256.Size || len(digest) != sha256.Size || size < 0 {
		return 0, errors.New("invalid volume receipt")
	}
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if info.Size() > size {
		return 0, errors.New("the partial volume copy is larger than the reviewed archive")
	}
	offset := info.Size()
	if offset < size {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return 0, err
		}
		end := min(size, offset+chunk)
		if err := receiveRange(ctx, peer, ticket, file, offset, end, size, dial); err != nil {
			return 0, err
		}
		offset = end
	}
	if offset == size {
		return offset, verifyVolume(file, size, digest)
	}
	return offset, file.Sync()
}

func verifyVolume(file *os.File, size int64, digest []byte) error {
	h := sha256.New()
	n, err := io.Copy(h, io.NewSectionReader(file, 0, size))
	if err != nil {
		return err
	}
	if n != size || subtle.ConstantTimeCompare(h.Sum(nil), digest) != 1 {
		return errors.Join(errors.New("the volume checksum differs. Retry the copy from the source"), file.Truncate(0))
	}
	return file.Sync()
}

func receiveRange(ctx context.Context, peer netip.Addr, ticket []byte, w io.Writer, offset, end, size int64, dial netguard.DialFunc) error {
	tr := &http.Transport{DialContext: dial, DisableKeepAlives: true, ResponseHeaderTimeout: 10 * time.Second}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	url := "http://" + netip.AddrPortFrom(peer, fleet.VolumePort).String() + "/volume"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", base64.RawURLEncoding.EncodeToString(ticket))
	req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-"+strconv.FormatInt(end-1, 10))
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("can't reach the source volume over the private network: %w", err)
	}
	defer res.Body.Close()
	want := fmt.Sprintf("bytes %d-%d/%d", offset, end-1, size)
	if res.StatusCode != http.StatusPartialContent || res.Header.Get("Content-Range") != want || res.ContentLength != end-offset {
		return fmt.Errorf("the source refused the requested volume range (HTTP %d). Check the transfer and retry", res.StatusCode)
	}
	start := time.Now()
	buf := make([]byte, 128<<10)
	for copied := int64(0); copied < end-offset; {
		n, err := io.ReadFull(res.Body, buf[:min(int64(len(buf)), end-offset-copied)])
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			copied += int64(n)
		}
		if err != nil {
			return fmt.Errorf("the volume copy was interrupted at byte %d: %w", offset+copied, err)
		}
		if err := waitVolumeRate(ctx, start, copied); err != nil {
			return err
		}
	}
	return nil
}

type volumeResponse struct {
	http.ResponseWriter
	start   time.Time
	ctx     context.Context //nolint:containedctx // belongs to a single HTTP response
	written int64
	sent    *atomic.Int64
}

func (w *volumeResponse) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.written += int64(n)
	if w.sent != nil {
		w.sent.Add(int64(n))
	}
	if err == nil {
		err = waitVolumeRate(w.ctx, w.start, w.written)
	}
	return n, err
}

func waitVolumeRate(ctx context.Context, start time.Time, written int64) error {
	delay := time.Duration(written/VolumeBandwidth)*time.Second +
		time.Duration(written%VolumeBandwidth)*time.Second/VolumeBandwidth - time.Since(start)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type endpointReservation struct {
	service string
	until   time.Time
}

// reserveEndpoint holds a bridge address for a reviewed move and checks it
// again before cutover. The data path remains closed until the app starts.
func (m *Manager) reserveEndpoint(ctx context.Context, project, service, expected string) (string, error) {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	name := defaultBridgePrefix + project
	req := &docker.NetworkCreate{Name: name, Driver: "bridge"}
	if err := m.ConfigureNetwork(ctx, req, project); err != nil {
		return "", err
	}
	if req.IPAM == nil {
		return "", errors.New("the destination has no private bridge for linked apps")
	}
	subnet, err := netip.ParsePrefix(req.Labels[labelSubnet])
	if err != nil || !subnet.Addr().Is4() || subnet.Bits() != 26 {
		return "", errors.New("the private bridge has no usable address pool")
	}
	current, err := m.Docker.NetworkNamed(ctx, name)
	if err != nil && !docker.IsNotFound(err) {
		return "", err
	}
	used := map[netip.Addr]bool{}
	if current != nil {
		if current.Labels[labelSubnet] != subnet.String() || current.Labels[labelScope] != req.Labels[labelScope] {
			return "", errors.New("the destination bridge differs from its private address allocation. Check the mesh before moving")
		}
		for _, c := range current.Containers {
			addr, _ := netip.ParsePrefix(c.IPv4Address)
			used[addr.Addr()] = true
		}
	}
	base := subnet.Addr().As4()
	now := time.Now()
	for address, r := range m.endpoints {
		if !now.Before(r.until) {
			delete(m.endpoints, address)
		}
	}
	owner := project + "/" + service
	var chosen string
	for offset := byte(62); offset >= 2; offset-- {
		next := base
		next[3] += offset
		ip := netip.AddrFrom4(next)
		address := ip.String()
		if used[ip] || expected != "" && address != expected {
			continue
		}
		held, reserved := m.endpoints[address]
		if reserved && held.service != owner {
			continue
		}
		if chosen == "" || reserved {
			chosen = address
		}
		if reserved {
			break
		}
	}
	if chosen != "" {
		if m.endpoints == nil {
			m.endpoints = make(map[string]endpointReservation)
		}
		m.endpoints[chosen] = endpointReservation{service: owner, until: now.Add(time.Hour)}
		return chosen, nil
	}
	if expected != "" {
		return "", errors.New("the reviewed private address is no longer available. Review the move again before stopping the service")
	}
	return "", errors.New("the destination bridge has no free address for the linked service")
}
