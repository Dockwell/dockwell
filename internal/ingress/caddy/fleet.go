// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/fleetlink"
)

// FleetResolverPort answers Caddy on loopback while fleet routes are active.
const FleetResolverPort = 1054

const (
	fleetSocketDir = "f"
	// Caddy can hold a DNS answer briefly after a drain. Sockets that left
	// remain usable for longer than that, and existing streams always finish.
	fleetRefresh = "100ms"
	fleetRetire  = 500 * time.Millisecond
)

type fleetSource struct {
	Source      string        `json:"source"`
	Name        string        `json:"name"`
	Refresh     string        `json:"refresh"`
	DialTimeout string        `json:"dial_timeout"`
	DialNetwork string        `json:"dial_network"`
	Resolver    fleetResolver `json:"resolver"`
}

func (s *fleetSource) UnmarshalJSON(raw []byte) error {
	type fields fleetSource
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode((*fields)(s))
}

type fleetResolver struct {
	Addresses []string `json:"addresses"`
}

type fleetView struct {
	id            string
	local, remote []string
	targets       map[string]fleetlink.Target
	sockets       []string
}

type fleetSocket struct {
	addr   string
	ln     net.Listener
	retire *time.Timer
}

type fleetLive struct {
	resolver net.Listener
	routes   map[string]fleetView // DNS name to the route's current selection
	sockets  map[string]*fleetSocket
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

func (c *Caddy) source(r ingress.Route) (*fleetSource, error) {
	// Include the route's visitor rules in its DNS name. A route edit's new
	// replica set cannot be read by the old configuration during a reload.
	r.Upstreams, r.Remote, r.Balance, r.FleetTargets = nil, nil, nil, nil
	r.Paused = false
	body, err := json.Marshal(routeJSON(r))
	if err != nil {
		return nil, err
	}
	return &fleetSource{
		Source: "srv", Name: shortHash(string(body)) + ".dockwell.internal.",
		Refresh: fleetRefresh, DialTimeout: fleetDial,
		DialNetwork: "unix/" + filepath.Join(c.Runtime.Paths().Boot, fleetSocketDir),
		Resolver:    fleetResolver{Addresses: []string{"tcp/" + c.fleetResolverAddress()}},
	}, nil
}

func (c *Caddy) fleetResolverAddress() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(c.FleetDNSPort))
}

func liveFleetPassive() *healthChecks {
	h := fleetPassive()
	// Keep recording failures for the agent. The agent chooses the live list,
	// including the fallback when every candidate fails.
	h.Passive.MaxFails = math.MaxInt32
	return h
}

func (c *Caddy) setFleet(ctx context.Context, r ingress.Route, source *fleetSource) error {
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	if c.fleetLive == nil {
		if err := EnsureDirs(c.Dir); err != nil {
			return err
		}
		ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", c.fleetResolverAddress())
		if err != nil {
			return fmt.Errorf("the agent could not listen for Caddy's fleet lookups, so the fleet routes cannot select replicas. Free loopback port %d: %w", c.FleetDNSPort, err)
		}
		c.fleetLive = &fleetLive{resolver: ln, routes: map[string]fleetView{}, sockets: map[string]*fleetSocket{}}
		go c.serveFleetDNS(ln)
	}
	live := c.fleetLive
	v := fleetView{id: r.ID, local: slices.Clone(r.Upstreams), remote: slices.Clone(r.Remote), targets: maps.Clone(r.FleetTargets)}
	run := filepath.Join(c.bootDir(), fleetSocketDir)
	for _, addr := range r.Remote {
		if !c.allowUnsignedFleetForTest && !r.FleetTargets[addr].Valid() {
			c.pruneFleet()
			return errors.New("the remote fleet replica has no verified endpoint")
		}
	}
	for _, addr := range append(slices.Clone(r.Upstreams), r.Remote...) {
		target := r.FleetTargets[addr]
		name := shortHash(addr+"|"+target.Key) + "."
		if _, exists := live.sockets[name]; !exists {
			socket, err := openFleetSocket(ctx, run, name, addr, target)
			if err != nil {
				c.pruneFleet()
				return err
			}
			live.sockets[name] = socket
		}
		v.sockets = append(v.sockets, name)
	}
	for name, old := range live.routes {
		if old.id == r.ID && name != source.Name {
			delete(live.routes, name)
		}
	}
	live.routes[source.Name] = v
	c.pruneFleet()
	return nil
}

// pruneFleet retires sockets after Caddy's resolver cache could still name them.
// c.fleetMu guards the live table and listener ownership.
func (c *Caddy) pruneFleet() {
	live := c.fleetLive
	if live == nil {
		return
	}
	if len(live.routes) == 0 {
		c.closeFleet()
		return
	}
	used := map[string]bool{}
	for _, r := range live.routes {
		for _, s := range r.sockets {
			used[s] = true
		}
	}
	for name, s := range live.sockets {
		if used[name] {
			if s.retire != nil {
				s.retire.Stop()
				s.retire = nil
			}
			continue
		}
		if s.retire != nil {
			continue
		}
		var timer *time.Timer
		timer = time.AfterFunc(fleetRetire, func() {
			c.fleetMu.Lock()
			defer c.fleetMu.Unlock()
			if s.retire == timer {
				_ = s.ln.Close()
				delete(live.sockets, name)
			}
		})
		s.retire = timer
	}
}

