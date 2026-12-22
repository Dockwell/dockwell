// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// DNSMoveProblem is a plan or apply refusal the panel can word in its locale.
type DNSMoveProblem struct {
	Code       dockwellv1.DnsMoveDetailCode `json:"code"`
	Domain     string                       `json:"domain"`
	Zone       string                       `json:"zone,omitempty"`
	BatchID    string                       `json:"batchId,omitempty"`
	From       string                       `json:"from,omitempty"`
	To         string                       `json:"to,omitempty"`
	Nameserver string                       `json:"nameserver,omitempty"`
	RecordType string                       `json:"recordType,omitempty"`
	Address    string                       `json:"address,omitempty"`
	ReadyAt    *time.Time                   `json:"readyAt,omitempty"`
	Cancel     bool                         `json:"cancel,omitempty"`
}

// DNSMoveRefusal keeps the operator's message for CLI callers alongside its details.
type DNSMoveRefusal struct {
	Problem DNSMoveProblem
	Message string
}

func (r *DNSMoveRefusal) Error() string { return r.Message }

// ReasonDNSMoveRefused identifies the same refusal in an RPC or a failed step.
const ReasonDNSMoveRefused = "dns_move_refused"

// Publishing a route's domain at Cloudflare is steps of the route's change, which
// the control plane takes, not the route's server: its DNS record, and the rule a
// tunnel needs to send the zone to the server's proxy. They run before the server's
// steps, and the ones that take something away after them, so an app never points
// at a name that doesn't resolve (ADR 0104, sections 7 and 8).

// PublishRoute is a route a change makes, changes or removes, as publishing reads
// it: its spec before and after the change, nil where it has none.
type PublishRoute struct {
	Ref    resource.Ref
	ID     string
	Server string
	// Servers are every server the route runs on, as a fleet route's records point
	// at each of them (ADR 0120).
	Servers []string
	// PreviousServers is the placement the review starts from.
	PreviousServers []string
	Environment     string
	// Reverts is the change this one undoes or rolls back, if any: what that change
	// took on is let go, as it was before it.
	Reverts string
	// Project is the environment's project, where the change makes the environment,
	// as a new website's: empty otherwise, and read from the store.
	Project string
	// RemovesEntry says this change returns the domain to direct DNS first.
	RemovesEntry bool
	// ServerRemoval says this change is a reviewed server removal whose entry
	// target checks already ran in PlanServerEntryRemoval.
	ServerRemoval bool
	// ResumingDNSMove means this change already committed a reviewed cleanup.
	ResumingDNSMove bool
	// MoveRestorePeers holds the reviewed restoration set during a DNS cleanup retry.
	MoveRestorePeers string
	Before           *resourcev1.Route
	After            *resourcev1.Route
}

// dnsProviderKind is the kind whose changes can take steps at Cloudflare of their
// own, as setting a zone's mode or putting a kept record back (ADR 0104).
const dnsProviderKind resource.Kind = "dns.provider"

// PublishProvider is a DNS provider a change makes, changes or removes, as
// publishing reads it: its spec before and after the change, nil where it has none.
type PublishProvider struct {
	Ref    resource.Ref
	ID     string
	Before *resourcev1.DnsProvider
	After  *resourcev1.DnsProvider
}

// PublishCertificate is a shared DNS-01 certificate resource a change makes,
// changes or removes, as publishing reads it (ADR 0138, section 8, part d2).
type PublishCertificate struct {
	Ref    resource.Ref
	ID     string
	Before *resourcev1.DnsCertificate
	After  *resourcev1.DnsCertificate
}

// CertificatePublisher is an optional interface a Publisher may implement to
// inspect shared certificate edits alongside route and provider edits
// (ADR 0138, section 8, part d2).
type CertificatePublisher interface {
	PlanWithCertificates(ctx context.Context, changeID string, routes []PublishRoute, providers []PublishProvider, certs []PublishCertificate) (map[resource.Ref][]resource.Step, error)
}

// Publisher plans and takes a change's steps at Cloudflare.
type Publisher interface {
	// Plan works out the steps routes and DNS providers need at Cloudflare, by
	// resource: what each route publishes against what Dockwell wrote, and what
	// Cloudflare holds, and what each provider sets or puts back. One whose steps
	// can't be done refuses the plan, saying why.
	Plan(ctx context.Context, changeID string, routes []PublishRoute, providers []PublishProvider) (map[resource.Ref][]resource.Step, error)
	// Apply takes one step, and says what it did when that's more than the step's
	// own words, as a write that raced someone's in the dashboard.
	Apply(ctx context.Context, changeID string, route PublishRoute, step resource.ProviderStep) (said string, err error)
}

