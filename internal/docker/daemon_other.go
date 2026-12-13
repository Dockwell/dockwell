// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package docker

import "context"

func BootTicks() uint64 { return 0 }

func (*Client) DaemonStartTick(context.Context) uint64 { return 0 }

func OwnsDefaultSocket(uint64) bool { return false }