func (c *Caddy) forgetFleet(id string) {
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	if c.fleetLive != nil {
		for name, route := range c.fleetLive.routes {
			if route.id == id {
				delete(c.fleetLive.routes, name)
			}
		}
		c.pruneFleet()
	}
}

// CloseFleet releases the replica sockets and resolver when the agent stops.
func (c *Caddy) CloseFleet() {
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	c.closeFleet()
}

func (c *Caddy) closeFleet() {
	if live := c.fleetLive; live != nil {
		_ = live.resolver.Close()
		for _, s := range live.sockets {
			if s.retire != nil {
				s.retire.Stop()
				s.retire = nil
			}
			_ = s.ln.Close()
		}
		c.fleetLive = nil
	}
}

func openFleetSocket(ctx context.Context, run, name, addr string, target fleetlink.Target) (*fleetSocket, error) {
	dialer := &net.Dialer{}
	connect := func(ctx context.Context) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp4", addr)
	}
	if target.Container != "" {
		var err error
		connect, err = target.Connector()
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(run, 0o755); err != nil { //nolint:gosec // directory is read-only in Caddy's container
		return nil, err
	}
	path := filepath.Join(run, name+":1")
	if err := ClearSocket(path); err != nil {
		return nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	if err := OwnSocket(path); err != nil {
		_ = ln.Close()
		return nil, err
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				bounded, cancel := context.WithTimeout(context.Background(), time.Second)
				up, err := connect(bounded)
				cancel()
				if err != nil {
					_ = conn.Close()
					return
				}
				fleetlink.Relay(conn, up)
			}()
		}
	}()
	return &fleetSocket{addr: addr, ln: ln}, nil
}

func (c *Caddy) serveFleetDNS(ln net.Listener) {
	slots := make(chan struct{}, 64)
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				var length [2]byte
				if _, err := io.ReadFull(conn, length[:]); err != nil {
					return
				}
				n := binary.BigEndian.Uint16(length[:])
				if n > 512 {
					return
				}
				raw := make([]byte, n)
				if _, err := io.ReadFull(conn, raw); err != nil {
					return
				}
				reply, err := c.answerFleetDNS(raw)
				if err == nil && len(reply) <= math.MaxUint16 {
					binary.BigEndian.PutUint16(length[:], uint16(len(reply))) //nolint:gosec // the reply length is bounded above
					_, _ = conn.Write(append(length[:], reply...))
				}
			}()
		default:
			_ = conn.Close()
		}
	}
}

func (c *Caddy) answerFleetDNS(raw []byte) ([]byte, error) {
	var p dnsmessage.Parser
	h, err := p.Start(raw)
	if err != nil {
		return nil, err
	}
	q, err := p.Question()
	if err != nil {
		return nil, err
	}
	if _, err := p.Question(); !errors.Is(err, dnsmessage.ErrSectionDone) {
		return nil, errors.New("a fleet lookup must ask one question")
	}
	c.fleetMu.Lock()
	var view fleetView
	if c.fleetLive != nil && q.Type == dnsmessage.TypeSRV && q.Class == dnsmessage.ClassINET {
		view = c.fleetLive.routes[q.Name.String()]
	}
	c.fleetMu.Unlock()
	h.Response, h.Authoritative, h.RecursionAvailable = true, true, false
	b := dnsmessage.NewBuilder(nil, h)
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	for _, name := range view.sockets {
		target, err := dnsmessage.NewName(name)
		if err != nil {
			return nil, err
		}
		if err := b.SRVResource(dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET}, dnsmessage.SRVResource{Port: 1, Target: target}); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

func (c *Caddy) readFleet(r ingress.Route, source *fleetSource) ingress.Route {
	want, err := c.source(r)
	if err != nil || !slices.Equal(want.Resolver.Addresses, source.Resolver.Addresses) ||
		want.Source != source.Source || want.Name != source.Name || want.Refresh != source.Refresh ||
		want.DialNetwork != source.DialNetwork || want.DialTimeout != source.DialTimeout {
		r.Edited = true
		return r
	}
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	if c.fleetLive != nil {
		v := c.fleetLive.routes[source.Name]
		r.Upstreams, r.Remote, r.FleetTargets = slices.Clone(v.local), slices.Clone(v.remote), maps.Clone(v.targets)
	}
	return r
}

func (c *Caddy) fleetSocketAddress(dial string) string {
	if c.FleetDNSPort == 0 || !strings.HasPrefix(dial, "unix/") {
		return dial
	}
	run := "unix/" + filepath.Join(c.Runtime.Paths().Boot, fleetSocketDir) + "/"
	name, ok := strings.CutPrefix(dial, run)
	if !ok {
		return dial
	}
	c.fleetMu.Lock()
	defer c.fleetMu.Unlock()
	if c.fleetLive != nil {
		if s := c.fleetLive.sockets[strings.TrimSuffix(name, ":1")]; s != nil {
			return s.addr
		}
	}
	return ""
}
