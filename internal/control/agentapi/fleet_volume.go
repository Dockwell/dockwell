// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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

// ChecksFleetCache reports whether the agent can authenticate through a reader.
func (s *Session) ChecksFleetCache() bool { return s.fleetCacheCheck }

// CheckFleetCache sends the user's existing password sealed to the reader's agent.
func (s *Session) CheckFleetCache(ctx context.Context, ask *agentv1.CheckFleetCacheCall, target string, ref resource.Ref, user *spec.DatabaseUser) error {
	s.agents.mu.Lock()
	provider := s.agents.values
	s.agents.mu.Unlock()
	if provider == nil {
		return errors.New("the control plane has no keeper for the cache user's password")
	}
	values, err := provider.Values(ctx, target, ref, user)
	if err != nil {
		return err
	}
	defer clear(values)
	call := &agentv1.Call{Call: &agentv1.Call_CheckFleetCache{CheckFleetCache: ask}}
	r, err := s.call(ctx, call, time.Minute, func(on *Session) error {
		if !on.ChecksFleetCache() {
			return fmt.Errorf("%w: update the reader's agent before moving this cache", resource.ErrAgentTooOld)
		}
		ask.Sealed, err = on.seal(ref, values)
		return err
	})
	if err != nil {
		return err
	}
	if r.GetCheckFleetCache() == nil {
		return errors.New("the agent did not confirm the cache login")
	}
	return nil
}
