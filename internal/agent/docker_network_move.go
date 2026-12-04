// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"net/netip"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	dwid "github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
)

// maxMovedContainers is the most containers a network move takes off and puts
// back: as many as a network's detail lists.
const maxMovedContainers = maxStorageAttachments

// fleetRangeMover is the private network, which moves a bridge it leased out of
// this server's fleet range (#1060).
type fleetRangeMover interface {
	CheckFleetRangeMove(context.Context, *v1.DockerNetworkMove) error
	MoveOutOfFleetRange(context.Context, *v1.DockerNetworkMove) (netip.Prefix, error)
}

// fleetRangeMover is this agent's private network, where it can move a bridge.
func (c *calls) fleetRangeMover() (fleetRangeMover, bool) {
	mover, ok := c.cfg.Mesh.(fleetRangeMover)
	return mover, ok && c.cfg.Docker != nil
}

// movesFleetRangeNetworks says whether an agent with cfg moves a bridge out of
// the fleet range, for its hello.
func movesFleetRangeNetworks(cfg *Config) bool {
	_, ok := cfg.Mesh.(fleetRangeMover)
	return ok && cfg.Docker != nil
}

// checkNetworkMove checks a reviewed network move's shape for this server, then
// that its network is still as reviewed, changing nothing.
func (c *calls) checkNetworkMove(ctx context.Context, ref resource.Ref, plan *v1.DockerMaintenance) error {
	move := plan.GetNetworkMove()
	mover, ok := c.fleetRangeMover()
	if !ok {
		return errors.New("this agent can't move a network out of the fleet range. Update the agent and review the move again")
	}
	created, err := dwid.Parse(dwid.Change, plan.GetChangeId())
	if c.cfg.Identity == nil || ref.Kind != host.Kind || ref.Name != host.Name || ref.Scope != c.cfg.Identity.ServerID ||
		err != nil || c.cleanupNow().Sub(created) >= cleanupReceiptRetention ||
		len(plan.GetTargets()) > 0 || plan.GetImageAction() != nil || plan.GetResumeCleanupToken() != "" || plan.GetLifecycle() != nil ||
		!docker.IsFullID(move.GetEngineId()) || move.GetName() == "" || len(move.GetContainers()) > maxMovedContainers ||
		move.GetRemove() && len(move.GetContainers()) > 0 {
		return errors.New("this agent could not verify the reviewed network move")
	}
	seen := make(map[string]bool, len(move.GetContainers()))
	for _, ctr := range move.GetContainers() {
		if !docker.IsFullID(ctr.GetContainerId()) || seen[ctr.GetContainerId()] {
			return errors.New("this agent could not verify the reviewed network move")
		}
		seen[ctr.GetContainerId()] = true
	}
	return mover.CheckFleetRangeMove(ctx, move)
}

// planNetworkMove is a network move's step, once its network is checked.
func (c *calls) planNetworkMove(ctx context.Context, ref resource.Ref, plan *v1.DockerMaintenance) (resource.Step, error) {
	if err := c.checkNetworkMove(ctx, ref, plan); err != nil {
		return resource.Step{}, err
	}
	return resource.Step{Ref: ref, Decision: resource.Decision{
		Action: resource.ActionUpdate, Destroys: plan.GetNetworkMove().GetRemove(), DockerMaintenance: plan,
	}}, nil
}

// runNetworkMove carries out a reviewed network move, checking it again first.
func (c *calls) runNetworkMove(ctx context.Context, ref resource.Ref, plan *v1.DockerMaintenance) error {
	if err := c.checkNetworkMove(ctx, ref, plan); err != nil {
		return err
	}
	mover, _ := c.fleetRangeMover()
	_, err := mover.MoveOutOfFleetRange(ctx, plan.GetNetworkMove())
	return err
}
