// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package databases

import "time"

func failoverBootClock() (func() time.Time, string) {
	return time.Now, ""
}