// PublishCommitter is an optional interface a Publisher may implement to update
// operational state (such as live DNS provider move phases, ADR 0138) once a
// route change finishes its steps.
type PublishCommitter interface {
	Committed(ctx context.Context, changeID string, routes []PublishRoute)
}

// DNSRemovalGuard checks outstanding provider writes before a route deletion
// commits. Once the route is gone the operator cannot propose its removal again.
type DNSRemovalGuard interface {
	CheckDNSRemoval(ctx context.Context, tx *store.Tx, routeID string) error
}

// Fence every removed route before entering the revision body. On a busy
// set, roll back and drop the engine lock before waiting, without replaying
// any revision work. The lease deadline only applies to the guard.
func (e *Engine) reviseWithDNSGuard(ctx context.Context, items []item, fence func(context.Context, *store.Tx) error, commit func(*store.RevisionTx) error) error {
	guard, ok := e.publisher.(DNSRemovalGuard)
	var removed []string
	if ok {
		for i := range items {
			it := &items[i]
			if _, route := it.current.(*resourcev1.Route); route && it.spec == nil && it.changes() {
				removed = append(removed, it.id)
			}
		}
	}
	attempt := func(wait context.Context) error {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
			// The fleet guard's leases are still its own, or nothing is written;
			// releasing them here lets the removal's handover below take them in
			// this same transaction (ADR 0147).
			if err := fence(wait, tx.Tx); err != nil {
				if errors.Is(err, store.ErrDNSLease) {
					return fault.New(ErrStale, "another change took a fleet domain's DNS records while this one was checked, so nothing changed. Apply it again")
				}
				return err
			}
			for _, id := range removed {
				if err := guard.CheckDNSRemoval(wait, tx.Tx, id); err != nil {
					if errors.Is(err, store.ErrDNSLease) {
						return err
					}
					return fault.New(ErrStale, "%s", err.Error())
				}
			}
			return commit(tx)
		})
	}
	if len(removed) == 0 {
		return attempt(ctx)
	}
	err := store.WaitForDNSLease(ctx, attempt)
	if errors.Is(err, store.ErrDNSLease) {
		return fault.New(ErrStale, "%s", err.Error())
	}
	return err
}

// DNSReleaseCommitter records an interrupted Start's move alongside a release revision.
type DNSReleaseCommitter interface {
	PrepareDNSRelease(ctx context.Context, tx *store.Tx, changeID string, route PublishRoute) error
}

// SetPublisher has the engine plan and take steps at Cloudflare. Nil, as tests that
// publish nothing leave it, plans none, and a route that asks to publish refuses
// its plan.
func (e *Engine) SetPublisher(p Publisher) { e.publisher = p }

