// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func failoverBootClock() (func() time.Time, string) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(raw)) == "" {
		return time.Now, ""
	}
	namespace, err := os.Readlink("/proc/self/ns/time")
	var ts unix.Timespec
	if err != nil || unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
		return time.Now, ""
	}
	return func() time.Time {
		var ts unix.Timespec
		if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil {
			panic("failover boot clock failed after initialization")
		}
		// A fixed epoch makes the boot-relative reading serializable.
		return time.Unix(ts.Sec, ts.Nsec).UTC()
	}, strings.TrimSpace(string(raw)) + "/" + namespace
}
