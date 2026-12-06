// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"testing"
	"time"
)

// A fenced volume's removal is said as how long is left, and "shortly" once that's
// under a minute, never "in about 0 s" (#1206 audit's re-check, N8).
func TestAFencedVolumesRemovalIsSaidAsTimeLeft(t *testing.T) {
	for left, want := range map[time.Duration]string{
		6 * 24 * time.Hour: ", in about 6 days",
		90 * time.Minute:   ", in about 1 h",
		30 * time.Second:   ", which it does shortly",
		-time.Minute:       ", which it does shortly",
	} {
		if got := removedIn(left); got != want {
			t.Errorf("removedIn(%v) = %q, want %q", left, got, want)
		}
	}
}
