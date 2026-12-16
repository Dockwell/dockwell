// SPDX-License-Identifier: AGPL-3.0-only

package docker

import "testing"

func TestDockerUpgradeStorage(t *testing.T) {
	i := &Info{Driver: "devicemapper"}
	if err := i.CheckStorage("24.0.3", "25.0.0"); err == nil {
		t.Fatal("accepted removal of storage driver")
	}
	i.Driver = "overlay2"
	if err := i.CheckStorage("28.1.0", "29.0.0"); err != nil {
		t.Fatal(err)
	}
	i.DriverStatus = [][]string{{"driver-type", "io.containerd.snapshotter.v1"}}
	if i.Snapshotter() != "io.containerd.snapshotter.v1" {
		t.Fatal(i.Snapshotter())
	}
}
