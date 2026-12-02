// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dockwell/dockwell/internal/ingress"
)

const (
	fleetHealthServer = "dockwell_fleet_health"
	fleetHealthPort   = 1054
	fleetHealthPorts  = 8
	fleetServingDir   = "serving"
	fleetCheckEvery   = 500 * time.Millisecond
	fleetCheckTimeout = 400 * time.Millisecond
)

type activeFleetHealth struct {
	Upstream string              `json:"upstream"`
	URI      string              `json:"uri"`
	Interval string              `json:"interval"`
	Timeout  string              `json:"timeout"`
	Headers  map[string][]string `json:"headers"`
}

func fleetChecks(dial, uri string) *healthChecks {
	h := fleetPassive()
	h.Active = &activeFleetHealth{
		Upstream: dial, URI: uri, Interval: fleetCheckEvery.String(), Timeout: fleetCheckTimeout.String(),
		Headers: map[string][]string{"Dockwell-Upstream": {"{http.reverse_proxy.active.target_upstream}"}},
	}
	return h
}

func directFleetTransport() *transport {
	t := fleetTransport()
	t.KeepAlive = &keepAlive{IdleConnTimeout: "3s"}
	return t
}

func (c *Caddy) fleetHealthAddress() string {
	port := c.FleetHealthPort
	if port == 0 {
		port = int(c.fleetPort.Load())
		if port == 0 {
			port = fleetHealthPort
		}
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

// chooseFleetPort checks the first unused loopback port for a new listener.
// Caddy remains the authority on whether the load can bind it.
func (c *Caddy) chooseFleetPort() error {
	if c.FleetHealthPort != 0 || c.fleetPort.Load() != 0 {
		return nil
	}
	return c.chooseFleetPortAfter(fleetHealthPort - 1)
}

func (c *Caddy) chooseFleetPortAfter(rejected int32) error {
	for port := rejected + 1; port < fleetHealthPort+fleetHealthPorts; port++ {
		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IP{127, 0, 0, 1}, Port: int(port)})
		if err == nil {
			_ = ln.Close()
			c.fleetPort.CompareAndSwap(0, port)
			return nil
		}
	}
	return errors.New("the Caddy fleet health ports are in use, so the new fleet config cannot start. Free a loopback port from 1054 through 1061")
}

func (c *Caddy) adoptFleetPort(dial string) {
	if c.FleetHealthPort != 0 || c.fleetPort.Load() != 0 {
		return
	}
	p, err := netip.ParseAddrPort(dial)
	if err == nil && p.Addr().IsLoopback() && p.Port() >= fleetHealthPort && p.Port() < fleetHealthPort+fleetHealthPorts {
		c.fleetPort.CompareAndSwap(0, int32(p.Port()))
	}
}

// useInstalledFleetPort reads Caddy's listener even on the first operation of
// a new agent. A probe or a bind retry cannot displace a running listener.
func (c *Caddy) useInstalledFleetPort(raw json.RawMessage) error {
	if c.FleetHealthPort != 0 || len(raw) == 0 {
		return nil
	}
	var server struct {
		Listen []string
	}
	if err := json.Unmarshal(raw, &server); err != nil {
		return err
	}
	if len(server.Listen) != 1 {
		return errors.New("the fleet health listener in Caddy changed. Restore the loopback listener and retry")
	}
	ap, err := netip.ParseAddrPort(server.Listen[0])
	if err != nil || ap.Addr() != netip.MustParseAddr("127.0.0.1") || ap.Port() < fleetHealthPort || ap.Port() >= fleetHealthPort+fleetHealthPorts {
		return errors.New("the fleet health port in Caddy changed. Restore the loopback listener and retry")
	}
	c.fleetPort.Store(int32(ap.Port()))
	return nil
}

// stageFleet publishes the group's serving files before Caddy can use it.
// The group changes with the route's access rules or candidate set. An old
// config therefore continues using its own files if a new load is refused.
func (c *Caddy) stageFleet(ctx context.Context, r ingress.Route) (ingress.Route, error) {
	if r.Balance == nil || r.FleetCandidates == nil {
		return r, nil
	}
	r.Paused = false
	c.adoptFleetPort(r.Balance.HealthDial)
	if c.FleetHealthPort == 0 && c.fleetPort.Load() == 0 {
		servers, _, _, err := c.readServers(ctx)
		if err != nil {
			return r, err
		}
		if err := c.useInstalledFleetPort(servers[fleetHealthServer]); err != nil {
			return r, err
		}
	}
	if err := c.chooseFleetPort(); err != nil {
		return r, err
	}
	candidates := slices.Clone(r.FleetCandidates)
	slices.Sort(candidates)
	candidates = slices.Compact(candidates)
	for _, a := range candidates {
		if p, err := netip.ParseAddrPort(a); err != nil || !p.Addr().Is4() || p.Port() == 0 {
			return r, fmt.Errorf("fleet upstream %q has no IPv4 address and port", a)
		}
	}
	stable := r
	stable.Upstreams, stable.Remote, stable.Balance = candidates, nil, &ingress.Balance{Sticky: r.Balance.Sticky}
	body, err := json.Marshal(routeJSON(stable))
	if err != nil {
		return r, err
	}
	sum := sha256.Sum256(body)
	group := hex.EncodeToString(sum[:16])
	serving := append(slices.Clone(r.Upstreams), r.Remote...)
	if len(candidates) == 0 {
		return r, errors.New("the fleet route has no candidate address")
	}
	if err := c.publishFleetFiles(ctx, group, candidates, serving); err != nil {
		return r, err
	}
	r.Balance = &ingress.Balance{Sticky: r.Balance.Sticky, HealthURI: "/" + group, HealthDial: c.fleetHealthAddress()}
	r.Upstreams, r.Remote = candidates, nil
	return r, nil
}

