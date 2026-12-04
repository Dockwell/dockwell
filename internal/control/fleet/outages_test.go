// SPDX-License-Identifier: AGPL-3.0-only

package fleet

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// outageStand is a fleet the recorder reads, on a clock the test moves: what the
// hub says of each server, and when each agent's open streams began.
type outageStand struct {
	t         *testing.T
	db        *store.DB
	now       time.Time
	servers   map[string]*dockwellv1.Server
	streaming map[string]time.Time
}

func newOutageStand(t *testing.T, b store.Backend, ids ...string) *outageStand {
	t.Helper()
	db, _ := storetest.Open(t, b)
	s := &outageStand{t: t, db: db, now: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC), servers: map[string]*dockwellv1.Server{}, streaming: map[string]time.Time{}}
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		for _, id := range ids {
			if err := tx.CreateServer(t.Context(), store.Server{ID: id, Name: id, CreatedAt: s.now, CertSerial: id, CertNotAfter: s.now}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *outageStand) list() []*dockwellv1.Server {
	var out []*dockwellv1.Server
	for _, srv := range s.servers {
		out = append(out, srv)
	}
	return out
}

func (s *outageStand) recorder() *Outages {
	return &Outages{
		DB: s.db, Servers: s.list, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return s.now },
		Streaming: func() map[string]time.Time { return s.streaming },
	}
}

func (s *outageStand) connect(id string) {
	s.servers[id] = &dockwellv1.Server{Id: id, Connection: dockwellv1.Connection_CONNECTION_CONNECTED, ConnectTime: timestamppb.New(s.now), LastSeenTime: timestamppb.New(s.now)}
	s.streaming[id] = s.now
}

func (s *outageStand) drop(id string) {
	s.servers[id] = &dockwellv1.Server{Id: id, Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE, LastSeenTime: timestamppb.New(s.now)}
	delete(s.streaming, id)
}

func (s *outageStand) revoke(id string) {
	s.t.Helper()
	if err := s.db.Update(s.t.Context(), func(tx *store.Tx) error { return tx.RevokeServer(s.t.Context(), id, s.now) }); err != nil {
		s.t.Fatal(err)
	}
}

func (s *outageStand) check(o *Outages, after time.Duration) {
	s.t.Helper()
	s.now = s.now.Add(after)
	if err := o.Check(context.Background()); err != nil {
		s.t.Fatal(err)
	}
}

// events are the outage events recorded, in the order they were written.
func (s *outageStand) events() []store.Event {
	s.t.Helper()
	var out []store.Event
	err := s.db.View(context.Background(), func(tx *store.Tx) error {
		got, err := tx.AuditEvents(context.Background(), store.AuditFilter{}, store.TimelineCursor{}, 100)
		for i := range got {
			if slices.Contains(OutageActions, got[i].Action) {
				out = append(out, got[i])
			}
		}
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	// Event IDs sort in the order one process makes them, whatever the clock says.
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *outageStand) down() map[string]time.Time {
	s.t.Helper()
	var out map[string]time.Time
	if err := s.db.View(s.t.Context(), func(tx *store.Tx) (err error) {
		out, err = tx.ServerOutages(s.t.Context())
		return err
	}); err != nil {
		s.t.Fatal(err)
	}
	return out
}

func said(evs []store.Event) []string {
	out := make([]string, len(evs))
	for i := range evs {
		out[i] = evs[i].Action + " " + evs[i].Target
	}
	return out
}

func TestOutagesAreRecordedOncePerOutage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newOutageStand(t, b, "srv_web3", "srv_cache1")
		s.connect("srv_web3")
		s.servers["srv_cache1"] = &dockwellv1.Server{Id: "srv_cache1", Connection: dockwellv1.Connection_CONNECTION_PENDING}
		o := s.recorder()
		s.check(o, 0)

		// Away for less than DownAfter, as an agent restarting is: nothing.
		s.drop("srv_web3")
		s.check(o, DownAfter-time.Second)
		s.connect("srv_web3")
		s.check(o, time.Second)
		if got := s.events(); len(got) != 0 {
			t.Fatalf("a short gap recorded %v", said(got))
		}

		// Away past DownAfter: down once, however long it stays away, from when it went quiet.
		s.drop("srv_web3")
		quiet := s.now
		s.check(o, DownAfter)
		s.check(o, 10*time.Minute)
		got := s.events()
		if !slices.Equal(said(got), []string{"server.down srv_web3"}) {
			t.Fatalf("recorded %v, want web-3 down once; a server waiting for its agent records nothing", said(got))
		}
		if d, ok := ReadOutage(got[0].Detail); !ok || !d.Down.Equal(quiet) || d.Back != nil {
			t.Errorf("down's detail %q, want down at %v", got[0].Detail, quiet)
		}
		if down := s.down(); !down["srv_web3"].Equal(quiet) || len(down) != 1 {
			t.Errorf("the store has %v down, want web-3 from %v", down, quiet)
		}

		// Back for a moment, then away again, as a flapping agent is: still the one outage.
		s.connect("srv_web3")
		s.check(o, BackAfter-time.Second)
		s.drop("srv_web3")
		s.check(o, time.Second)
		s.connect("srv_web3")
		s.check(o, time.Second)
		s.drop("srv_web3")
		s.check(o, 5*time.Minute)
		if got := s.events(); len(got) != 1 {
			t.Fatalf("a flapping agent recorded %v", said(got))
		}

		// Back for BackAfter: back once, with how long it was down.
		s.connect("srv_web3")
		came := s.now
		s.check(o, BackAfter/2)
		s.check(o, BackAfter/2)
		s.check(o, time.Minute)
		got = s.events()
		if !slices.Equal(said(got), []string{"server.down srv_web3", "server.back srv_web3"}) {
			t.Fatalf("recorded %v, want down, then back", said(got))
		}
		d, ok := ReadOutage(got[1].Detail)
		if !ok || !d.Down.Equal(quiet) || d.Back == nil || !d.Back.Equal(came) {
			t.Errorf("back's detail %q, want down at %v and back at %v", got[1].Detail, quiet, came)
		}
		if got[1].Subject != "srv_web3" || got[1].Actor != "system" || got[1].Surface != store.SurfaceAutomatic {
			t.Errorf("back is about %q by %q from %q, want the server, by Dockwell, automatic", got[1].Subject, got[1].Actor, got[1].Surface)
		}
		if down := s.down(); len(down) != 0 {
			t.Errorf("the store has %v down after back", down)
		}
	})
}

