// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"slices"
	"strconv"
	"time"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
)

// CheckDrain seals the connection for this stream only.
func (s *Session) CheckDrain(ctx context.Context, c *r.ConnectionSpec) (*a.DrainCheckResult, error) {
	kind := "otlp"
	if c.GetLoki() != nil {
		kind = "loki"
	}
	if s.drains.GetBudget() < drain.Budget || !slices.Contains(s.drains.GetKinds(), kind) || !slices.Contains(s.drains.GetSources(), "container-logs") {
		return nil, ErrOlderAgent
	}
	call := &a.DrainCheckCall{}
	packed, err := drain.Pack(c)
	if err != nil {
		return nil, err
	}
	res, err := s.call(ctx, &a.Call{Call: &a.Call_DrainCheck{DrainCheck: call}}, 30*time.Second, func(on *Session) error {
		sealed, err := on.seal(resource.ProbeRef("drain"), map[string]string{"connection": packed})
		call.Sealed = sealed
		return err
	})
	if err != nil {
		return nil, err
	}
	if res.GetDrainCheck() == nil {
		return nil, ErrOlderAgent
	}
	return res.GetDrainCheck(), nil
}

// GrantDrains replaces the server's set, including an empty set on removal.
func (s *Session) GrantDrains(ctx context.Context, grants []drain.Grant) error {
	if s.drains == nil {
		return ErrOlderAgent
	}
	g := &a.DrainGrant{Expires: time.Now().Add(drain.GrantLife).Unix()}
	// Even before the first drain a check must exclude every control
	// interface. A failed inventory can never prevent a forget.
	hosts, inventoryErr := netguard.InterfaceHosts(ctx)
	if inventoryErr != nil || len(hosts) == 0 {
		grants = nil
	}
	for _, host := range hosts {
		g.ControlAddresses = append(g.ControlAddresses, host.Addr().String())
	}
	for _, entry := range grants {
		ref := resource.Ref{Kind: "drain", Scope: s.server, Name: entry.ID}
		spec, err := drain.Pack(entry.Spec)
		if err != nil {
			return err
		}
		connection, err := drain.Pack(entry.Connection)
		if err != nil {
			return err
		}
		sealed, err := s.seal(ref, map[string]string{"connection": connection, "spec": spec, "legacy": strconv.FormatBool(entry.Legacy)})
		if err != nil {
			return err
		}
		g.Desired = append(g.Desired, &a.DesiredResource{Resource: &v.ResourceRef{Kind: "drain", Scope: s.server, Name: entry.ID}, Spec: sealed})
	}
	return s.write(&a.ConnectResponse{Message: &a.ConnectResponse_DrainGrant{DrainGrant: g}})
}

// BeforeDrains sends the replacement grant before publishing a session.
func (agents *Agents) BeforeDrains(fn func(*Session)) { agents.beforeConnect = fn }

// DrainServer returns the authenticated server for the initial grant.
func (s *Session) DrainServer() string { return s.server }

// OnDrainStatus installs the receiver before streams start.
func (agents *Agents) OnDrainStatus(fn func(string, *v.DrainStatus)) { agents.drainStatus = fn }
