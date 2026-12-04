// SPDX-License-Identifier: AGPL-3.0-only

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// The timeline's words for a server going down and coming back. Each is about
// the server: its subject and target are the server's ID (ADR 0130).
const (
	ActionServerDown = "server.down"
	ActionServerBack = "server.back"
)

// OutageActions are the actions Outages records.
var OutageActions = []string{ActionServerDown, ActionServerBack}

// How long a server's agent is away before it's recorded as down, and how long
// it's back before that's recorded. A restart of the agent, or of the control
// plane, is over well within a minute, and an agent that comes back for a moment
// and goes again is still down, so one that flaps makes one pair.
const (
	DownAfter = time.Minute
	BackAfter = 30 * time.Second
)

// Outage is what a server.down or server.back event keeps of the outage, as its
// detail: when the server went quiet, and, for server.back, when it came back.
type Outage struct {
	Down time.Time  `json:"down"`
	Back *time.Time `json:"back,omitempty"`
}

// ReadOutage reads an outage event's detail, as Outages writes it.
func ReadOutage(detail string) (Outage, bool) {
	var o Outage
	if err := json.Unmarshal([]byte(detail), &o); err != nil || o.Down.IsZero() {
		return Outage{}, false
	}
	return o, true
}

// Outages records servers going down and coming back on the timeline, as the hub
// says how each is: down once its agent has been away for DownAfter, and back once
// its agent has had a stream open, without a gap, for BackAfter. A stream the hub
// holds for an agent moving to a new one isn't open, so a move that never ends
// starts the count again. A server whose agent never connected is waiting, not
// down, and records nothing. What's down is the store's, so it survives a restart
// of the control plane and a clock set back (ADR 0130).
type Outages struct {
	DB      *store.DB
	Servers func() []*dockwellv1.Server
	// Streaming says when each server's open agent streams began (Hub.Streaming).
	Streaming func() map[string]time.Time
	Logger    *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Every is how often it looks; 5 s when zero.
	Every time.Duration

	started time.Time
	// down are the servers recorded as down, by ID, with when each went quiet.
	down   map[string]time.Time
	loaded bool
}

func (o *Outages) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Run looks at the fleet every few seconds until ctx ends.
func (o *Outages) Run(ctx context.Context) {
	every := o.Every
	if every <= 0 {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := o.Check(ctx); err != nil && ctx.Err() == nil {
			o.Logger.WarnContext(ctx, "can't record servers going down or coming back", slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Check records what has changed since it last looked. The first call reads which
// servers are down from the store, and counts an agent's time away from then at
// the earliest, as every agent dials in again after the control plane starts.
func (o *Outages) Check(ctx context.Context) error {
	now := o.now()
	if !o.loaded {
		err := o.DB.View(ctx, func(tx *store.Tx) (err error) {
			o.down, err = tx.ServerOutages(ctx)
			return err
		})
		if err != nil {
			return err
		}
		o.started, o.loaded = now, true
	}
	servers := o.Servers()
	streaming := o.Streaming()
	present := map[string]bool{}
	for _, s := range servers {
		srv := s.GetId()
		present[srv] = true
		since, isDown := o.down[srv]
		switch s.GetConnection() {
		case dockwellv1.Connection_CONNECTION_UNREACHABLE:
			if isDown {
				continue
			}
			quiet := o.started
			if seen := s.GetLastSeenTime(); seen != nil && seen.AsTime().After(quiet) {
				quiet = seen.AsTime()
			}
			if now.Sub(quiet) < DownAfter {
				continue
			}
			if err := o.record(ctx, now, srv, ActionServerDown, Outage{Down: quiet}); err != nil {
				return err
			}
		case dockwellv1.Connection_CONNECTION_CONNECTED:
			// Back once a stream has been open for BackAfter, from the first of those
			// open now: a gap, a held stream never replaced included, starts it again.
			came, open := streaming[srv]
			if !isDown || !open || now.Sub(came) < BackAfter {
				continue
			}
			if err := o.record(ctx, now, srv, ActionServerBack, Outage{Down: since, Back: &came}); err != nil {
				return err
			}
		case dockwellv1.Connection_CONNECTION_PENDING, dockwellv1.Connection_CONNECTION_UNSPECIFIED:
			// Waiting for its agent, which was never down.
		}
	}
	// A server that's gone from the fleet comes back to nothing.
	for srv := range o.down {
		if !present[srv] {
			delete(o.down, srv)
		}
	}
	return nil
}

// record writes one transition with the outage state it moves, in one transaction
// that finds the server active first, and follows it here once written. A server
// removed meanwhile, or a state the store has already, records nothing.
func (o *Outages) record(ctx context.Context, at time.Time, server, action string, outage Outage) error {
	detail, err := json.Marshal(outage)
	if err != nil {
		return err
	}
	e := store.Event{
		ID: id.New(id.Event), At: at, Actor: "system", Action: action,
		Subject: server, Target: server, Surface: store.SurfaceAutomatic, Detail: string(detail),
	}
	err = o.DB.Update(ctx, func(tx *store.Tx) error {
		if action == ActionServerDown {
			return tx.RecordServerDown(ctx, e, outage.Down)
		}
		return tx.RecordServerBack(ctx, e)
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		// Removed since the hub said how it is.
		delete(o.down, server)
		return nil
	case errors.Is(err, store.ErrConflict):
		// The store says otherwise: read it again at the next look.
		o.loaded = false
		return nil
	case err != nil:
		return fmt.Errorf("can't record %s for %s: %w", action, server, err)
	}
	if action == ActionServerDown {
		o.down[server] = outage.Down
	} else {
		delete(o.down, server)
	}
	return nil
}
