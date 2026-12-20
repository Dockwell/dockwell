// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// The cache asks each agent at most once per StatusFresh however many people
// look: a result 1 s old is served as it is; one 3 s old is read again once,
// for ten callers at once; a failed read keeps the last result with its time;
// and a server that leaves the fleet leaves the cache (ADR 0144).
func TestStatusCacheAsksEachAgentOncePerSample(t *testing.T) {
	clk := &clock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	var asked atomic.Int64
	fail := atomic.Bool{}
	gate := make(chan struct{})
	c := &StatusCache{Now: clk.Now, Fetch: func(ctx context.Context, server string) (*agentv1.FleetStatusResult, error) {
		asked.Add(1)
		<-gate
		if fail.Load() {
			return nil, errors.New("agent away")
		}
		return &agentv1.FleetStatusResult{Generation: uint64(asked.Load())}, nil
	}}
	read := func(n int) []Status {
		out := make([]Status, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() { out[i] = c.Get(t.Context(), "srv_1") })
		}
		// Let every caller join the one read before it ends.
		time.Sleep(50 * time.Millisecond)
		gate <- struct{}{}
		wg.Wait()
		return out
	}
	first := read(10)
	if asked.Load() != 1 {
		t.Fatalf("ten callers asked %d times", asked.Load())
	}
	for _, s := range first {
		if s.Result.GetGeneration() != 1 || !s.ReadAt.Equal(clk.Now()) {
			t.Fatalf("caller got %+v", s)
		}
	}
	clk.add(time.Second)
	if s := c.Get(t.Context(), "srv_1"); asked.Load() != 1 || s.Result.GetGeneration() != 1 || !c.Fresh("srv_1") {
		t.Fatalf("a 1 s old status was read again: asked %d", asked.Load())
	}
	clk.add(2 * time.Second)
	if c.Fresh("srv_1") {
		t.Fatal("a 3 s old status reads as fresh")
	}
	again := read(10)
	if asked.Load() != 2 || again[0].Result.GetGeneration() != 2 {
		t.Fatalf("a 3 s old status: asked %d, got %v", asked.Load(), again[0].Result)
	}
	readAt := again[0].ReadAt
	clk.add(3 * time.Second)
	fail.Store(true)
	kept := read(1)[0]
	if kept.Err == nil || kept.Result.GetGeneration() != 2 || !kept.ReadAt.Equal(readAt) {
		t.Fatalf("a failed read lost the last result or its time: %+v", kept)
	}
	clk.add(StatusStale)
	if !kept.Stale(clk.Now()) {
		t.Fatal("a status older than 30 s reads as current")
	}
	c.Keep([]string{"srv_2"})
	if c.Len() != 0 {
		t.Fatalf("a server that left is still held: %d", c.Len())
	}
}

