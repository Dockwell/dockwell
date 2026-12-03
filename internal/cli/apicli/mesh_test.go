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
	for _, tc := range []struct{ locale, state, message string }{
		{"en_US.UTF-8", "reviewed", "Switched to the reviewed relay address at 2026-01-02T03:04:05Z."},
		{"en_US.UTF-8", "confirmed", "Confirmed Dockwell relay at full packet size after switching at 2026-01-02T03:04:05Z."},
		{"en_US.UTF-8", "restored", "Restored Dockwell relay at 2026-01-02T03:04:05Z."},
		{"zh_CN.UTF-8", "reviewed", "已于 2026-01-02T03:04:05Z 切换到已审核的中继地址。"},
		{"zh_CN.UTF-8", "confirmed", "已于 2026-01-02T03:04:05Z 切换到 Dockwell 中继，并通过了完整包大小的检查。"},
		{"zh_CN.UTF-8", "restored", "已于 2026-01-02T03:04:05Z 恢复 Dockwell 中继。"},
	} {
		t.Run(tc.locale+"/"+tc.state, func(t *testing.T) {
			t.Setenv("LC_ALL", tc.locale)
			status.Servers[0].Peers[0].SwitchState = tc.state
			var output strings.Builder
			serverMeshView(&output, status)
			if !strings.Contains(output.String(), tc.message) {
				t.Fatalf("missing relay move in %s", output.String())
			}
		})
	}
}
