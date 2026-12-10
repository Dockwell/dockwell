// SPDX-License-Identifier: AGPL-3.0-only

package serve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
)

const (
	envTest            = "DOCKWELL_TEST"
	envTestHTTPListen  = "DOCKWELL_TEST_HTTP_LISTEN"
	envTestHTTPSListen = "DOCKWELL_TEST_HTTPS_LISTEN"
)

// TestEnvEnabled reports whether a boolean environment variable such as
// DOCKWELL_TEST is enabled, using the same rule as internal/cli's isSet.
func TestEnvEnabled(v string) bool {
	return v != "" && v != "0" && v != "false"
}

// listenWithEnv listens on addr, honoring DOCKWELL_TEST_HTTP_LISTEN (port 80)
// and DOCKWELL_TEST_HTTPS_LISTEN (port 443) only when DOCKWELL_TEST is set and
// addr uses a wildcard host. Production never hits the override path.
func listenWithEnv(ctx context.Context, addr string, getenv func(string) string) (net.Listener, error) {
	if envName, raw, ipv4Only, ok := testOverrideFor(addr, getenv); ok {
		return listenOverride(ctx, addr, envName, raw, ipv4Only)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("can't listen on %s: %w", addr, err)
	}
	return ln, nil
}

func testOverrideFor(addr string, getenv func(string) string) (envName, raw string, ipv4Only, ok bool) {
	if !TestEnvEnabled(getenv(envTest)) {
		return "", "", false, false
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", false, false
	}
	switch host {
	case "", "::":
		ipv4Only = false
	case "0.0.0.0":
		ipv4Only = true
	default:
		return "", "", false, false
	}
	switch port {
	case "80":
		envName = envTestHTTPListen
	case "443":
		envName = envTestHTTPSListen
	default:
		return "", "", false, false
	}
	raw = strings.TrimSpace(getenv(envName))
	if raw == "" {
		return "", "", false, false
	}
	return envName, raw, ipv4Only, true
}

func listenOverride(ctx context.Context, addr, envName, raw string, ipv4Only bool) (net.Listener, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("can't listen on %s: %w", addr, err)
	}
	addrs, err := parseOverrideAddrs(envName, raw, ipv4Only)
	if err != nil {
		return nil, err
	}
	var (
		lc  net.ListenConfig
		lns = make([]net.Listener, 0, len(addrs))
	)
	for _, ip := range addrs {
		network := "tcp4"
		if ip.Is6() {
			network = "tcp6"
		}
		target := net.JoinHostPort(ip.String(), port)
		ln, err := lc.Listen(ctx, network, target)
		if err != nil {
			for _, open := range lns {
				_ = forkSafe{open}.Close()
			}
			return nil, fmt.Errorf("can't listen on %s (from %s=%q, target %s): %w", addr, envName, raw, target, err)
		}
		lns = append(lns, ln)
	}
	if len(lns) == 1 {
		return lns[0], nil
	}
	return newMultiListener(lns), nil
}

func parseOverrideAddrs(envName, raw string, ipv4Only bool) ([]netip.Addr, error) {
	var addrs []netip.Addr
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ip, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("%s=%q has invalid IP %q: %w", envName, raw, part, err)
		}
		ip = ip.Unmap()
		if ipv4Only && !ip.Is4() {
			continue
		}
		if !slices.Contains(addrs, ip) {
			addrs = append(addrs, ip)
		}
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%s=%q has no matching listen addresses", envName, raw)
	}
	return addrs, nil
}

type accepted struct {
	conn net.Conn
	err  error
}

type multiListener struct {
	lns    []net.Listener
	ch     chan accepted
	closed chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
}

func newMultiListener(lns []net.Listener) *multiListener {
	m := &multiListener{
		lns:    lns,
		ch:     make(chan accepted),
		closed: make(chan struct{}),
	}
	for _, ln := range lns {
		m.wg.Add(1)
		go func(l net.Listener) {
			defer m.wg.Done()
			for {
				conn, err := l.Accept()
				if err != nil {
					select {
					case <-m.closed:
						return
					default:
					}
					if errors.Is(err, net.ErrClosed) {
						return
					}
					select {
					case m.ch <- accepted{err: err}:
					case <-m.closed:
						return
					}
					continue
				}
				select {
				case m.ch <- accepted{conn: conn}:
				case <-m.closed:
					_ = conn.Close()
					return
				}
			}
		}(ln)
	}
	return m
}

func (m *multiListener) Accept() (net.Conn, error) {
	select {
	case <-m.closed:
		return nil, net.ErrClosed
	case res := <-m.ch:
		return res.conn, res.err
	}
}

func (m *multiListener) Close() error {
	var firstErr error
	m.once.Do(func() {
		close(m.closed)
		for _, ln := range m.lns {
			if err := (forkSafe{ln}).Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		m.wg.Wait()
	})
	return firstErr
}

func (m *multiListener) Addr() net.Addr {
	return m.lns[0].Addr()
}
