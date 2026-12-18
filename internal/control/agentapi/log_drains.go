// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"fmt"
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
// It sends what the drain sends: a log record, a metric point, or both.
func (s *Session) CheckDrain(ctx context.Context, c *r.ConnectionSpec, sources []string) (*a.DrainCheckResult, error) {
	kind := kindOf(c)
	if len(sources) == 0 {
		sources = []string{drain.SourceLogs}
	}
	if !s.CanDrain(kind, sources) {
		return nil, ErrOlderAgent
	}
	call := &a.DrainCheckCall{Metrics: drain.Metrics(sources), NoLogs: !drain.Reads(sources)}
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

// CanDrain reports whether the server's agent can send these sources to a
// connection of this kind, within the drain budget.
func (s *Session) CanDrain(kind string, sources []string) bool {
	if s.drains.GetBudget() < drain.Budget || !slices.Contains(s.drains.GetKinds(), kind) {
		return false
	}
	for _, source := range sources {
		if !slices.Contains(s.drains.GetSources(), source) {
			return false
		}
	}
	// A source this control plane doesn't know, though an agent says it can.
	return drain.Known(sources)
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
		// Only what this agent says it sends. One that can't is left out,
		// so it forgets the drain rather than sending what it shouldn't.
		if !s.CanDrain(kindOf(entry.Connection), sourcesOf(entry.Spec)) {
			continue
		}
		ref := resource.Ref{Kind: "drain", Scope: s.server, Name: entry.ID}
		values, err := GrantValues(entry)
		if err != nil {
			return err
		}
		sealed, err := s.seal(ref, values)
		if err != nil {
			return err
		}
		g.Desired = append(g.Desired, &a.DesiredResource{Resource: &v.ResourceRef{Kind: "drain", Scope: s.server, Name: entry.ID}, Spec: sealed})
	}
	return s.write(&a.ConnectResponse{Message: &a.ConnectResponse_DrainGrant{DrainGrant: g}})
}

func kindOf(c *r.ConnectionSpec) string {
	switch {
	case c.GetLoki() != nil:
		return "loki"
	case c.GetDatadog() != nil:
		return "datadog"
	case c.GetSyslog() != nil:
		return "syslog"
	case c.GetHttpsJson() != nil:
		return "https_json"
	case drain.GRPC(c):
		return "otlp-grpc"
	}
	return "otlp"
}

func sourcesOf(d *r.DrainSpec) []string {
	if len(d.GetSources()) == 0 {
		return []string{drain.SourceLogs}
	}
	return d.GetSources()
}

// GrantValues is what a grant seals for an agent. A grant an agent from before
// slice 2 can't send as meant, such as metrics or gRPC, goes under spec2,
// and one an agent from before slice 3 can't, as Datadog, syslog and JSON
// lines, under spec3, and one of a server's own sources under spec4: an agent
// that doesn't read the key refuses the grant
// rather than sending logs for it.
func GrantValues(entry drain.Grant) (map[string]string, error) {
	if !drain.Known(entry.Spec.GetSources()) {
		return nil, fmt.Errorf("the drain %s names a source this control plane doesn't send; edit the drain to choose its sources again", entry.ID)
	}
	spec, err := drain.Pack(entry.Spec)
	if err != nil {
		return nil, err
	}
	connection, err := drain.Pack(entry.Connection)
	if err != nil {
		return nil, err
	}
	key := "spec"
	switch c := entry.Connection; {
	case drain.OnServers(entry.Spec.GetSources()):
		key = "spec4"
	case c.GetDatadog() != nil || c.GetSyslog() != nil || c.GetHttpsJson() != nil:
		key = "spec3"
	case !slices.Equal(sourcesOf(entry.Spec), []string{drain.SourceLogs}) || drain.GRPC(c):
		key = "spec2"
	}
	return map[string]string{"connection": connection, key: spec, "legacy": strconv.FormatBool(entry.Legacy)}, nil
}

// BeforeDrains sends the replacement grant before publishing a session.
func (agents *Agents) BeforeDrains(fn func(*Session)) { agents.beforeConnect = fn }

// DrainServer returns the authenticated server for the initial grant.
func (s *Session) DrainServer() string { return s.server }

// OnDrainStatus installs the receiver before streams start.
func (agents *Agents) OnDrainStatus(fn func(string, *v.DrainStatus)) { agents.drainStatus = fn }

// clocked records how far a server's clock is from this one's, by the time
// it stamped a sample with as it arrives.
func (agents *Agents) clocked(server string, at time.Time) {
	if agents == nil || at.IsZero() {
		return
	}
	agents.skewMu.Lock()
	defer agents.skewMu.Unlock()
	if agents.skew == nil {
		agents.skew = map[string]time.Duration{}
	}
	agents.skew[server] = time.Until(at).Round(time.Second)
}

// ClockSkew is how far a server's clock is ahead of the control server's, by
// its latest sample. Negative is behind.
func (agents *Agents) ClockSkew(server string) time.Duration {
	if agents == nil {
		return 0
	}
	agents.skewMu.Lock()
	defer agents.skewMu.Unlock()
	return agents.skew[server]
}