func TestAnOutageOutlivesARestartOfTheControlPlane(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newOutageStand(t, b, "srv_web1", "srv_web3")
		s.connect("srv_web1")
		s.connect("srv_web3")
		o := s.recorder()
		s.check(o, 0)
		s.drop("srv_web3")
		quiet := s.now
		s.check(o, 2*DownAfter)

		// The control plane restarts an hour later: every agent reads as away, last
		// heard long ago, until it dials in again.
		s.drop("srv_web1")
		s.servers["srv_web1"].LastSeenTime = timestamppb.New(s.now)
		s.now = s.now.Add(time.Hour)
		again := s.recorder()
		s.check(again, 0)
		s.check(again, DownAfter/2)
		s.connect("srv_web1")
		s.check(again, BackAfter)
		s.check(again, DownAfter)
		if got := s.events(); !slices.Equal(said(got), []string{"server.down srv_web3"}) {
			t.Fatalf("after a restart, recorded %v, want web-3 down once and nothing for web-1", said(got))
		}

		// web-3 comes back: the outage read from the store ends, from when it began.
		s.connect("srv_web3")
		s.check(again, BackAfter)
		got := s.events()
		if !slices.Equal(said(got), []string{"server.down srv_web3", "server.back srv_web3"}) {
			t.Fatalf("recorded %v, want web-3 down, then back", said(got))
		}
		if d, ok := ReadOutage(got[1].Detail); !ok || !d.Down.Equal(quiet) {
			t.Errorf("back's detail %q, want down at %v", got[1].Detail, quiet)
		}

		// A server removed while down comes back to nothing, and leaves nothing down.
		s.drop("srv_web1")
		s.check(again, 2*DownAfter)
		s.revoke("srv_web1")
		delete(s.servers, "srv_web1")
		s.check(again, time.Minute)
		s.connect("srv_web1")
		s.check(again, 2*BackAfter)
		if got := s.events(); len(got) != 3 || got[2].Action != ActionServerDown {
			t.Fatalf("recorded %v, want web-1 down and never back once it was removed", said(got))
		}
		if down := s.down(); len(down) != 0 {
			t.Errorf("the store has %v down after web-1 was removed", down)
		}
	})
}

// A server removed after the recorder read the hub, before it wrote, records
// nothing: the write finds it removed in the same transaction (the review's H7).
func TestARemovalBeforeTheWriteRecordsNothing(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newOutageStand(t, b, "srv_web3")
		s.connect("srv_web3")
		o := s.recorder()
		s.check(o, 0)
		s.drop("srv_web3")
		// The hub still lists it, as it hears of the removal after the store has it.
		s.revoke("srv_web3")
		s.check(o, 2*DownAfter)
		if got := s.events(); len(got) != 0 {
			t.Fatalf("a removed server recorded %v", said(got))
		}

		// Nor does one removed while down come back, though its agent connects.
		s2 := newOutageStand(t, b, "srv_db1")
		s2.connect("srv_db1")
		o2 := s2.recorder()
		s2.check(o2, 0)
		s2.drop("srv_db1")
		s2.check(o2, 2*DownAfter)
		s2.revoke("srv_db1")
		s2.connect("srv_db1")
		s2.check(o2, 2*BackAfter)
		if got := s2.events(); !slices.Equal(said(got), []string{"server.down srv_db1"}) {
			t.Fatalf("recorded %v, want down alone for a server removed while down", said(got))
		}
	})
}

