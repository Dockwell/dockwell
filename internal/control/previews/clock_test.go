// SPDX-License-Identifier: AGPL-3.0-only

package previews_test

import (
	"sync"
	"time"
)

// testClock is the fixture's fake clock. The handler reads it from background
// goroutines (deploy watchers, check runs) while a test moves it, so every read
// and write takes the lock.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Get() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// Add returns the clock's time plus d without moving the clock.
func (c *testClock) Add(d time.Duration) time.Time { return c.Get().Add(d) }

func (c *testClock) UTC() time.Time { return c.Get().UTC() }
