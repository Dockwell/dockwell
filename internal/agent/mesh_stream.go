// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/mesh"
)

func runMeshStream(ctx context.Context, cfg Config, desired <-chan *agentv1.MeshDesired, send func(*agentv1.ConnectRequest) error) error {
	return mesh.RunStream(ctx, cfg.Mesh, cfg.Logger, desired, func(report *agentv1.MeshReport) error {
		return send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_MeshReport{MeshReport: report}})
	})
}
