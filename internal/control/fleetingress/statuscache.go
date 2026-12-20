// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// StatusFresh is how long a server's fleet status is served from the cache:
// the agent's own sampling period, so asking sooner learns nothing new.
const StatusFresh = 2 * time.Second

// StatusStale is how old a status may be before what it says is unknown.
const StatusStale = 30 * time.Second

// StatusCache keeps the last fleet status each server's agent gave, with when
// it was read, so Traffic path, a trace and the Ingress tab ask each agent at
// most once per StatusFresh however many people look (ADR 0144). It holds one
// entry per server at most, and drops a server that leaves the fleet.
type StatusCache struct {
	// Fetch asks a server's agent for its status now.
	Fetch func(ctx context.Context, server string) (*agentv1.FleetStatusResult, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Fleet lists the fleet's servers, by ID: each admitted read prunes the cache
	// to them, so a server that left doesn't stay. Nil prunes nothing.
	Fleet func() []string

	mu      sync.Mutex
	entries map[string]*statusEntry
}

type statusEntry struct {
	res *agentv1.FleetStatusResult
	at  time.Time
	// tried is when the last read was asked, which may have failed.
	tried time.Time
	// flight is closed when a read in progress ends.
	flight chan struct{}
	err    error
}

// Status is a server's fleet status as the cache has it.
type Status struct {
	Result *agentv1.FleetStatusResult
	// ReadAt is when Result was read; zero when none ever was.
	ReadAt time.Time
	// Err is why the latest read failed, when it did.
	Err error
}

// Stale says whether what it says is too old to count, or there's nothing.
func (s Status) Stale(now time.Time) bool {
	return s.Result == nil || now.Sub(s.ReadAt) > StatusStale
}

func (c *StatusCache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Fresh says whether a server's status would be served without asking its agent.
func (c *StatusCache) Fresh(server string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[server]
	return e != nil && e.flight == nil && !e.tried.IsZero() && c.now().Sub(e.tried) < StatusFresh
}

// Get returns a server's status, asking its agent only when the last read is
// older than StatusFresh, and sharing a read already in flight with every caller
// waiting for it. A read that fails, or that ctx cuts short, keeps the last
// result, with its time.
func (c *StatusCache) Get(ctx context.Context, server string) Status {
	s, _ := c.Admitted(ctx, server, nil)
	return s
}

// Admitted is Get for a caller that may be refused new work: starting a read asks
// admit first, under the lock that starts it, so a caller is charged only for a read
// it starts. Refused, it gets the last status as it is, and true.
func (c *StatusCache) Admitted(ctx context.Context, server string, admit func() bool) (Status, bool) {
	// The fleet is read before c.mu, as nothing it calls may wait on the cache.
	var fleet []string
	if c.Fleet != nil {
		fleet = c.Fleet()
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*statusEntry{}
	}
	e := c.entries[server]
	if e != nil && e.flight == nil && !e.tried.IsZero() && c.now().Sub(e.tried) < StatusFresh {
		s := Status{Result: e.res, ReadAt: e.at, Err: e.err}
		c.mu.Unlock()
		return s, false
	}
	var flight chan struct{}
	if e != nil {
		flight = e.flight
	}
	if flight == nil && admit != nil && !admit() {
		// Refused: nothing is started, and nothing new is kept.
		var s Status
		if e != nil {
			s = Status{Result: e.res, ReadAt: e.at, Err: e.err}
		}
		c.mu.Unlock()
		return s, true
	}
	if flight == nil {
		// Admitted to read: the cache holds the fleet's servers alone, and this one.
		if c.Fleet != nil {
			c.keepLocked(append(fleet, server))
		}
		if e == nil {
			e = &statusEntry{}
			c.entries[server] = e
		}
		flight = make(chan struct{})
		e.flight = flight
		e.tried = c.now()
		// The read is the cache's, not one caller's: a caller that leaves doesn't
		// cut it short for the others, and the agent call carries its own bound.
		go c.read(context.WithoutCancel(ctx), server, e, flight)
	}
	c.mu.Unlock()
	select {
	case <-flight:
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Status{Result: e.res, ReadAt: e.at, Err: e.err}
	if s.Err == nil && ctx.Err() != nil && e.flight != nil {
		s.Err = ctx.Err()
	}
	return s, false
}

func (c *StatusCache) read(ctx context.Context, server string, e *statusEntry, flight chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, StatusStale)
	defer cancel()
	res, err := c.Fetch(ctx, server)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		e.res, e.at = res, c.now()
	}
	e.err = err
	e.flight = nil
	close(flight)
}

// Peek is a server's status as the cache has it, asking nobody.
func (c *StatusCache) Peek(server string) Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[server]
	if e == nil {
		return Status{}
	}
	return Status{Result: e.res, ReadAt: e.at, Err: e.err}
}

// Keep drops every server not in servers, as they left the fleet.
func (c *StatusCache) Keep(servers []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keepLocked(servers)
}

// keepLocked is Keep with c.mu held.
func (c *StatusCache) keepLocked(servers []string) {
	keep := make(map[string]bool, len(servers))
	for _, s := range servers {
		keep[s] = true
	}
	for id, e := range c.entries {
		if !keep[id] && e.flight == nil {
			delete(c.entries, id)
		}
	}
}

// Len is how many servers it holds, for tests.
func (c *StatusCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
