// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

// FleetVolume addresses a transfer operation to the authenticated agent on a single server.
func (s *Session) FleetVolume(ctx context.Context, ask *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	if !s.fleetVolumes {
		return nil, fmt.Errorf("%w: update both servers' agents before moving volumes", resource.ErrAgentTooOld)
	}
	timeout := 30 * time.Second
	switch ask.GetOperation() {
	case agentv1.FleetVolumeCall_OPERATION_RECEIVE:
		timeout = 2 * time.Minute
	case agentv1.FleetVolumeCall_OPERATION_CLOSE:
		timeout = 90 * time.Second
	case agentv1.FleetVolumeCall_OPERATION_UNSPECIFIED, agentv1.FleetVolumeCall_OPERATION_MEASURE,
		agentv1.FleetVolumeCall_OPERATION_ROOM, agentv1.FleetVolumeCall_OPERATION_ENDPOINT,
		agentv1.FleetVolumeCall_OPERATION_PUBLISH, agentv1.FleetVolumeCall_OPERATION_IMPORT:
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FleetVolume{FleetVolume: ask}}, timeout, nil)
	if err != nil {
		return nil, err
	}
	if r.GetFleetVolume() == nil {
		return nil, errors.New("the agent did not answer the volume move operation. Check the agent and try again")
	}
	return r.GetFleetVolume(), nil
}