// A clock set back between down and back doesn't reopen the outage at the next
// start: what's down is the store's, not read from the events' times (H9).
func TestAClockSetBackDoesntReopenAnOutage(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		s := newOutageStand(t, b, "srv_web3")
		s.connect("srv_web3")
		o := s.recorder()
		s.check(o, 0)
		s.drop("srv_web3")
		s.check(o, DownAfter) // down, written at minute 1
		// The clock is set back 40 s; the agent comes back and stays 30 s, so back is
		// written at a time before down's.
		s.now = s.now.Add(-40 * time.Second)
		s.connect("srv_web3")
		s.check(o, BackAfter)
		got := s.events()
		if !slices.Equal(said(got), []string{"server.down srv_web3", "server.back srv_web3"}) || !got[1].At.Before(got[0].At) {
			t.Fatalf("recorded %v, want down, then back written at an earlier time", said(got))
		}
		again := s.recorder()
		s.check(again, time.Second)
		s.check(again, 2*BackAfter)
		if got := s.events(); len(got) != 2 {
			t.Fatalf("after a restart, recorded %v, want no second back", said(got))
		}
	})
}

// An agent that closes its stream to move to a new one, on the hub's hold, and
// never opens the next, isn't back: Servers reads it as connected through the hold,
// and the time back counts from a stream that's open (H8).
func TestAMoveThatNeverEndsIsntBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		start := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			return tx.CreateServer(t.Context(), store.Server{ID: "srv_A", Name: "web-3", CreatedAt: start, CertSerial: "a", CertNotAfter: start})
		}); err != nil {
			t.Fatal(err)
		}
		h, err := New(t.Context(), db, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		now := start
		h.now = func() time.Time { return now }
		o := &Outages{DB: db, Servers: h.List, Streaming: h.Streaming, Logger: slog.New(slog.DiscardHandler), Now: func() time.Time { return now }}
		check := func(after time.Duration) {
			t.Helper()
			now = now.Add(after)
			if err := o.Check(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		first, err := h.Attach(t.Context(), store.Server{ID: "srv_A", Name: "web-3"}, inventory, nil)
		if err != nil {
			t.Fatal(err)
		}
		check(0)
		first()
		check(2 * DownAfter)

		// Back for 28 s, then the agent moves to a renewed certificate and the next
		// stream never opens: the hold keeps it connected, but no stream is.
		second, err := h.Attach(t.Context(), store.Server{ID: "srv_A", Name: "web-3"}, inventory, nil)
		if err != nil {
			t.Fatal(err)
		}
		check(28 * time.Second)
		h.Hold("srv_A", time.Hour)
		second()
		if got := h.List()[0].GetConnection(); got != dockwellv1.Connection_CONNECTION_CONNECTED {
			t.Fatalf("the hold reads as %v, want connected for Servers", got)
		}
		check(10 * time.Second)
		check(time.Minute)
		if got := eventsOf(t, db); !slices.Equal(got, []string{ActionServerDown}) {
			t.Fatalf("recorded %v, want down alone while no stream is open", got)
		}

		// The next stream opens: back once it has been open for BackAfter.
		third, err := h.Attach(t.Context(), store.Server{ID: "srv_A", Name: "web-3"}, inventory, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer third()
		came := now
		check(BackAfter - time.Second)
		if got := eventsOf(t, db); len(got) != 1 {
			t.Fatalf("recorded %v before the new stream was open for %v", got, BackAfter)
		}
		check(time.Second)
		if got := eventsOf(t, db); !slices.Equal(got, []string{ActionServerDown, ActionServerBack}) {
			t.Fatalf("recorded %v, want down, then back", got)
		}
		var back store.Event
		_ = db.View(t.Context(), func(tx *store.Tx) error {
			evs, err := tx.AuditEvents(t.Context(), store.AuditFilter{}, store.TimelineCursor{}, 10)
			for i := range evs {
				if evs[i].Action == ActionServerBack {
					back = evs[i]
				}
			}
			return err
		})
		if d, ok := ReadOutage(back.Detail); !ok || d.Back == nil || !d.Back.Equal(came) {
			t.Errorf("back's detail %q, want back from the stream that stayed, at %v", back.Detail, came)
		}
	})
}

func eventsOf(t *testing.T, db *store.DB) []string {
	t.Helper()
	var out []store.Event
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		evs, err := tx.AuditEvents(t.Context(), store.AuditFilter{}, store.TimelineCursor{}, 100)
		for i := range evs {
			if slices.Contains(OutageActions, evs[i].Action) {
				out = append(out, evs[i])
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	actions := make([]string, len(out))
	for i := range out {
		actions[i] = out[i].Action
	}
	return actions
}
