// SPDX-License-Identifier: AGPL-3.0-only

package sampling

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

type counting struct{ n atomic.Int32 }

func (c *counting) Stats(context.Context, time.Time) *v1.ServerStats {
	c.n.Add(1)
	return &v1.ServerStats{}
}
func (c *counting) Devices() map[string]string { return map[string]string{"/": "/dev/sda1"} }

// The loop samples with no control stream at all, at the idle pace, and
// both of its readers get the same samples: nothing samples twice.
func TestSamplesWithoutTheControlStream(t *testing.T) {
	c := &counting{}
	l := New(c)
	if l.Every() != Idle {
		t.Fatal(l.Every())
	}
	stream, stopStream := l.Read()
	drains, stopDrains := l.Read()
	defer stopDrains()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go l.Run(ctx)
	l.Pace(20 * time.Millisecond)
	a, b := <-stream, <-drains
	if a.Stats != b.Stats || a.Every != 20*time.Millisecond || a.Stats.GetInterval().AsDuration() != a.Every || a.Devices["/"] != "/dev/sda1" {
		t.Fatal(a, b)
	}
	// The stream ends: the drains keep reading, at the idle pace.
	stopStream()
	l.Pace(0)
	if l.Every() != Idle {
		t.Fatal(l.Every())
	}
	l.Now()
	select {
	case s := <-drains:
		if s.Mono <= a.Mono {
			t.Fatal("the monotonic clock went back")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no sample without the stream")
	}
	before := c.n.Load()
	l.Now()
	<-drains
	if c.n.Load() != before+1 {
		t.Fatal("one sample per tick, however many read it")
	}
}
