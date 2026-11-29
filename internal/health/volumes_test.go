// SPDX-License-Identifier: AGPL-3.0-only

package health

import (
	"slices"
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
)

// A container's Docker volumes are where data is kept on its server: those a
// service names and the anonymous ones its image's VOLUME makes, never a bind of a
// server path, which the spec says already (ADR 0118).
func TestVolumesOf(t *testing.T) {
	got := volumesOf([]docker.MountPoint{
		{Type: "volume", Name: "3f9a…", Destination: "/var/lib/postgresql/data"},
		{Type: "bind", Source: "/srv/conf", Destination: "/conf"},
		{Type: "volume", Name: "data", Destination: "/data"},
		{Type: "volume", Name: "data", Destination: "/data"},
		{Type: "tmpfs", Destination: "/tmp"},
	})
	if want := []string{"/data", "/var/lib/postgresql/data"}; !slices.Equal(got, want) {
		t.Errorf("volumesOf = %v, want %v", got, want)
	}
	if volumesOf(nil) != nil {
		t.Error("no mounts, some volumes")
	}
}
