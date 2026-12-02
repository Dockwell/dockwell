// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/mesh"
)

func TestMeshViewShowsRelayMove(t *testing.T) {
	when := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	status := &v1.GetServerMeshResponse{Servers: []*v1.ServerMesh{{Peers: []*v1.ServerMeshPeer{{
		Path: mesh.PathRelay, SwitchReason: mesh.PathRelayMoved, SwitchedAt: timestamppb.New(when),
	}}}}}
	for _, tc := range []struct{ locale, message string }{
		{"en_US.UTF-8", "Switched to a verified relay address at 2026-01-02T03:04:05Z."},
		{"zh_CN.UTF-8", "已于 2026-01-02T03:04:05Z 切换到经过验证的中继地址。"},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			t.Setenv("LC_ALL", tc.locale)
			var output strings.Builder
			serverMeshView(&output, status)
			if !strings.Contains(output.String(), tc.message) {
				t.Fatalf("missing relay move in %s", output.String())
			}
		})
	}
}
