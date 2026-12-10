// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package database

import (
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

var (
	bootClockOnce     sync.Once
	bootClockUseLinux bool
	bootFallbackStart time.Time

	bootIDOnce  sync.Once
	bootIDValue string
)

func initBootClock() {
	bootClockOnce.Do(func() {
		var ts unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err == nil {
			bootClockUseLinux = true
			return
		}
		bootFallbackStart = time.Now()
	})
}

// boottimeNow returns a monotonic duration since host boot using Linux
// CLOCK_BOOTTIME, which ignores wall-clock NTP jumps and keeps advancing
// across guest suspend/resume (S3). The time base is chosen once at startup so
// two clock bases are never mixed within a process (ADR 0137).
func boottimeNow() time.Duration {
	initBootClock()
	if !bootClockUseLinux {
		return time.Since(bootFallbackStart)
	}
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		// CLOCK_BOOTTIME cannot fail on a kernel that succeeded during init;
		// panic rather than silently mixing incompatible clock bases.
		panic("CLOCK_BOOTTIME failed after initialization: " + err.Error())
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)*time.Nanosecond
}

// hostBootID returns the kernel's per-boot UUID from /proc/sys/kernel/random/boot_id,
// allowing the agent to distinguish a same-boot process restart from a host reboot.
func hostBootID() string {
	bootIDOnce.Do(func() {
		raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err == nil {
			bootIDValue = strings.TrimSpace(string(raw))
		}
	})
	return bootIDValue
}
