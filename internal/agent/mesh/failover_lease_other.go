// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package mesh

import (
	"context"
	"errors"
	"time"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
)

// KernelLeaseGuard is unavailable on non-Linux hosts unless Fake is set in tests.
type KernelLeaseGuard struct {
	Tools *hosttool.Runner
	Fake  bool
}

func (g *KernelLeaseGuard) Probe(context.Context) error {
	if g.Fake {
		return nil
	}
	return errors.New("automatic database failover kernel lease guard requires Linux nftables")
}

func (g *KernelLeaseGuard) Guard(context.Context, string, uint32, time.Duration) error {
	return g.Probe(context.Background())
}

func (g *KernelLeaseGuard) Refresh(context.Context, string, uint32, time.Duration) error {
	return g.Probe(context.Background())
}

func (g *KernelLeaseGuard) DropActive(context.Context, string, uint32) error {
	return g.Probe(context.Background())
}

func (g *KernelLeaseGuard) TrackGuarded(string, uint32) {}

func (g *KernelLeaseGuard) Teardown(context.Context) error {
	return nil
}

func (g *KernelLeaseGuard) Unguard(context.Context, string, uint32) error {
	return nil
}