func (c *Caddy) publishFleetFiles(ctx context.Context, group string, candidates, serving []string) error {
	root, err := os.OpenRoot(c.bootDir())
	if err != nil {
		return err
	}
	defer root.Close()
	dir := filepath.Join(fleetServingDir, group)
	if err := mkdirAllOwned(root, dir, 0o755, owner{uid: -1}); err != nil {
		return err
	}
	// Keep the previous set until one of the replacements has been visible for
	// an entire health check. A retry after cancellation uses the same files.
	var oldest time.Time
	var stale []string
	for _, addr := range candidates {
		name := filepath.Join(dir, addr)
		info, err := root.Stat(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if !slices.Contains(serving, addr) {
			if info != nil {
				stale = append(stale, name)
			}
			continue
		}
		if info == nil {
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o644)
			if err != nil {
				return err
			}
			info, err = f.Stat()
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		}
		if oldest.IsZero() || info.ModTime().Before(oldest) {
			oldest = info.ModTime()
		}
	}
	if len(stale) > 0 && !oldest.IsZero() {
		if wait := time.Until(oldest.Add(fleetCheckEvery + fleetCheckTimeout)); wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	for _, file := range stale {
		if err := root.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (c *Caddy) readFleetFiles(r ingress.Route) ingress.Route {
	group := strings.TrimPrefix(r.Balance.HealthURI, "/")
	c.adoptFleetPort(r.Balance.HealthDial)
	if !validFleetGroup(group) || c.fleetHealthAddress() != r.Balance.HealthDial {
		r.Edited = true
		return r
	}
	r.FleetCandidates = slices.Clone(r.Upstreams)
	r.Upstreams = nil
	for _, addr := range r.FleetCandidates {
		if _, err := netip.ParseAddrPort(addr); err != nil {
			r.Edited = true
			return r
		}
		if _, err := os.Stat(filepath.Join(c.bootDir(), fleetServingDir, group, addr)); err == nil {
			r.Upstreams = append(r.Upstreams, addr)
		}
	}
	return r
}

func validFleetGroup(group string) bool {
	decoded, err := hex.DecodeString(group)
	return err == nil && len(decoded) == 16
}

func (c *Caddy) editFleetHealth(servers map[string]json.RawMessage, routes []json.RawMessage) error {
	hasFleet := slices.ContainsFunc(routes, func(raw json.RawMessage) bool {
		r, ok := readRoute(raw)
		return ok && !r.Edited && r.Balance != nil && r.Balance.HealthURI != ""
	})
	if !hasFleet {
		delete(servers, fleetHealthServer)
		return nil
	}
	// Limit the path and the header before the file matcher sees them.
	health := map[string]any{
		"listen":          []string{c.fleetHealthAddress()},
		"automatic_https": map[string]any{"disable": true},
		"routes": []any{
			map[string]any{
				"match": []any{map[string]any{
					"path_regexp":   map[string]string{"pattern": "^/[0-9a-f]{32}$"},
					"header_regexp": map[string]any{"Dockwell-Upstream": map[string]string{"pattern": "^[0-9.]+:[0-9]{1,5}$"}},
					"file": map[string]any{
						"root":      c.Runtime.Paths().Boot,
						"try_files": []string{"/serving{http.request.uri.path}/{http.request.header.Dockwell-Upstream}"},
					},
				}},
				"handle": []any{map[string]any{"handler": "static_response", "status_code": 200}},
			},
			map[string]any{"handle": []any{map[string]any{"handler": "static_response", "status_code": 503}}},
		},
	}
	raw, err := json.Marshal(health)
	if err != nil {
		return err
	}
	servers[fleetHealthServer] = raw
	return nil
}

// sweepFleetFiles discards abandoned groups only after a working config is known.
func (c *Caddy) sweepFleetFiles(servers map[string]json.RawMessage) {
	routes, _, err := routesIn(servers)
	if err != nil {
		return
	}
	if servers[fleetHealthServer] == nil {
		c.fleetPort.Store(0)
	}
	used := map[string]bool{}
	for _, raw := range routes {
		if r, ok := readRoute(raw); ok && r.Balance != nil {
			used[strings.TrimPrefix(r.Balance.HealthURI, "/")] = true
		}
	}
	root, err := os.OpenRoot(c.bootDir())
	if err != nil {
		return
	}
	defer root.Close()
	items, err := os.ReadDir(filepath.Join(c.bootDir(), fleetServingDir))
	if err != nil {
		return
	}
	for _, item := range items {
		if validFleetGroup(item.Name()) && !used[item.Name()] {
			_ = root.RemoveAll(filepath.Join(fleetServingDir, item.Name()))
		}
	}
}
