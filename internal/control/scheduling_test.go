// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"slices"
	"sync"
	"testing"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

type someServers []*dockwellv1.Server

func (s someServers) List() []*dockwellv1.Server { return s }

type nothingReported struct{}

func (nothingReported) Volumes(resource.Ref, []string) ([]string, bool, bool) {
	return nil, false, false
}

// readsThrough records which servers an image's config was read through.
type readsThrough struct {
	mu   sync.Mutex
	asks []string
}

func (r *readsThrough) ConfigFor(_ context.Context, server, _, _ string) (*dockwellv1.ImageConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asks = append(r.asks, server)
	return &dockwellv1.ImageConfig{Volumes: []string{"/data"}}, nil
}

// A service's image is read, signed in with its project's login, only through the
// servers it runs on or is about to, as a login goes nowhere else (ADR 0086); where
// none of those is connected, it isn't known (the re-check's N16).
func TestImageVolumesReadOnlyThroughTheServicesServers(t *testing.T) {
	connected := dockwellv1.Connection_CONNECTION_CONNECTED
	fleet := someServers{
		{Id: "srv_edge", Connection: connected},
		{Id: "srv_A", Connection: connected},
		{Id: "srv_B", Connection: dockwellv1.Connection_CONNECTION_UNREACHABLE},
	}
	ref := resource.Ref{Kind: "service", Scope: "env_1", Name: "web"}
	images := &readsThrough{}
	read := imageVolumes(fleet, nothingReported{}, images)

	paths, known := read(t.Context(), ref, []string{"srv_A", "srv_B"}, "registry.example.com/web:1")
	if !known || !slices.Equal(paths, []string{"/data"}) || !slices.Equal(images.asks, []string{"srv_A"}) {
		t.Errorf("read %v, %v through %v; want /data through srv_A alone", paths, known, images.asks)
	}
	images.asks = nil
	if _, known := read(t.Context(), ref, []string{"srv_B"}, "registry.example.com/web:1"); known || len(images.asks) > 0 {
		t.Errorf("with its one server away it read through %v, known %v; want nothing read", images.asks, known)
	}
}
