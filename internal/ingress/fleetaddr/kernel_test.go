// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"os"
	"testing"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
)

// The Docker job runs this test as a service under both supported init systems.
func TestFleetAddressCapabilityUnderInit(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_FLEET_INIT") != "1" {
		t.Skip("the Docker job starts this test under systemd and OpenRC")
	}
	kernel := &Kernel{Tools: &hosttool.Runner{}}
	if !kernel.Supported() {
		t.Fatal("the service could not install fleet addresses and drain rules")
	}
}
