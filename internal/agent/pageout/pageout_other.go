// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package pageout

import "time"

// Enable is a no-op on systems without Linux MADV_PAGEOUT.
func Enable() {}

// Executable is a no-op on systems without Linux MADV_PAGEOUT.
func Executable() {}

// TryExecutable is a no-op on systems without Linux MADV_PAGEOUT.
func TryExecutable() time.Duration { return 0 }

// Hold is a no-op on systems without Linux MADV_PAGEOUT.
func Hold() (release func()) { return func() {} }
