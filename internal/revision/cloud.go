// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/store"
)

// ErrCloudCleanup preserves the blueprint when a provider asset needs a cleanup plan.
var ErrCloudCleanup = errors.New("a cloud resource still needs cleanup")

// CloudEdit carries the settings before and after a provider resource change.
type CloudEdit struct {
	Ref           resource.Ref
	ID            string
	Before, After proto.Message
	// RemovedServer is the server this change takes out of the fleet.
	RemovedServer string
	Compromised   bool
	// AcceptedOutage applies only to this domain’s reviewed IPv4 gap.
	AcceptedOutage bool
	// Resolve is set on the cloud server whose lost create the change resolves
	// (ADR 0146).
	Resolve *CloudResolve
}

// CloudResolve is a reviewed resolution of a server create whose answer was
// lost: the receipt, by its resource ID, and the candidates to delete by their
// IDs at the provider, none to only close it (ADR 0146).
type CloudResolve struct {
	Receipt string
	// Entry pins the reviewed choice for an address. It carries no failover destination.
	Entry          bool     `json:",omitempty"`
	KeepAddress    bool     `json:",omitempty"`
	ReleaseOnly    bool     `json:",omitempty"`
	ObservedHolder string   `json:",omitempty"`
	AcceptHolder   string   `json:",omitempty"`
	RemoveAddress  bool     `json:",omitempty"`
	Delete         []string `json:",omitempty"`
	// Version is the receipt's version the plan was made at, and Shown the
	// candidates its review listed: the commit refuses a receipt that moved
	// since, and nothing outside Shown counts as reviewed (ADR 0146).
	Version int64
	Shown   []string `json:",omitempty"`
}

// CloudProvider plans and executes control-plane cloud operations.
type CloudProvider interface {
	PlanServerEntryRemoval(context.Context, string, bool) ([]Edit, []Note, error)
	PlanCloud(context.Context, string, CloudEdit) ([]resource.Step, error)
	ApplyCloud(context.Context, store.Change, CloudEdit, resource.ProviderStep) error
}

// SetCloudProvider wires the provider worker into the revision engine.
func (e *Engine) SetCloudProvider(p CloudProvider) { e.cloud = p }

func cloudKind(kind resource.Kind) bool { return kind == cloud.ServerKind || kind == cloud.EntryKind }

// checkCloudDetach catches targets added after the server removal was reviewed.
func checkCloudDetach(ctx context.Context, tx *store.Tx, plan *Plan) error {
	if plan == nil || plan.Removes == nil {
		return nil
	}
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	for i := range entries {
		entry := &entries[i]
		if store.HistoricalEntry(entry.State) || entry.State == "cleanup" || !slices.Contains(strings.Split(entry.Configured, ","), plan.Removes.Server) {
			continue
		}
		if !slices.ContainsFunc(plan.Resources, func(r ResourcePlan) bool { return r.Ref.Kind == cloud.EntryKind && r.Ref.Name == entry.Name }) {
			if entry.Provider == cloud.DigitalOcean {
				return fault.New(ErrStale, "the server now holds %s's reserved IP at DigitalOcean. Review a new server removal plan", entry.Name)
			}
			return fault.New(ErrStale, "the server now serves the Hetzner entry for %s. Review a new server removal plan", entry.Name)
		}
	}
	return nil
}

func cloudEntryRemoved(kind resource.Kind, rawSpec []byte) bool {
	return kind == cloud.EntryKind && rawSpec == nil
}

func cloudServerDeletionFailed(kind resource.Kind, cause error) bool {
	return kind == cloud.ServerKind && errors.Is(cause, ErrCloudCleanup)
}

func cloudEditOf(it *item, removes *Removal, resolve *CloudResolve) CloudEdit {
	edit := CloudEdit{Ref: it.ref, ID: it.id, Before: it.current, After: it.spec}
	if removes != nil {
		edit.RemovedServer, edit.Compromised = removes.Server, removes.Compromised
	}
	if resolve != nil && resolve.Receipt == it.id {
		edit.Resolve = resolve
	}
	return edit
}

func (o *FleetOutage) includesIPv4Gap(domain string) bool {
	return o != nil && slices.ContainsFunc(o.Gaps, func(g FleetGap) bool {
		return g.Family == 4 && strings.EqualFold(g.Domain, domain)
	})
}

func cloudStepOrder(step *resource.Step, removing bool) int {
	if step.Provider == nil {
		return 0
	}
	action := step.Provider.Action
	if removing && (action == resource.ProviderDeleteEntry || action == resource.ProviderDetachEntryTarget) {
		return -1
	}
	if action == resource.ProviderDeleteServer {
		return 1
	}
	return 0
}

