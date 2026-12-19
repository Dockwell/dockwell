// SPDX-License-Identifier: AGPL-3.0-only

// Package drain defines a log and metric export. Its server placement is derived from
// approved service IDs, never from a caller-supplied list of machines.
package drain

import (
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
)

// Type is the drain resource.
type Type struct{}

// Kind returns the wire kind.
func (Type) Kind() resource.Kind { return "drain" }

// IDPrefix identifies a drain.
func (Type) IDPrefix() string { return "drn" }

// Level is project by default. Multi-project exports use organization scope.
func (Type) Level() resource.Level { return resource.LevelProject }

// New returns an empty spec.
func (Type) New() proto.Message { return &r.DrainSpec{} }

// Unplaced keeps the key out of generic placement. Grants distribute it.
func (Type) Unplaced() {}

// CheckName validates the name used in plans.
func (Type) CheckName(name string) error { return resource.CheckLabel("drain", name, "shop-logs") }

// Validate supplies defaults. Revision resolves the allowlist in the same snapshot.
func (Type) Validate(m proto.Message) error {
	d, ok := m.(*r.DrainSpec)
	if !ok || !resource.IsLabel(d.GetConnection()) {
		return errors.New("choose a connection for the logs")
	}
	if len(d.GetSources()) == 0 {
		d.Sources = []string{drain.SourceLogs}
	}
	// Kept in one order, so an unchanged drain plans nothing.
	var sources []string
	for _, known := range slices.Concat(drain.AllSources, []string{drain.SourceActivity, drain.SourceAudit}) {
		if slices.Contains(d.GetSources(), known) {
			sources = append(sources, known)
		}
	}
	if len(sources) != len(slices.Compact(slices.Sorted(slices.Values(d.GetSources())))) {
		return errors.New("choose what to send: container logs or metrics, host metrics, Dockwell's own logs, the system log, logs of containers Dockwell didn't make, access logs, Activity or the audit log")
	}
	if slices.ContainsFunc(sources, drain.ControlSource) {
		if !drain.ControlOnly(sources) {
			return errors.New("send Activity and the audit log in a separate drain on this connection")
		}
		if len(d.GetAllow()) != 0 || len(d.GetServers()) != 0 || d.GetServerSelector() != "" {
			return errors.New("the control server sends these events. Leave out apps and servers")
		}
	}
	d.Sources = sources
	// The access log's options, with their defaults (ADR 0141 section 2),
	// and none on a drain that sends no access log, which plans as before.
	switch d.GetClientAddresses() {
	case "", drain.AddressesMasked, drain.AddressesFull:
	default:
		return errors.New("client addresses are masked or full")
	}
	switch {
	case !slices.Contains(sources, drain.SourceAccessLogs):
		d.QueryStrings, d.ClientAddresses = false, ""
	case d.GetClientAddresses() == "":
		d.ClientAddresses = drain.AddressesMasked
	}
	if !drain.OnServers(sources) {
		d.Servers, d.ServerSelector = nil, ""
	}
	if d.GetMinLevel() == "" {
		d.MinLevel = "info"
	}
	if !slices.Contains([]string{"trace", "debug", "info", "warn", "error", "fatal"}, d.GetMinLevel()) {
		return errors.New("choose a minimum level from trace to fatal")
	}
	if d.GetPace() == 0 {
		d.Pace = 1 << 20
	}
	if d.GetPace() > 16<<20 {
		return errors.New("the pace must be at most 16 MiB/s per server")
	}
	return nil
}
