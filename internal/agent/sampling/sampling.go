// SPDX-License-Identifier: AGPL-3.0-only

// Package sampling is the agent's one sampling loop (ADR 0141 section 3). It
// samples the server whether or not the control plane is connected, and the
// control stream and the drains each read what it samples, so nothing samples
// the server twice.
package sampling

import (
	"context"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/collect"
)

// Idle is the interval while no control plane sets one (ADR 0040's pace).
const Idle = 10 * time.Second

// Sample is one of the loop's samples. Nobody changes it once it's read.
type Sample struct {
	Stats *v1.ServerStats
	// Wall cuts a drain's minutes, and Mono measures them: the time since
	// the loop started, by the monotonic clock.
	Wall  time.Time
	Mono  time.Duration
	Every time.Duration
	// Devices names each filesystem's device by its mount point.
	Devices map[string]string
	// Stamp is what the loop's stamp said just before the stats were read,
	// or zero with none: a reader whose figures belong to something that
	// can change, as a container's service by its binding, checks it hasn't.
	Stamp uint64
	// PreviousStamp is the preceding shared sample's stamp. A reader may
	// have missed that sample or only just started.
	PreviousStamp uint64
	// ContainerCPU carries raw readings for a CPU interval starting at a
	// binding write. They stay on the agent.
	ContainerCPU map[string]collect.CPUReading
}

// Sampler is what the loop reads the server with. Stats keeps its previous
// sample for rates, so the loop is its only caller.
type Sampler interface {
	Stats(ctx context.Context, now time.Time) *v1.ServerStats
	Devices() map[string]string
}

// Loop samples on one schedule for everyone who reads it.
type Loop struct {
	sampler Sampler
	start   time.Time

	mu            sync.Mutex
	paced         time.Duration
	kick          chan struct{}
	changed       chan struct{}
	readers       map[*reader]struct{}
	stamp         func() uint64
	previousStamp uint64
}

type reader struct{ out chan Sample }

// StampWith has each sample stamped by f, read before its stats.
func (l *Loop) StampWith(f func() uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stamp = f
}

func (l *Loop) stamped() uint64 {
	l.mu.Lock()
	f := l.stamp
	l.mu.Unlock()
	if f == nil {
		return 0
	}
	return f()
}

// New returns a loop over a sampler. Run starts it.
func New(s Sampler) *Loop {
	return &Loop{sampler: s, start: time.Now(), kick: make(chan struct{}, 1), changed: make(chan struct{}, 1), readers: map[*reader]struct{}{}}
}

// Pace sets the interval the control plane asked for. Zero, as when the
// stream ends, goes back to Idle. A sooner pace samples now, as someone just
// started watching.
func (l *Loop) Pace(d time.Duration) {
	l.mu.Lock()
	sooner := d > 0 && d < l.everyLocked()
	l.paced = d
	l.mu.Unlock()
	select {
	case l.changed <- struct{}{}:
	default:
	}
	if sooner {
		l.Now()
	}
}

// Every is the interval it samples at now.
func (l *Loop) Every() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.everyLocked()
}

func (l *Loop) everyLocked() time.Duration {
	if l.paced > 0 {
		return l.paced
	}
	return Idle
}

// Now asks for a sample at once, as a stream that just opened does.
func (l *Loop) Now() {
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// Read gives each sample from now on, newest only: a reader that falls behind
// misses samples, never holds the loop up. stop ends the reading.
func (l *Loop) Read() (samples <-chan Sample, stop func()) {
	r := &reader{out: make(chan Sample, 1)}
	l.mu.Lock()
	l.readers[r] = struct{}{}
	l.mu.Unlock()
	return r.out, func() {
		l.mu.Lock()
		delete(l.readers, r)
		l.mu.Unlock()
	}
}

// Run samples until ctx is done.
func (l *Loop) Run(ctx context.Context) {
	every := l.Every()
	t := time.NewTimer(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.changed:
			if d := l.Every(); d != every {
				every = d
				t.Reset(every)
			}
			continue
		case <-l.kick:
		case <-t.C:
		}
		l.sample(ctx, every)
		t.Reset(every)
	}
}

func (l *Loop) sample(ctx context.Context, every time.Duration) {
	stamp := l.stamped()
	now := time.Now()
	st := l.sampler.Stats(ctx, now)
	st.Interval = durationpb.New(every)
	s := Sample{Stats: st, Wall: now.Round(0), Mono: now.Sub(l.start), Every: every, Devices: l.sampler.Devices(), Stamp: stamp}
	if c, ok := l.sampler.(interface {
		ContainerCPU() map[string]collect.CPUReading
	}); ok {
		s.ContainerCPU = c.ContainerCPU()
	}
	l.publish(s)
}

// Publish hands each reader a sample, as the loop does when it samples. A
// test uses it to choose the clocks; a sample it hands unstamped is stamped
// as it's published.
func (l *Loop) Publish(s Sample) {
	if s.Stamp == 0 {
		s.Stamp = l.stamped()
	}
	l.publish(s)
}

func (l *Loop) publish(s Sample) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s.PreviousStamp, l.previousStamp = l.previousStamp, s.Stamp
	for r := range l.readers {
		select {
		case <-r.out:
		default:
		}
		r.out <- s
	}
}

// Readers counts who reads the loop now.
func (l *Loop) Readers() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.readers)
}