// publishing gathers the change's routes that publish, before or after, and plans
// their steps at Cloudflare, by route.
func (e *Engine) publishing(ctx context.Context, changeID string, items []item, reverts string, removal *Removal, resolve *CloudResolve) (map[resource.Ref][]resource.Step, error) {
	provided := map[resource.Ref][]resource.Step{}
	var routes []PublishRoute
	var providers []PublishProvider
	var certs []PublishCertificate
	removedEntries := map[string]bool{}
	if removal != nil {
		for i := range items {
			it := &items[i]
			if it.ref.Kind == cloud.EntryKind && it.spec == nil {
				removedEntries[it.ref.Name] = true
			}
		}
	}
	for i := range items {
		it := &items[i]
		if cloudKind(it.ref.Kind) {
			// Automatic rollback restores revisions only. The operation itself
			// either completed or recorded what needs a separate reviewed cleanup.
			if reverts != "" {
				continue
			}
			if e.cloud == nil {
				return nil, fault.New(ErrInvalid, "cloud provisioning is unavailable on this control plane")
			}
			// A reviewed retirement clears the unpublished entry spec and
			// archives its receipt at commit. It sends no provider operation.
			if it.ref.Kind == cloud.EntryKind && it.spec == nil && slices.ContainsFunc(items, func(other item) bool {
				project, ok := other.spec.(*resourcev1.CloudProject)
				return ok && project.GetProvider() == cloud.DigitalOcean && slices.ContainsFunc(project.GetRetire(), func(r *resourcev1.CloudRetire) bool { return r.GetReceipt() == it.id })
			}) {
				continue
			}
			steps, err := e.cloud.PlanCloud(ctx, changeID, cloudEditOf(it, removal, resolve))
			if err != nil {
				return nil, err
			}
			provided[it.ref] = steps
			continue
		}
		if it.ref.Kind == dnsProviderKind {
			before, _ := it.current.(*resourcev1.DnsProvider)
			after, _ := it.spec.(*resourcev1.DnsProvider)
			if before != nil || after != nil {
				providers = append(providers, PublishProvider{Ref: it.ref, ID: it.id, Before: before, After: after})
			}
			continue
		}
		if it.ref.Kind == certificate.Kind {
			before, _ := it.current.(*resourcev1.DnsCertificate)
			after, _ := it.spec.(*resourcev1.DnsCertificate)
			if before != nil || after != nil {
				certs = append(certs, PublishCertificate{Ref: it.ref, ID: it.id, Before: before, After: after})
			}
			continue
		}
		if it.ref.Kind != routeKind {
			continue
		}
		pr := publishRouteOf(it, "")
		pr.RemovesEntry = removedEntries[pr.Before.GetDomain()]
		pr.ServerRemoval = removal != nil && !pr.RemovesEntry
		if pr.After.GetFleet().GetOwnerDns() {
			keys := e.keysWith(ctx, items)
			if err := e.checkFleetProof(ctx, keys, &pr, e.projectOf(ctx, keys, pr.Environment), nil); err != nil {
				return nil, err
			}
		}
		if pr.Before.GetPublish() == nil && pr.After.GetPublish() == nil {
			continue
		}
		if len(it.servers) > 0 {
			pr.Server = it.servers[0]
		}
		pr.Servers = slices.Clone(it.servers)
		pr.Reverts = reverts
		for j := range items {
			if items[j].ref.Kind == scope.EnvironmentKind && items[j].id == pr.Environment {
				pr.Project = items[j].ref.Scope
			}
		}
		routes = append(routes, pr)
	}
	if e.publisher == nil {
		if len(routes) > 0 {
			return nil, fault.New(ErrInvalid, "this control plane doesn't publish domains at Cloudflare, so %s can't be published here", routes[0].Ref.Name)
		}
		for _, p := range providers {
			if len(p.After.GetPutBack()) > 0 || !slices.Equal(p.Before.GetStrictZones(), p.After.GetStrictZones()) {
				return nil, fault.New(ErrInvalid, "this control plane doesn't write at Cloudflare, so %s can't set a zone's mode or put a record back here", p.Ref.Name)
			}
		}
		return provided, nil
	}
	if len(routes) == 0 && len(providers) == 0 && len(certs) == 0 {
		return provided, nil
	}
	var steps map[resource.Ref][]resource.Step
	var err error
	if cp, ok := e.publisher.(CertificatePublisher); ok {
		steps, err = cp.PlanWithCertificates(ctx, changeID, routes, providers, certs)
	} else {
		steps, err = e.publisher.Plan(ctx, changeID, routes, providers)
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrLiveProviderMove) && !errors.Is(err, ErrNeedsRole) {
		// What stops publishing stops the plan, in its own words.
		return nil, fault.New(ErrInvalid, "%w", err)
	}
	if err == nil {
		err = e.checkPublishingCertificates(ctx, items, routes, steps)
	}
	for ref, list := range steps {
		provided[ref] = list
	}
	return provided, err
}

// publishRouteOf is the route a step at Cloudflare is for, as the run has it.
func publishRouteOf(it *item, server string) PublishRoute {
	before, _ := it.current.(*resourcev1.Route)
	after, _ := it.spec.(*resourcev1.Route)
	servers := slices.Clone(it.servers)
	if len(servers) == 0 {
		servers = slices.Clone(it.placed)
	}
	return PublishRoute{Ref: it.ref, ID: it.id, Server: server, Servers: servers, PreviousServers: it.placed, Environment: it.ref.Scope, Before: before, After: after, ResumingDNSMove: it.resumeDNSMove}
}

// resumeDNSMove reads the one-time flags from the reviewed edit, where they
// are kept even though the committed route revision strips them.
func (e *Engine) resumeDNSMove(ctx context.Context, tx *store.Tx, it *item, ci *store.ChangeItem, asked []byte) error {
	route, ok := it.current.(*resourcev1.Route)
	if !ok || route.GetPublish() == nil || route.GetPublish().GetMove() != nil ||
		ci.Spec == nil || ci.ResourceID != it.id || ci.BaseRevision == 0 || it.base > ci.BaseRevision+1 {
		return nil
	}
	spec, err := e.kinds.Decode(it.ref.Kind, asked)
	if err != nil {
		return err
	}
	reviewed := spec.(*resourcev1.Route)
	pub := reviewed.GetPublish()
	if pub == nil || pub.GetMove() != nil {
		return nil
	}
	plain := proto.CloneOf(reviewed)
	plain.Publish.ReleasePrevious, plain.Publish.ReleaseMove = false, false
	plain.Publish.FinishDnsMove, plain.Publish.CancelDnsMove, plain.Publish.ReleaseDnsMove = false, false, false
	if !proto.Equal(route, plain) {
		return nil
	}
	if !pub.GetFinishDnsMove() && !pub.GetCancelDnsMove() && !pub.GetReleaseDnsMove() {
		prev, err := tx.GetRevision(ctx, it.id, ci.BaseRevision)
		if err != nil {
			return err
		}
		old, err := e.decode(ctx, tx, store.InRevision(it.id, prev.Kind, prev.Revision), prev.Spec)
		if err != nil {
			return err
		}
		before, _ := old.(*resourcev1.Route)
		if before.GetPublish().GetMove() == nil {
			return nil
		}
		pub.FinishDnsMove = pub.GetProvider() == before.GetPublish().GetMove().GetProvider()
		pub.CancelDnsMove = pub.GetProvider() == before.GetPublish().GetProvider()
		if !pub.FinishDnsMove && !pub.CancelDnsMove {
			return nil
		}
	}
	it.spec, it.resumeDNSMove = reviewed, true
	return nil
}

