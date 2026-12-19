// SPDX-License-Identifier: AGPL-3.0-only

// Package dnswork describes guarded DNS changes without importing provider clients.
package dnswork

import "github.com/dockwell/dockwell/internal/store"

// Intent describes the state to reconcile after acquiring every affected lease.
type Intent struct {
	Row       store.CloudflareRecord
	Goal      string
	NextValue string // the new address for an atomic readdress
	KeepOne   bool
	Committed func() // advances the keeper hold-down after this intent succeeds
	Existing  bool   // a stale keeper tick cannot resurrect a removed route
}

// Goals describe the desired receipt after reconciliation.
const (
	Publish   = "publish"
	Hold      = "hold"
	Withdraw  = "withdraw"
	Remove    = "remove"
	Inspect   = "inspect"
	Recheck   = "recheck"
	Readdress = "readdress"
)
