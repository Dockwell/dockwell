// SPDX-License-Identifier: AGPL-3.0-only

package health

import (
	"log/slog"
	"slices"
	"testing"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

// A volume report counts for the server that sent it alone: a server that runs the
// service with an agent that doesn't report volumes leaves it not known, and where
// none of the servers runs it, only its image can say (the re-check's N18).
func TestVolumesCountPerServer(t *testing.T) {
	ref := resource.Ref{Kind: "service", Scope: "env_1", Name: "web"}
	project := docker.Project(ref.Scope)
	inst := func(read bool, volumes ...string) *dockwellv1.InstanceHealth {
		return &dockwellv1.InstanceHealth{Project: project, Service: "web", Volumes: volumes, VolumesRead: read}
	}
	r := &reports{said: map[string][]*dockwellv1.InstanceHealth{
		"srv_new":   {inst(true)},
		"srv_data":  {inst(true, "/data")},
		"srv_older": {inst(false)},
	}}
	h := New(nil, r, slog.New(slog.DiscardHandler))
	for _, tc := range []struct {
		servers        []string
		paths          []string
		known, decided bool
	}{
		{[]string{"srv_new"}, nil, true, true},
		{[]string{"srv_new", "srv_data"}, []string{"/data"}, true, true},
		{[]string{"srv_new", "srv_older"}, nil, false, true},
		{[]string{"srv_empty"}, nil, false, false},
	} {
		paths, known, decided := h.Volumes(ref, tc.servers)
		if !slices.Equal(paths, tc.paths) || known != tc.known || decided != tc.decided {
			t.Errorf("Volumes on %v = %v, %v, %v; want %v, %v, %v", tc.servers, paths, known, decided, tc.paths, tc.known, tc.decided)
		}
	}
}