// A caller that gives up stops waiting; the read goes on for the others.
func TestStatusCacheReadOutlivesACallerThatLeaves(t *testing.T) {
	release := make(chan struct{})
	c := &StatusCache{Fetch: func(context.Context, string) (*agentv1.FleetStatusResult, error) {
		<-release
		return &agentv1.FleetStatusResult{Generation: 7}, nil
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if s := c.Get(ctx, "srv_1"); s.Err == nil {
		t.Fatalf("a caller past its deadline got %+v", s)
	}
	done := make(chan Status)
	go func() { done <- c.Get(t.Context(), "srv_1") }()
	close(release)
	if s := <-done; s.Result.GetGeneration() != 7 {
		t.Fatalf("the read didn't go on: %+v", s)
	}
}

// One reading of a domain's public DNS at a time, shared by a trace and owner-kept
// records' own check; a trace starts none until the reader is guarded.
func TestPublicReadingIsSharedAndGuarded(t *testing.T) {
	clk := &clock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	var reads atomic.Int64
	gate := make(chan struct{})
	guarded := atomic.Bool{}
	p := &PublicReading{Now: clk.Now, Guarded: guarded.Load, Read: func(context.Context, string) (map[string]uint32, bool) {
		reads.Add(1)
		<-gate
		return map[string]uint32{"192.0.2.1": 60}, true
	}}
	if _, o := p.Get(t.Context(), "example.com", nil); o != Refused || reads.Load() != 0 {
		t.Fatal("a trace read through an unguarded reader")
	}
	guarded.Store(true)
	var wg sync.WaitGroup
	wg.Go(func() { p.Get(t.Context(), "Example.com", nil) })
	wg.Go(func() { p.Scheduled(t.Context(), "example.com", false) })
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()
	if reads.Load() != 1 {
		t.Fatalf("a trace and a scheduled check read %d times", reads.Load())
	}
	clk.add(5 * time.Second)
	if r, o := p.Get(t.Context(), "example.com", nil); o != Got || reads.Load() != 1 || len(r.Addresses) != 1 {
		t.Fatalf("a 5 s old reading was read again: %d", reads.Load())
	}
	clk.add(6 * time.Second)
	p.Get(t.Context(), "example.com", nil)
	if reads.Load() != 2 {
		t.Fatalf("an 11 s old reading wasn't read again: %d", reads.Load())
	}
	clk.add(10 * ReadingFresh)
	p.Get(t.Context(), "other.example.com", nil)
	if _, ok := p.Last("example.com"); ok {
		t.Fatal("an old reading is kept forever")
	}
}

// Admission is asked only by the caller that would start a reading, under the
// lock that starts it: at 9.999 s a reading is still shared and nobody is asked;
// at 10 s the caller is asked, and refused, starts nothing.
func TestPublicReadingAsksAdmissionOnlyToStart(t *testing.T) {
	clk := &clock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	var reads atomic.Int64
	p := &PublicReading{Now: clk.Now, Guarded: func() bool { return true }, Read: func(context.Context, string) (map[string]uint32, bool) {
		reads.Add(1)
		return map[string]uint32{"192.0.2.1": 60}, true
	}}
	asked := 0
	no := func() bool { asked++; return false }
	yes := func() bool { asked++; return true }
	if _, o := p.Get(t.Context(), "example.com", yes); o != Got || asked != 1 || reads.Load() != 1 {
		t.Fatalf("the first reading: asked %d, read %d", asked, reads.Load())
	}
	clk.add(ReadingFresh - time.Millisecond)
	if _, o := p.Get(t.Context(), "example.com", no); o != Got || asked != 1 || reads.Load() != 1 {
		t.Fatalf("at 9.999 s: asked %d, read %d, %v", asked, reads.Load(), o)
	}
	clk.add(time.Millisecond)
	if _, o := p.Get(t.Context(), "example.com", no); o != Refused || asked != 2 || reads.Load() != 1 {
		t.Fatalf("at 10 s, refused: asked %d, read %d, %v", asked, reads.Load(), o)
	}
}

// A certificate try never takes a finished reading, however young: it reads
// afresh, and what it gets carries the time it was taken (ADR 0143).
func TestPublicReadingIsFreshForACertificateTry(t *testing.T) {
	clk := &clock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	answer := map[string]uint32{"192.0.2.1": 60}
	var mu sync.Mutex
	p := &PublicReading{Now: clk.Now, Guarded: func() bool { return true }, Read: func(context.Context, string) (map[string]uint32, bool) {
		mu.Lock()
		defer mu.Unlock()
		return answer, true
	}}
	p.Get(t.Context(), "example.com", nil)
	mu.Lock()
	answer = map[string]uint32{"192.0.2.2": 60}
	mu.Unlock()
	clk.add(9 * time.Second)
	r, o := p.Scheduled(t.Context(), "example.com", true)
	if o != Got || r.Addresses["192.0.2.2"] == 0 || !r.At.Equal(clk.Now()) {
		t.Fatalf("a certificate try took %v at %v", r.Addresses, r.At)
	}
}

// A reading already in flight when a certificate try begins may hold the old
// answer: the try waits it out and reads again.
func TestPublicReadingFreshTryOutwaitsAnOlderReading(t *testing.T) {
	clk := &clock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	var reads atomic.Int64
	gate := make(chan struct{})
	p := &PublicReading{Now: clk.Now, Guarded: func() bool { return true }, Read: func(context.Context, string) (map[string]uint32, bool) {
		if reads.Add(1) == 1 {
			<-gate
		}
		return map[string]uint32{"192.0.2.1": 60}, true
	}}
	go p.Get(t.Context(), "example.com", nil)
	for reads.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	clk.add(time.Second)
	done := make(chan Outcome)
	go func() { _, o := p.Scheduled(t.Context(), "example.com", true); done <- o }()
	time.Sleep(20 * time.Millisecond)
	close(gate)
	if o := <-done; o != Got || reads.Load() != 2 {
		t.Fatalf("the try took the older reading: %v, %d reads", o, reads.Load())
	}
}

// A name refused admission allocates nothing: 200 of them, then an hour, then one
// admitted read, and the cache holds that one domain (#1282).
func TestPublicReadingHoldsOnlyAdmittedNames(t *testing.T) {
	clk := &clock{now: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	p := &PublicReading{Now: clk.Now, Guarded: func() bool { return true }, Read: func(context.Context, string) (map[string]uint32, bool) {
		return map[string]uint32{"192.0.2.1": 60}, true
	}}
	no := func() bool { return false }
	for i := range 200 {
		if _, o := p.Get(t.Context(), fmt.Sprintf("n%d.example.com", i), no); o != Refused {
			t.Fatalf("name %d wasn't refused", i)
		}
	}
	if n := p.Len(); n != 0 {
		t.Fatalf("200 refused names hold %d entries", n)
	}
	p.Get(t.Context(), "kept.example.com", nil)
	clk.add(time.Hour)
	p.Get(t.Context(), "next.example.com", nil)
	if n := p.Len(); n != 1 {
		t.Fatalf("an hour later one read holds %d entries, want 1", n)
	}
}

// The status cache holds the current fleet's servers alone: a read refused admission
// keeps nothing new, and once server A is replaced by B, an admitted read of B drops A
// (#1282).
func TestStatusCacheHoldsTheCurrentFleet(t *testing.T) {
	fleet := []string{"srv_a"}
	var mu sync.Mutex
	c := &StatusCache{
		Fetch: func(context.Context, string) (*agentv1.FleetStatusResult, error) {
			return &agentv1.FleetStatusResult{}, nil
		},
		Fleet: func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(fleet) },
	}
	c.Get(t.Context(), "srv_a")
	if _, refused := c.Admitted(t.Context(), "srv_x", func() bool { return false }); !refused || c.Len() != 1 {
		t.Fatalf("a refused read: refused %v, %d entries", refused, c.Len())
	}
	mu.Lock()
	fleet = []string{"srv_b"}
	mu.Unlock()
	c.Get(t.Context(), "srv_b")
	if c.Len() != 1 || c.Peek("srv_a").Result != nil {
		t.Fatalf("A replaced by B still holds %d entries, A %v", c.Len(), c.Peek("srv_a").Result)
	}
}