func cloudWords(state StepState, step *resource.ProviderStep) string {
	var doing, done string
	at := "Hetzner"
	switch step.ProviderKind {
	case "digitalocean":
		at = "DigitalOcean"
	case "vultr":
		at = "Vultr"
	}
	switch step.Action {
	case resource.ProviderCreateServer:
		doing, done = "Creating the server at "+at, "Created the server at "+at
	case resource.ProviderWaitForServer:
		doing, done = "Waiting for the server to join", "The server joined Dockwell"
	case resource.ProviderDeleteServer:
		doing, done = "Deleting the server at "+at, "Deleted the server at "+at
	case resource.ProviderResolveCreate:
		doing, done = "Resolving the lost create at "+at, "Resolved the lost create at "+at
	case resource.ProviderCreateEntry:
		doing, done = "Creating the fleet entry at "+at, "Created the fleet entry at "+at
	case resource.ProviderDeleteEntry:
		doing, done = "Removing the fleet entry at "+at, "Removed the fleet entry at "+at
	case resource.ProviderDetachEntryTarget:
		doing, done = "Updating the entry at "+at, "Updated the entry at "+at
	default:
		return ""
	}
	switch state {
	case StepDone:
		return done
	case StepFailed:
		return "Could not finish. " + doing
	case StepSkipped:
		return "Skipped. " + doing
	default:
		return doing
	}
}

// CheckCloudResolve configures the check that runs as a resolution of a lost
// create commits: it gives a closure that runs inside the commit's transaction,
// refuses a receipt that changed since review, and revokes its ticket there
// (ADR 0146).
func (e *Engine) CheckCloudResolve(check func(context.Context, CloudResolve) (func(*store.Tx) error, error)) {
	e.checkCloudResolve = check
}

func (e *Engine) preflightCloudResolve(ctx context.Context, r *CloudResolve) (func(*store.Tx) error, error) {
	if r == nil {
		return nil, nil
	}
	if e.checkCloudResolve == nil {
		return nil, fault.New(ErrInvalid, "cloud provisioning is unavailable on this control plane")
	}
	return e.checkCloudResolve(ctx, *r)
}

// CheckCloudProject configures apply-time revalidation before committing any
// cloud.project create, token rotation, or disconnect (C11, D7). The returned
// verify closure, if non-nil, runs inside the store write transaction to reject
// concurrent DNS dependency changes as ErrStale.
func (e *Engine) CheckCloudProject(check func(context.Context, resource.Ref, *spec.CloudProject) (func(*store.Tx) error, error)) {
	e.checkCloudProject = check
}

func (e *Engine) preflightCloudProject(ctx context.Context, items []item) ([]func(*store.Tx) error, error) {
	if e.checkCloudProject == nil {
		return nil, nil
	}
	var checks []func(*store.Tx) error
	for i := range items {
		it := &items[i]
		if it.ref.Kind != cloud.ProjectKind {
			continue
		}
		var proj *spec.CloudProject
		if it.spec != nil {
			proj, _ = it.spec.(*spec.CloudProject)
		}
		verify, err := e.checkCloudProject(ctx, it.ref, proj)
		if err != nil {
			return nil, err
		}
		if verify != nil {
			checks = append(checks, verify)
		}
	}
	return checks, nil
}

// CloudChange reports a plan that changes a cloud project, server, or entry.
func (p *Plan) CloudChange() bool {
	for i := range p.Resources {
		r := &p.Resources[i]
		if r.Ref.Kind == cloud.ProjectKind || cloudKind(r.Ref.Kind) {
			return true
		}
	}
	return false
}

// cloudProviderOf is the provider a cloud item runs at: its server's spec says,
// or its receipt when it has none. Other items
// have none.
func cloudProviderOf(ctx context.Context, tx *store.Tx, it *item) (string, error) {
	if !cloudKind(it.ref.Kind) {
		return "", nil
	}
	for _, m := range []proto.Message{it.spec, it.current} {
		if s, ok := m.(*spec.FleetEntry); ok && s.GetProvider() != "" {
			return s.GetProvider(), nil
		}
		if s, ok := m.(*spec.CloudServerSpec); ok && s != nil && s.GetProvider() != "" {
			return s.GetProvider(), nil
		}
	}
	a, err := tx.CloudAsset(ctx, it.id)
	if errors.Is(err, store.ErrNotFound) {
		return cloud.Hetzner, nil
	}
	if err != nil {
		return "", err
	}
	if a.Provider == "" {
		return cloud.Hetzner, nil
	}
	return a.Provider, nil
}
