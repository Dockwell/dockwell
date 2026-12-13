// SPDX-License-Identifier: AGPL-3.0-only

package docker_test

import (
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

func TestDaemonStartTickOnRealDocker(t *testing.T) {
	c := dockertest.Real(t)
	if tick, now := c.DaemonStartTick(t.Context()), docker.BootTicks(); tick == 0 || tick >= now {
		t.Fatalf("Docker's start tick is %d, want a verified tick before %d", tick, now)
	}
}
