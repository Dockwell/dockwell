// SPDX-License-Identifier: AGPL-3.0-only

package containers

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/mesh"
)

// maxMovedContainers is the most containers a network move reviews, as many as
// a network's detail lists.
const maxMovedContainers = 64

// planDockerNetworkMove plans moving a bridge the private network leased in its
// server's fleet range out of it, as a range conflict offers it (#1060): what's
// on the network comes off and goes back on, or, for an environment's own bridge
// that nothing uses, it goes. The agent checks the network is still that lease,
// as it plans and again as it moves it.
func (h *Handler) planDockerNetworkMove(ctx context.Context, m *v1.PlanDockerMaintenanceRequest) (*connect.Response[v1.PlanDockerMaintenanceResponse], error) {
	key := m.GetNetworkMove().GetNetwork()
	if key.GetServerId() == "" || !docker.IsFullID(key.GetEngineId()) ||
		key.GetKind() != v1.DockerObjectKind_DOCKER_OBJECT_KIND_UNSPECIFIED && key.GetKind() != v1.DockerObjectKind_DOCKER_OBJECT_KIND_NETWORK {
		return nil, authapi.Invalid(errors.New("choose the network by its server and full Engine ID"))
	}
	s, err := h.server(ctx, key.GetServerId())
	if err != nil {
		return nil, err
	}
	session, state := h.dockerAgent(s)
	if session == nil && state != v1.DockerReadState_DOCKER_READ_STATE_AGENT_OUTDATED {
		return nil, notConnected(s)
	}
	if session == nil || !session.DockerStorage() || !session.MovesFleetRangeNetworks() {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition,
			fmt.Errorf("the agent on %s is too old to move a network out of the fleet range. Update the agent, then review the move", s.Name), "agent_outdated")
	}
	res, err := session.DockerDetail(ctx, &agentv1.DockerInventoryDetailCall{NetworkId: key.GetEngineId()})
	if err != nil {
		return nil, authapi.ReasonError(connect.CodeUnavailable, errors.New("the Engine could not read this network. Try again when it answers"), authapi.ReasonUnavailable)
	}
	row := res.GetObject()
	network := row.GetNetwork()
	if network == nil || row.GetKey().GetEngineId() != key.GetEngineId() {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("the network is gone from %s, so there's nothing to move. Review the conflict again", s.Name))
	}
	name := row.GetName()
	if network.GetDriver() != "bridge" || len(network.GetPools()) != 1 {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("network %s isn't a bridge with one subnet, so the private network didn't lease it and can't move it. Review the conflict again", name))
	}
	attached := network.GetAttachments()
	if network.GetAttachmentCount() > maxMovedContainers {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("network %s has %d containers, more than the %d one plan moves, so it can't move this way. Move some of its apps to another server, then review the move again",
				name, network.GetAttachmentCount(), maxMovedContainers))
	}
	if network.GetAttachmentsPartial() || network.AttachmentCount == nil || int(network.GetAttachmentCount()) != len(attached) {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("docker couldn't list everything on network %s, so its move can't be reviewed. Try again when it answers", name))
	}
	for _, a := range attached {
		if a.GetState() == v1.ContainerState_CONTAINER_STATE_RESTARTING {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("%s keeps restarting, and Docker can't take a restarting container off a network, so network %s can't move with it on. Stop it, then review the move again", a.GetName(), name))
		}
	}
	move := &v1.DockerNetworkMove{
		EngineId: key.GetEngineId(), Name: name, Subnet: network.GetPools()[0].GetSubnet(),
		Remove: len(attached) == 0 && strings.HasPrefix(name, mesh.DefaultBridgePrefix),
	}
	for _, a := range attached {
		// A running container gets a new address, so it restarts once it's back on.
		move.Containers = append(move.Containers, &v1.DockerNetworkMoveContainer{
			ContainerId: a.GetContainerId(), Name: a.GetName(), Restarts: a.GetState() == v1.ContainerState_CONTAINER_STATE_RUNNING,
		})
	}
	summary := "Move network " + name + " out of the fleet range on " + s.Name
	if move.GetRemove() {
		summary = "Remove network " + name + " on " + s.Name
	}
	change, err := h.changes.PlanDockerMaintenance(ctx, summary, map[string]*v1.DockerMaintenance{s.ID: {NetworkMove: move}})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.PlanDockerMaintenanceResponse{Change: change}), nil
}
