// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

type dockerPlanner struct{ resource.Agent }

func (dockerPlanner) DockerUpgrade(_ context.Context, _ resource.Ref, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
	return &v1.HostDockerUpgrade{Control: q.Control, To: "27.5.1", Transaction: &v1.PackageInstall{Packages: []*v1.PackageUpdate{{Name: "docker-ce", Available: "27.5.1"}}}}, nil
}

func TestDockerDrainUnavailable(t *testing.T) {
	h, _, f, _ := engineWith(t, store.SQLite, 2)
	for _, s := range f {
		s.agent = dockerPlanner{s.agent}
	}
	ctx := AsDockwell(t.Context())
	req := connect.NewRequest(&v1.PlanDockerUpgradeRequest{ServerIds: []string{"srv_1", "srv_2"}, CheckDrain: true})
	r, err := h.PlanDockerUpgrade(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Msg.CanDrain || r.Msg.Change != nil {
		t.Fatalf("unexpected preview: %v", r.Msg)
	}
	req.Msg.CheckDrain = false
	req.Msg.Drain = true
	if _, err := h.PlanDockerUpgrade(ctx, req); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "outside this upgrade") {
		t.Fatalf("drain without another server: %v", err)
	}
	req.Msg.Rollout = &v1.FleetRollout{PerPool: proto.Uint32(0)}
	if _, err := h.PlanDockerUpgrade(ctx, req); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "per pool") {
		t.Fatalf("zero limit: %v", err)
	}
}
