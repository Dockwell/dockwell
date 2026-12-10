// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package database

import (
	"time"

	"golang.org/x/sys/unix"
)

// boottimeNow returns a monotonic duration since host boot using Linux
// CLOCK_BOOTTIME, which ignores wall-clock NTP jumps and keeps advancing
// across VM suspend/resume (ADR 0137).
func boottimeNow() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return fallbackMonotonic()
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)*time.Nanosecond
}

var bootFallbackStart = time.Now()

func fallbackMonotonic() time.Duration {
	return time.Since(bootFallbackStart)
}
