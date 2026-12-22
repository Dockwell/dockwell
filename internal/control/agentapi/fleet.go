// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// fleetTimeout is how long an agent has to keep its fleet routes and have its
// ingress follow, or to say how their replicas are.
const fleetTimeout = 20 * time.Second

// BalancesFleet says whether a server's agent balances fleet routes across
// replicas on other servers, as its Hello said (ADR 0120).
func (s *Session) BalancesFleet() bool { return s.balancesFleet }

// FleetAddress reports whether the agent passed its kernel setup check.
func (s *Session) FleetAddress() bool { return s.fleetAddress }

// FleetAddressProblem is the receiving agent's host capability diagnostic.
func (s *Session) FleetAddressProblem() string { return s.fleetAddressProblem }

// FleetAddressReason is what FleetAddressProblem says, as a code the panel words.
// Unspecified from an agent older than the codes.
func (s *Session) FleetAddressReason() dockwellv1.FleetAddressReason {
	return s.fleetAddressReason
}

// PutFleet gives the agent its fleet routes, with each one's replicas on other
// servers, in place of what it had, and says which list it applied.
func (s *Session) PutFleet(ctx context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	if !s.balancesFleet {
		return 0, ErrOlderAgent
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_PutFleet{PutFleet: call}}, fleetTimeout, nil)
	if err != nil {
		return 0, err
	}
	if r.GetPutFleet() == nil {
		return 0, fmt.Errorf("%s's agent said nothing of the fleet routes it was given: %w", s.name, ErrOlderAgent)
	}
	return r.GetPutFleet().GetGeneration(), nil
}

// FleetStatus asks the agent how its fleet routes' replicas are, as its ingress
// sees them.
func (s *Session) FleetStatus(ctx context.Context) (*agentv1.FleetStatusResult, error) {
	if !s.balancesFleet {
		return nil, ErrOlderAgent
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FleetStatus{FleetStatus: &agentv1.FleetStatusCall{}}}, fleetTimeout, nil)
	if err != nil {
		return nil, err
	}
	if r.GetFleetStatus() == nil {
		return nil, fmt.Errorf("%s's agent said nothing of its fleet routes: %w", s.name, ErrOlderAgent)
	}
	return r.GetFleetStatus(), nil
}

// ConfigureCloudEntry changes the listener or the floating address for one entry.
func (s *Session) ConfigureCloudEntry(ctx context.Context, id string, sources []string, floating string) error {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ConfigureCloudEntry{
		ConfigureCloudEntry: &agentv1.ConfigureCloudEntryCall{Id: id, ProxySources: sources, FloatingIpv4: floating},
	}}, fleetTimeout, nil)
	if err != nil {
		return err
	}
	if r.GetConfigureCloudEntry() == nil {
		return errors.New("update the agent before using it as a cloud entry target")
	}
	return nil
}

// lookTimeout is how long an agent has for a look at a fleet domain: what a
// visitor would wait, with room for the stream.
const lookTimeout = 10 * time.Second

// LooksFleet says whether a server's agent looks at a fleet domain at another
// server's address, as its Hello said (ADR 0147).
func (s *Session) LooksFleet() bool { return s.looksFleet }

// FleetLook asks the agent to look at domain at another server's address, at
// each of paths, and says whether that server served it, and why not.
func (s *Session) FleetLook(ctx context.Context, domain, address string, paths []string) (bool, string, error) {
	if !s.looksFleet {
		return false, "", ErrOlderAgent
	}
	call := &agentv1.FleetLookCall{Domain: domain, Address: address, Paths: paths}
	// Asked again on each attempt: a call can go to the server's newer stream,
	// whose agent may not look.
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FleetLook{FleetLook: call}}, lookTimeout, func(on *Session) error {
		if !on.LooksFleet() {
			return ErrOlderAgent
		}
		return nil
	})
	if err != nil {
		return false, "", err
	}
	if r.GetFleetLook() == nil {
		return false, "", fmt.Errorf("%s's agent said nothing of its look: %w", s.name, ErrOlderAgent)
	}
	return r.GetFleetLook().GetServing(), r.GetFleetLook().GetReason(), nil
}
