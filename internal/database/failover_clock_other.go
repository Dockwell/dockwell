// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package database

import "time"

var bootFallbackStart = time.Now()

func boottimeNow() time.Duration {
	return time.Since(bootFallbackStart)
}

func hostBootID() string {
	return ""
}
