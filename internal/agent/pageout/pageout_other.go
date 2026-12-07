// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package pageout

// Startup is a no-op on systems without Linux MADV_PAGEOUT.
func Startup() (restore func()) { return func() {} }

// Executable is a no-op on systems without Linux MADV_PAGEOUT.
func Executable() {}

// Hold is a no-op on systems without Linux MADV_PAGEOUT.
func Hold() (release func()) { return func() {} }