// providerWords says what a provider step does, as a step's message.
func providerWords(state StepState, p *resource.ProviderStep) string {
	var doing, did string
	switch p.Action {
	case resource.ProviderCreateRecord:
		doing, did = "Writing the DNS record for "+p.Name, "Wrote the DNS record for "+p.Name
	case resource.ProviderReleaseDNS:
		doing, did = "Releasing DNS management for "+p.Name, "Released DNS management for "+p.Name
	case resource.ProviderDNSAddressStays:
		doing, did = p.Routing, p.Routing
	case resource.ProviderMoveCertificateProof:
		doing, did = "Renewing the HTTPS certificate for "+p.Name+" through "+p.Provider, "Renews the HTTPS certificate for "+p.Name+" through "+p.Provider
	case resource.ProviderDeleteRecord:
		doing, did = "Removing the DNS record for "+p.Name, "Removed the DNS record for "+p.Name
	case resource.ProviderReplaceRecord:
		doing, did = "Replacing the DNS record for "+p.Name, "Replaced the DNS record for "+p.Name
	case resource.ProviderTakeOnRecord:
		doing, did = "Taking on the DNS record for "+p.Name, "Took on the DNS record for "+p.Name
	case resource.ProviderRestoreRecord:
		doing, did = "Putting back the DNS record for "+p.Name, "Put back the DNS record for "+p.Name
	case resource.ProviderAddRule:
		doing, did = fmt.Sprintf("Adding %s to the tunnel %s", p.Name, p.Target), fmt.Sprintf("Added %s to the tunnel %s", p.Name, p.Target)
	case resource.ProviderRemoveRule:
		doing, did = fmt.Sprintf("Removing %s from the tunnel %s", p.Name, p.Target), fmt.Sprintf("Removed %s from the tunnel %s", p.Name, p.Target)
	case resource.ProviderRestoreRule:
		doing, did = fmt.Sprintf("Putting back %s in the tunnel %s", p.Name, p.Target), fmt.Sprintf("Put back %s in the tunnel %s", p.Name, p.Target)
	case resource.ProviderDisableDNSSEC:
		doing, did = "Turning off DNSSEC for "+p.Target, "Turned off DNSSEC for "+p.Target
	case resource.ProviderSetZoneMode:
		doing, did = fmt.Sprintf("Setting %s to %s", p.Name, p.To), fmt.Sprintf("Set %s to %s", p.Name, p.To)
	case resource.ProviderKeepRule:
		doing, did = fmt.Sprintf("Keeping %s in the tunnel %s", p.Name, p.Target), fmt.Sprintf("Kept %s in the tunnel %s", p.Name, p.Target)
	case resource.ProviderTakeOnRule:
		doing, did = fmt.Sprintf("Taking on %s in the tunnel %s", p.Name, p.Target), fmt.Sprintf("Took on %s in the tunnel %s", p.Name, p.Target)
	case resource.ProviderMoveRule:
		doing, did = fmt.Sprintf("Moving %s in the tunnel %s to the server's proxy", p.Name, p.Target), fmt.Sprintf("Moved %s in the tunnel %s to the server's proxy", p.Name, p.Target)
	default:
		if p.Action >= resource.ProviderCreateServer {
			return cloudWords(state, p)
		}
	}
	at := " at " + dnsprovider.DisplayName(p.ProviderKind)
	switch state {
	case StepQueued, StepWaiting:
		return "Waiting: " + doing + at
	case StepRunning:
		return doing + at
	case StepDone:
		return did + at
	case StepFailed:
		return "Couldn't finish: " + doing + at
	case StepSkipped:
		return "Skipped: " + doing + at
	}
	return doing
}

// publishingServer is the one server a route on several takes its steps at
// Cloudflare on, the last of them, or empty for a route on one, whose steps go on
// its server's plan as ever (ADR 0120).
func publishingServer(it *item) string {
	if it.ref.Kind != routeKind {
		return ""
	}
	servers := it.servers
	if len(servers) == 0 {
		servers = it.placed
	}
	if len(servers) < 2 {
		return ""
	}
	return slices.Max(servers)
}
