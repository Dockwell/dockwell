// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"strings"
	"sync"
	"time"
)

// ReadingFresh is how long a reading of a domain's public DNS is shared.
const ReadingFresh = 10 * time.Second

// PublicReading reads a domain's A and AAAA from public DNS for every caller: a
// trace, Traffic path and owner-kept records' checks (ADR 0143, ADR 0144). One
// reading per domain is in flight at a time, which every caller waiting for it
// shares, and its result is kept ReadingFresh. A trace reads only through a reader
// that refuses private nameservers (#1275): until Guarded says so, it starts no
// reading at all. A certificate try never takes a finished reading: it starts its
// own, or shares one that started after it began (ADR 0143, "taken afresh").
type PublicReading struct {
	// Read reads a name's addresses, each with the largest TTL seen, and whether
	// the reading was conclusive.
	Read func(ctx context.Context, name string) (map[string]uint32, bool)
	// ReadAnswer, when set, reads in Read's place, and says too which addresses
	// the zone's own nameservers answered.
	ReadAnswer func(ctx context.Context, name string) Reading
	// Guarded says the reader refuses private, loopback, link-local and the
	// private network's nameservers at dial.
	Guarded func() bool
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu      sync.Mutex
	entries map[string]*readingEntry
}

// Reading is one reading of a domain's public DNS. At is when it was taken,
// which every consumer stores, never the time it was handed out.
type Reading struct {
	Addresses  map[string]uint32
	Conclusive bool
	At         time.Time
	// Authoritative are the addresses the zone's own nameservers answered, as
	// against a public resolver's cached sighting; nil where the reader doesn't
	// say, as a test's one answer, and then every address is.
	Authoritative map[string]bool
}

type readingEntry struct {
	r    Reading
	done bool
	// flight is closed when the reading in progress ends; started is when it began.
	flight  chan struct{}
	started time.Time
}

func (p *PublicReading) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// CanRead says whether a trace may start a reading: the reader is guarded.
func (p *PublicReading) CanRead() bool {
	return p != nil && (p.Read != nil || p.ReadAnswer != nil) && p.Guarded != nil && p.Guarded()
}

// Last is the last reading kept for a domain, if any.
func (p *PublicReading) Last(name string) (Reading, bool) {
	if p == nil {
		return Reading{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entries[strings.ToLower(name)]
	if e == nil || !e.done {
		return Reading{}, false
	}
	return e.r, true
}

// Outcome is how a Get ended.
type Outcome int

// A Get hands out a reading, was refused new work by its admission, or gave up
// as its caller's context ended.
const (
	Got Outcome = iota
	Refused
	Waited
)

// Get reads a domain's public DNS for a trace, or shares a reading in flight or
// one younger than ReadingFresh. It reads nothing while the reader isn't guarded
// (Refused). Starting a new reading asks admit first, under the same lock that
// starts it, so a caller is charged only for work it starts and can't start any
// it wasn't admitted to; nil admits. A caller whose ctx ends stops waiting
// (Waited); the reading goes on for the others.
func (p *PublicReading) Get(ctx context.Context, name string, admit func() bool) (Reading, Outcome) {
	if !p.CanRead() {
		return Reading{}, Refused
	}
	return p.get(ctx, name, admit, false)
}

// Scheduled reads a domain's public DNS for owner-kept records' own checks,
// which read on their schedule whether or not the reader is guarded, as they
// did before #1275: no person's request starts one. With fresh, as for a
// certificate try, it never takes a finished reading.
func (p *PublicReading) Scheduled(ctx context.Context, name string, fresh bool) (Reading, Outcome) {
	if p == nil || p.Read == nil && p.ReadAnswer == nil {
		return Reading{}, Refused
	}
	return p.get(ctx, name, nil, fresh)
}

func (p *PublicReading) get(ctx context.Context, name string, admit func() bool, fresh bool) (Reading, Outcome) {
	name = strings.ToLower(name)
	begin := p.now()
	for {
		p.mu.Lock()
		if p.entries == nil {
			p.entries = map[string]*readingEntry{}
		}
		// An entry is made only once a reading is admitted, so names refused, or
		// asked once and never read, hold nothing.
		e := p.entries[name]
		if e != nil && !fresh && e.done && e.flight == nil && p.now().Sub(e.r.At) < ReadingFresh {
			r := e.r
			p.mu.Unlock()
			return r, Got
		}
		if f := e.getFlight(); f != nil {
			// A reading that began before a fresh caller did may hold what it
			// replaced: wait it out, then start one of its own.
			share := !fresh || !e.started.Before(begin)
			p.mu.Unlock()
			select {
			case <-f:
			case <-ctx.Done():
				return Reading{}, Waited
			}
			if !share {
				continue
			}
			p.mu.Lock()
			r := e.r
			p.mu.Unlock()
			return r, Got
		}
		if admit != nil && !admit() {
			p.mu.Unlock()
			return Reading{}, Refused
		}
		// Admitted: what's no longer shareable goes before the new entry comes.
		p.trim()
		if e = p.entries[name]; e == nil {
			e = &readingEntry{}
			p.entries[name] = e
		}
		f := make(chan struct{})
		e.flight, e.started = f, p.now()
		go p.read(context.WithoutCancel(ctx), name, e, f)
		p.mu.Unlock()
		select {
		case <-f:
		case <-ctx.Done():
			return Reading{}, Waited
		}
		p.mu.Lock()
		r := e.r
		p.mu.Unlock()
		return r, Got
	}
}

// getFlight is e's reading in flight, or nil for none or no entry.
func (e *readingEntry) getFlight() chan struct{} {
	if e == nil {
		return nil
	}
	return e.flight
}

// Len is how many domains it holds, for tests.
func (p *PublicReading) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

func (p *PublicReading) read(ctx context.Context, name string, e *readingEntry, f chan struct{}) {
	var r Reading
	if p.ReadAnswer != nil {
		r = p.ReadAnswer(ctx, name)
	} else {
		r.Addresses, r.Conclusive = p.Read(ctx, name)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	r.At = p.now()
	e.r = r
	e.done, e.flight = true, nil
	close(f)
	p.trim()
}

// trim drops readings no caller can share any more, so the map holds only
// recently read domains. p.mu is held.
func (p *PublicReading) trim() {
	now := p.now()
	for name, e := range p.entries {
		if e.done && e.flight == nil && now.Sub(e.r.At) >= 10*ReadingFresh {
			delete(p.entries, name)
		}
	}
}
