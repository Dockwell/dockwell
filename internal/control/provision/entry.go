// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	stateSwitching = "switching"
	stateDraining  = "draining"
	stateRetired   = "retired"
)

// Target is an enrolled server eligible to carry a fleet domain.
type Target struct {
	ServerID, Owner string
	ProviderID      int64
	Healthy, Known  bool
	Droplet         string
	Failed          bool
	ProvenUntil     time.Time
}

// EntryRoutes connects provider targets to the existing fleet ingress implementation.
type EntryRoutes interface {
	Targets(ctx context.Context, domain, pool, location string, floating bool) ([]Target, error)
	Configure(ctx context.Context, server, marker string, proxySources []string, floatingIPv4 string) error
	CheckDNS(ctx context.Context, domain string) error
	DNS(ctx context.Context, asset store.CloudAsset, enable bool) error
	Fallback(ctx context.Context, asset store.CloudAsset, excluded string, mode FallbackMode) (bool, error)
	Probe(ctx context.Context, asset store.CloudAsset) bool
}

// PlanEntry reviews a fleet domain's cutover to or from provider entry.
func (m *Manager) PlanEntry(ctx context.Context, r *api.PlanFleetEntryRequest, by revision.By) (*revision.Plan, error) {
	if m.EntryRoutes == nil {
		return nil, fault.New(revision.ErrInvalid, "fleet ingress is unavailable on this control plane")
	}
	domain := strings.ToLower(strings.TrimSpace(r.GetDomain()))
	if err := (cloud.Entry{}).CheckName(domain); err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	ref, err := m.ref(ctx, cloud.EntryKind, domain)
	if err != nil {
		return nil, err
	}
	if r.GetProvider() == DigitalOcean {
		return m.planAddress(ctx, r, ref, by)
	}
	if r.GetProvider() != "" && r.GetProvider() != Hetzner || r.GetKeepAddress() || r.GetAcceptHolder() != "" {
		return nil, fault.New(revision.ErrInvalid, "Only Hetzner load balancers can be a fleet entry. Use a reserved IP at DigitalOcean, or keep %s’s servers’ own records", domain)
	}
	if r.GetRemove() {
		row, current, err := m.namedAsset(ctx, cloud.EntryKind, domain)
		if err == nil && current.Provider == DigitalOcean {
			return nil, fault.New(revision.ErrInvalid, "review the reserved IP at DigitalOcean before removing it")
		}
		if errors.Is(err, store.ErrNotFound) {
			return nil, fault.New(revision.ErrInvalid, "%s has no Hetzner Cloud entry to remove", domain)
		}
		if err != nil {
			return nil, err
		}
		moving, manualDNS, err := m.entryMoveAndManualState(ctx, domain)
		if err != nil {
			return nil, err
		}
		if moving {
			return nil, fault.New(revision.ErrInvalid, "%s has a DNS provider move in progress, so its Hetzner Cloud entry cannot be removed yet. Finish or cancel the DNS provider move first", domain)
		}
		note := "Restore direct DNS to healthy ingress servers, wait 60 s for cached DNS, then stop billing for the Hetzner Cloud entry."
		if manualDNS {
			if addrs := m.manualDNSIngressAddresses(ctx, domain, ""); len(addrs) > 0 {
				note = fmt.Sprintf("DNS for %s is managed outside Dockwell. Point %s at %s before removing the Hetzner Cloud entry, then Dockwell will wait 60 s and stop billing for the entry at Hetzner.", domain, domain, strings.Join(addrs, ", "))
			} else {
				note = fmt.Sprintf("DNS for %s is managed outside Dockwell. Point %s at your ingress servers before removing the Hetzner Cloud entry, then Dockwell will wait 60 s and stop billing for the entry at Hetzner.", domain, domain)
			}
		}
		return m.propose(ctx, by, "Remove the Hetzner Cloud entry for "+domain, revision.Edit{Ref: ref, Base: row.Revision},
			revision.Note{Ref: ref, Message: note})
	}
	project, p, err := m.connected(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.EntryRoutes.CheckDNS(ctx, domain); err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	c, err := p.Catalog(ctx)
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	m.order(&c)
	location := r.GetLocation()
	if location == "" && len(c.Locations) > 0 {
		location = c.Locations[0].Name
	}
	if choose(c.Locations, location).Name == "" || r.GetPool() == "" {
		return nil, fault.New(revision.ErrInvalid, "choose a Hetzner location and an ingress pool")
	}
	kind := "load balancer"
	note := "Visitors reach the load balancer over TCP. Ingress servers still terminate TLS and accept PROXY headers only from the load balancer's addresses."
	var price, size string
	if r.GetFloatingIp() {
		kind = "floating IP"
		price = cost(at(c.Floating, location))
		note = "IPv4 visitors reach one healthy server through the floating address. IPv6 visitors keep their direct DNS records. TLS stays at ingress. Moving the floating address can interrupt IPv4 connections."
	} else {
		byCost(c.Balancers, location)
		t := choose(c.Balancers, r.GetLoadBalancerType())
		if r.GetLoadBalancerType() == "" && len(c.Balancers) > 0 {
			t = c.Balancers[0]
		}
		size, price = t.Name, cost(at(t.Prices, location))
	}
	if price == "" {
		return nil, fault.New(revision.ErrInvalid, "Hetzner did not list a price for that entry in this location")
	}
	targets, err := m.EntryRoutes.Targets(ctx, domain, r.GetPool(), location, r.GetFloatingIp())
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	if !slices.ContainsFunc(targets, func(t Target) bool { return t.Healthy }) {
		return nil, fault.New(revision.ErrInvalid, "the pool has no healthy provisioned server serving this domain. Check its traffic path")
	}
	return m.propose(ctx, by, "Create a Hetzner "+kind+" for "+domain,
		revision.Edit{Ref: ref, MustCreate: true, Spec: &spec.FleetEntry{
			Provider: Hetzner,
			Location: location, Pool: r.GetPool(), LoadBalancerType: size, FloatingIp: r.GetFloatingIp(), Cost: price,
			ConnectionRevision: int32(project.Revision), //nolint:gosec // the revision number fits the public API
		}},
		revision.Note{Ref: ref, Message: fmt.Sprintf("Hetzner lists %s for the %s in %s before usage charges. DNS will point at the entry when it serves the domain.", price, kind, location)},
		revision.Note{Ref: ref, Message: note})
}

func (m *Manager) decodeRoute(ctx context.Context, tx *store.Tx, r store.Resource) (*spec.Route, bool) {
	if m.Secrets != nil {
		msg, err := m.Secrets.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, false
		}
		rt, ok := msg.(*spec.Route)
		return rt, ok
	}
	var rt spec.Route
	if proto.Unmarshal(r.Spec, &rt) != nil {
		return nil, false
	}
	return &rt, true
}

func (m *Manager) entryMoveAndManualState(ctx context.Context, domain string) (moving, manualDNS bool, err error) {
	err = m.DB.View(ctx, func(tx *store.Tx) error {
		mv, merr := tx.DNSProviderMoveOf(ctx, domain)
		if merr == nil && store.IsActiveDNSMovePhase(mv.Phase) {
			moving = true
			return nil
		}
		if merr != nil && !errors.Is(merr, store.ErrNotFound) {
			return merr
		}
		// If DNS management was released (route now uses ROUTE_WAY_FRONT / manual
		// DNS), tell the operator honestly that manual DNS stays theirs to update.
		routes, rerr := tx.ListKind(ctx, "route")
		if rerr != nil {
			return rerr
		}
		var found, manual bool
		for i := range routes {
			rt, ok := m.decodeRoute(ctx, tx, routes[i])
			if !ok || rt.GetFleet() == nil || !strings.EqualFold(rt.GetDomain(), domain) {
				continue
			}
			found = true
			pub := rt.GetPublish()
			if pub == nil || pub.GetWay() == spec.RouteWay_ROUTE_WAY_FRONT || pub.GetWay() == spec.RouteWay_ROUTE_WAY_UNSPECIFIED {
				manual = true
			} else {
				manual = false
				break
			}
		}
		manualDNS = found && manual
		return nil
	})
	return moving, manualDNS, err
}

func (m *Manager) manualDNSIngressAddresses(ctx context.Context, domain, excludeServer string) []string {
	if m.Fleet == nil {
		return nil
	}
	placed := map[string]bool{}
	_ = m.DB.View(ctx, func(tx *store.Tx) error {
		routes, err := tx.ListKind(ctx, "route")
		if err != nil {
			return err
		}
		for i := range routes {
			rt, ok := m.decodeRoute(ctx, tx, routes[i])
			if !ok || rt.GetFleet() == nil || !strings.EqualFold(rt.GetDomain(), domain) {
				continue
			}
			servers, err := tx.Placement(ctx, routes[i].ID, routes[i].Revision)
			if err != nil {
				continue
			}
			for _, s := range servers {
				if s != "" && s != excludeServer {
					placed[s] = true
				}
			}
		}
		return nil
	})
	if len(placed) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, s := range m.Fleet() {
		if !placed[s.GetId()] {
			continue
		}
		for _, raw := range []string{s.GetNetwork().GetIpv4().GetAddress(), s.GetNetwork().GetIpv6().GetAddress()} {
			addr := strings.TrimSpace(raw)
			if ip, err := netip.ParseAddr(addr); err == nil && resource.IsPublicAddress(ip.Unmap()) {
				canonical := ip.Unmap().String()
				if !seen[canonical] {
					seen[canonical] = true
					out = append(out, canonical)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func configured(a store.CloudAsset) []string {
	if a.Configured == "" {
		return nil
	}
	return strings.Split(a.Configured, ",")
}

func (m *Manager) configureTarget(ctx context.Context, a *store.CloudAsset, t Target, floating bool) error {
	prior := configured(*a)
	if !slices.Contains(prior, t.ServerID) {
		prior = append(prior, t.ServerID)
		slices.Sort(prior)
		a.Configured = strings.Join(prior, ",")
		if err := m.DB.Update(ctx, func(tx *store.Tx) error {
			server, err := tx.GetServer(ctx, t.ServerID)
			if err != nil {
				return err
			}
			pending, err := tx.ServerRemovalPending(ctx, t.ServerID)
			if err != nil {
				return err
			}
			if server.RevokedAt != nil || pending {
				return errors.New("the target was removed from Dockwell")
			}
			return tx.PutCloudAsset(ctx, *a)
		}); err != nil {
			return err
		}
	}
	sources, ip := []string{}, ""
	if floating {
		ip = a.IPv4
	} else {
		for _, addr := range []string{a.IPv4, a.IPv6} {
			if addr != "" {
				sources = append(sources, addr)
			}
		}
	}
	return m.EntryRoutes.Configure(ctx, t.ServerID, a.Marker, sources, ip)
}

func (m *Manager) clearTarget(ctx context.Context, a *store.CloudAsset, server string) error {
	if err := m.checkOutsideFleet(ctx, server); err != nil {
		if !errors.Is(err, revision.ErrInvalid) {
			return err
		}
		if err := m.EntryRoutes.Configure(ctx, server, a.Marker, nil, ""); err != nil {
			return err
		}
	}
	list := slices.DeleteFunc(configured(*a), func(id string) bool { return id == server })
	next := *a
	next.Configured = strings.Join(list, ",")
	if err := m.record(ctx, next); err != nil {
		return err
	}
	*a = next
	return nil
}

func (m *Manager) syncTargets(ctx context.Context, p Provider, a *store.CloudAsset, s *spec.FleetEntry, initial bool) error {
	targets, err := m.EntryRoutes.Targets(ctx, a.Name, s.GetPool(), s.GetLocation(), s.GetFloatingIp())
	if err != nil {
		return err
	}
	slices.SortFunc(targets, func(a, b Target) int { return strings.Compare(a.ServerID, b.ServerID) })
	if !slices.ContainsFunc(targets, func(t Target) bool { return t.Healthy }) {
		if initial {
			return errors.New("the pool has no healthy server ready for the Hetzner entry")
		}
		m.targetChecks.Delete(a.ResourceID)
		if slices.ContainsFunc(targets, func(t Target) bool { return !t.Known }) {
			return nil
		}
		return m.targetAlert(ctx, *a, true)
	}
	prior, _ := m.targetChecks.Load(a.ResourceID)
	if check, ok := prior.(entryCheck); !initial && ok && time.Since(check.at) < 10*time.Minute && slices.Equal(check.targets, targets) {
		return nil
	}
	if !initial {
		if err := m.targetAlert(ctx, *a, false); err != nil {
			return err
		}
	}
	entry, err := p.Entry(ctx, a.ProviderID, s.GetFloatingIp())
	if err != nil {
		return err
	}
	if entry.Owner != a.Marker {
		return errors.New("the Hetzner entry no longer has Dockwell's ownership marker")
	}
	wanted := map[int64]Target{}
	for _, t := range targets {
		if t.Healthy || !initial && !s.GetFloatingIp() && !t.Known && slices.Contains(entry.Targets, t.ProviderID) {
			wanted[t.ProviderID] = t
		}
	}
	if s.GetFloatingIp() && len(wanted) > 1 {
		// Keep the current healthy owner. Fail over by Dockwell server ID otherwise.
		keep := int64(0)
		for _, id := range entry.Targets {
			if _, ok := wanted[id]; ok {
				keep = id
			}
		}
		for _, t := range targets {
			if _, ok := wanted[t.ProviderID]; !ok {
				continue
			}
			if keep == 0 {
				keep = t.ProviderID
			}
			if t.ProviderID != keep {
				delete(wanted, t.ProviderID)
			}
		}
	}
	// Add a working replacement before removing the old target. Assigning a
	// floating IP automatically detaches it from the previous server.
	for _, t := range targets {
		if _, ok := wanted[t.ProviderID]; !ok || !t.Healthy {
			continue
		}
		if !slices.Contains(entry.Targets, t.ProviderID) {
			node, err := p.Server(ctx, t.ProviderID)
			if err != nil || node.Owner != t.Owner {
				return errors.New("a target could not be verified in the connected Hetzner project")
			}
			if err := m.configureTarget(ctx, a, t, s.GetFloatingIp()); err != nil {
				return err
			}
			action, err := p.SetTarget(ctx, entry.ID, t.ProviderID, true, s.GetFloatingIp())
			if err != nil {
				return err
			}
			if err := p.Wait(ctx, action); err != nil {
				return err
			}
		}
	}
	for _, id := range cloneTargets(entry.Targets) {
		if _, keep := wanted[id]; keep || s.GetFloatingIp() {
			continue
		}
		action, err := p.SetTarget(ctx, entry.ID, id, false, s.GetFloatingIp())
		if err != nil {
			return err
		}
		if err := p.Wait(ctx, action); err != nil {
			return err
		}
	}
	// Retire listeners and floating addresses once Hetzner has retargeted traffic.
	// Retry a disconnected guest while retaining its configuration receipt.
	for _, server := range configured(*a) {
		active := false
		for _, t := range wanted {
			active = active || t.ServerID == server
		}
		if !active {
			if err := m.clearTarget(ctx, a, server); err != nil {
				return err
			}
		}
	}
	if !initial {
		m.targetChecks.Store(a.ResourceID, entryCheck{at: time.Now(), targets: slices.Clone(targets)})
	}
	return nil
}

func (m *Manager) runEntry(ctx context.Context, p Provider, connection int, c store.Change, edit revision.CloudEdit, step resource.ProviderAction) error {
	if m.EntryRoutes == nil {
		return errors.New("fleet ingress is unavailable on this control plane")
	}
	claim := make(chan struct{})
	for {
		actual, busy := m.entryOperations.LoadOrStore(edit.ID, claim)
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-actual.(chan struct{}):
		}
	}
	defer func() { m.entryOperations.Delete(edit.ID); close(claim) }()
	defer m.targetChecks.Delete(edit.ID)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	a, err := m.asset(ctx, edit.ID)
	if step == resource.ProviderDeleteEntry || step == resource.ProviderDetachEntryTarget {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		s, ok := edit.Before.(*spec.FleetEntry)
		if !ok {
			s, err = m.deletedEntrySpec(ctx, a.ResourceID)
			if err != nil {
				return err
			}
		}
		if step == resource.ProviderDetachEntryTarget {
			return m.detachEntryTarget(ctx, p, &a, s, edit)
		}
		if err := m.deleteEntry(ctx, p, &a, s, false, edit); err != nil {
			if a.State != stateDraining || errors.Is(err, context.Canceled) {
				return err
			}
			return fmt.Errorf("the entry at Hetzner for %s may still bill because deletion failed. Review its removal in the traffic path: %w", a.Name, errors.Join(revision.ErrCloudCleanup, err))
		}
		return m.complete(ctx, a, c, "cloud_entry.delete", true)
	}
	s, ok := edit.After.(*spec.FleetEntry)
	if !ok {
		return errors.New("the reviewed fleet entry is missing")
	}
	if errors.Is(err, store.ErrNotFound) {
		if connection != int(s.GetConnectionRevision()) {
			return errors.New("the Hetzner token changed. Review a new plan")
		}
		a = m.newAsset(c, edit, s.GetLocation())
		if err := m.record(ctx, a); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if a.ChangeID != c.ID {
		return errors.New("another change owns this Hetzner entry. Review its activity")
	}
	if a.State == stateReady {
		return nil
	}
	err = m.createEntry(ctx, p, c, &a, s)
	if err == nil {
		return nil
	}
	if parent.Err() != nil {
		return parent.Err()
	}
	clean, stop := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer stop()
	if cleanup := m.deleteEntry(clean, p, &a, s, true, revision.CloudEdit{}); cleanup != nil {
		return errors.Join(err, cleanupError(a), cleanup)
	}
	if cleanup := m.finishEntryReceipt(clean, a); cleanup != nil {
		return errors.Join(err, cleanupError(a), cleanup)
	}
	return fmt.Errorf("%w. Dockwell cleaned up the Hetzner entry", err)
}

func (m *Manager) createEntry(ctx context.Context, p Provider, change store.Change, a *store.CloudAsset, s *spec.FleetEntry) error {
	if a.ProviderID == 0 {
		entry, err := p.FindEntry(ctx, a.Marker, s.GetFloatingIp())
		if errors.Is(err, ErrMissing) {
			entry, a.ActionID, err = p.CreateEntry(ctx, EntrySpec{
				Name: a.Marker, Location: a.Location,
				Type: s.GetLoadBalancerType(), Floating: s.GetFloatingIp(), Owner: a.Marker,
			})
		}
		if entry.ID > 0 {
			a.ProviderID, a.IPv4, a.IPv6 = entry.ID, address(entry.Address), address(entry.IPv6)
		}
		if err != nil {
			return err
		}
		if err := m.record(ctx, *a); err != nil {
			return err
		}
	}
	if err := p.Wait(ctx, a.ActionID); err != nil {
		return err
	}
	entry, err := p.Entry(ctx, a.ProviderID, s.GetFloatingIp())
	if err != nil {
		return err
	}
	a.IPv4, a.IPv6 = address(entry.Address), address(entry.IPv6)
	if !resource.IsPublicAddress(entry.Address) {
		return errors.New("the Hetzner entry did not receive a public IPv4 address")
	}
	if err := m.syncTargets(ctx, p, a, s, true); err != nil {
		return err
	}
	for !m.EntryRoutes.Probe(ctx, *a) {
		select {
		case <-ctx.Done():
			return errors.New("the Hetzner entry did not serve the domain over HTTPS")
		case <-time.After(2 * time.Second):
		}
	}
	a.State = stateSwitching
	if err := m.record(ctx, *a); err != nil {
		return err
	}
	if err := m.EntryRoutes.DNS(ctx, *a, true); err != nil {
		return err
	}
	a.State, a.ActionID = stateReady, 0
	if err := m.unavailableAlert(ctx, a.Name, false); err != nil {
		return err
	}
	return m.complete(ctx, *a, change, "cloud_entry.create", false)
}

func (m *Manager) deleteEntry(ctx context.Context, p Provider, a *store.CloudAsset, s *spec.FleetEntry, cleanup bool, edit revision.CloudEdit) error {
	if a.State == stateReady || a.State == stateSwitching || a.State == stateDraining {
		if a.State != stateDraining {
			if edit.RemovedServer == "" {
				if err := m.EntryRoutes.DNS(ctx, *a, false); err != nil {
					return err
				}
			} else if err := m.removeEntryForServer(ctx, p, a, s, edit); err != nil {
				return err
			}
			a.State, a.ExpiresAt = stateDraining, time.Now().Add(cmp.Or(m.entryDrain, time.Minute))
			if edit.Compromised {
				a.ExpiresAt = time.Now()
			}
			if err := m.record(ctx, *a); err != nil {
				return err
			}
		}
		if edit.Compromised && slices.Contains(configured(*a), edit.RemovedServer) {
			if err := m.clearTarget(ctx, a, edit.RemovedServer); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(a.ExpiresAt)):
		}
	}
	if cleanup && a.State != stateDraining {
		a.State = stateCleanup
		if err := m.record(ctx, *a); err != nil {
			return err
		}
	}
	if err := m.targetAlert(ctx, *a, false); err != nil {
		return err
	}
	entry, err := ownedEntry(ctx, p, a, s)
	if errors.Is(err, ErrMissing) {
		return m.clearRetiredTargets(ctx, a)
	}
	if err != nil {
		return err
	}
	action, err := p.DeleteEntry(ctx, entry.ID, s.GetFloatingIp())
	if err != nil && !errors.Is(err, ErrMissing) {
		return err
	}
	if err := p.Wait(ctx, action); err != nil {
		return err
	}
	return m.clearRetiredTargets(ctx, a)
}

func (m *Manager) clearRetiredTargets(ctx context.Context, a *store.CloudAsset) error {
	for _, server := range configured(*a) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The provider no longer routes here. Keep an offline agent's receipt to
		// clear on its next contact without extending billing for the entry.
		_ = m.clearTarget(ctx, a, server)
	}
	return nil
}

func (m *Manager) finishEntryReceipt(ctx context.Context, a store.CloudAsset) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error { return retireEntry(ctx, tx, a) })
}

func retireEntry(ctx context.Context, tx *store.Tx, a store.CloudAsset) error {
	if a.Configured == "" {
		return tx.DeleteCloudAsset(ctx, a.ResourceID)
	}
	// Hetzner may have recorded several target updates during the operation.
	current, err := tx.CloudAsset(ctx, a.ResourceID)
	if err != nil {
		return err
	}
	a.Version, a.State = current.Version, stateRetired
	return tx.ArchiveEntry(ctx, a)
}

func (m *Manager) deletedEntrySpec(ctx context.Context, resourceID string) (*spec.FleetEntry, error) {
	out := &spec.FleetEntry{}
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		row, err := tx.GetResourceByID(ctx, resourceID)
		if err != nil {
			return err
		}
		old, err := tx.GetRevision(ctx, row.ID, row.Revision-1)
		if err != nil {
			return err
		}
		return proto.Unmarshal(old.Spec, out)
	})
	return out, err
}

// Run reconciles active provider target sets as fleet health changes.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.reconcileEntries(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (m *Manager) reconcileEntries(ctx context.Context) {
	if m.EntryRoutes == nil {
		return
	}
	m.resolveUnavailable(ctx)
	var assets []store.CloudAsset
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		assets, err = tx.CloudAssets(ctx, string(cloud.EntryKind))
		return err
	}); err != nil {
		return
	}
	for i := range assets {
		a := &assets[i]
		if a.Provider == DigitalOcean {
			m.reconcileAddress(ctx, *a)
			continue
		}
		if !store.HistoricalEntry(a.State) {
			continue
		}
		clean, stop := context.WithTimeout(ctx, 10*time.Second)
		err := m.clearRetiredTargets(clean, a)
		if err == nil && a.Configured == "" {
			_ = m.forget(clean, a.ResourceID)
		}
		stop()
	}
	if !slices.ContainsFunc(assets, func(a store.CloudAsset) bool { return a.Provider == Hetzner && a.State == stateReady }) {
		return
	}
	_, provider, err := m.project(ctx, true)
	if err != nil {
		return
	}
	for i := range assets {
		a := &assets[i]
		if a.Provider == Hetzner && a.State == stateReady {
			m.reconcileEntry(ctx, provider, a.ResourceID)
		}
	}
}

type entryCheck struct {
	at      time.Time
	targets []Target
}

func (m *Manager) reconcileEntry(ctx context.Context, p Provider, resourceID string) {
	claim := make(chan struct{})
	if _, busy := m.entryOperations.LoadOrStore(resourceID, claim); busy {
		return
	}
	defer func() { m.entryOperations.Delete(resourceID); close(claim) }()
	a, err := m.asset(ctx, resourceID)
	if err != nil || a.State != stateReady {
		return
	}
	s, err := m.entrySpec(ctx, resourceID)
	if err == nil {
		probe, cancel := context.WithTimeout(ctx, 15*time.Second)
		err = m.recoverCompromisedTargets(probe, p, &a, s)
		if err == nil && a.State == stateReady {
			err = m.syncTargets(probe, p, &a, s, false)
		}
		cancel()
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil && m.Logger != nil {
		m.Logger.WarnContext(ctx, "could not sync Hetzner targets", "domain", a.Name, "error", err)
	}
}

func (m *Manager) targetAlert(ctx context.Context, a store.CloudAsset, firing bool) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		current, err := tx.OpenAlertFor(ctx, store.CloudEntryTargetsAlert, a.ResourceID)
		if err == nil {
			if firing {
				return nil
			}
			return tx.ResolveAlert(ctx, current.ID, time.Now(), "", true)
		}
		if !errors.Is(err, store.ErrNotFound) || !firing {
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}

		return tx.OpenAlert(ctx, store.Alert{
			ID: id.New(id.Alert), RuleID: store.CloudEntryTargetsAlert, RuleName: "Hetzner entry health", Thing: a.ResourceID,
			Severity: int32(spec.AlertRule_SEVERITY_WARNING), SubjectID: a.ResourceID, SubjectName: a.Name,
			Title:  "The Hetzner entry has no healthy pool targets",
			Detail: "Dockwell is keeping the current targets. Restore an ingress server or uncordon one that serves the domain.",
			Path:   "/domains", Facts: `{"variant":"cloud_entry_targets"}`, OpenedAt: time.Now(),
		})
	})
}

func (m *Manager) entrySpec(ctx context.Context, resourceID string) (*spec.FleetEntry, error) {
	out := &spec.FleetEntry{}
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		row, err := tx.GetResourceByID(ctx, resourceID)
		if err != nil || row.Spec == nil {
			if err != nil {
				return err
			}
			return store.ErrNotFound
		}
		return proto.Unmarshal(row.Spec, out)
	})
	return out, err
}

// TrafficEntry reports an active entry, without provider credentials.
func (m *Manager) TrafficEntry(ctx context.Context, domain string) (*api.CloudTrafficEntry, error) {
	row, a, err := m.namedAsset(ctx, cloud.EntryKind, domain)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil || store.HistoricalEntry(a.State) {
		return nil, err
	}
	if a.Provider == DigitalOcean {
		return m.addressTraffic(ctx, row, a)
	}
	if a.State == stateCreating {
		return &api.CloudTrafficEntry{Provider: Hetzner, Name: a.Marker, Location: a.Location}, nil
	}
	if a.State != stateReady && a.State != stateSwitching {
		return &api.CloudTrafficEntry{Provider: Hetzner, Name: a.Marker, Location: a.Location, RemovalPending: true, CleanupNeeded: a.State == stateCleanup}, nil
	}
	s := &spec.FleetEntry{}
	if row.Spec == nil {
		// Removal commits its revision before its DNS step. The old entry
		// can still carry traffic until that step completes.
		s, err = m.deletedEntrySpec(ctx, a.ResourceID)
	} else {
		err = proto.Unmarshal(row.Spec, s)
	}
	if err != nil {
		return nil, err
	}
	addresses := []string{a.IPv4}
	if a.IPv6 != "" {
		addresses = append(addresses, a.IPv6)
	}
	return &api.CloudTrafficEntry{
		Provider: Hetzner, Name: a.Marker, Location: a.Location,
		Pool: s.GetPool(), FloatingIp: s.GetFloatingIp(), Addresses: addresses,
		RemovalPending: row.Spec == nil,
	}, nil
}

// EligibleTargets are the servers a domain's Hetzner entry may send to now, as its
// pool and the fleet say (ADR 0125), and the pool, for the fleet guard (ADR
// 0147): it proves an entry's family only by a target among these that a change
// leaves in the pool. ok is false where the domain has no entry.
func (m *Manager) EligibleTargets(ctx context.Context, domain string) (servers []string, pool string, ok bool, err error) {
	row, a, err := m.namedAsset(ctx, cloud.EntryKind, domain)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", true, err
	}
	if a.Provider == DigitalOcean {
		e, ok, err := m.AddressEntry(ctx, domain)
		return e.Eligible, e.Pool, ok, err
	}
	if store.HistoricalEntry(a.State) {
		return nil, "", false, nil
	}
	s := &spec.FleetEntry{}
	if row.Spec != nil {
		err = proto.Unmarshal(row.Spec, s)
	} else {
		s, err = m.deletedEntrySpec(ctx, a.ResourceID)
	}
	if err != nil {
		return nil, "", true, err
	}
	if m.EntryRoutes == nil {
		return nil, s.GetPool(), true, errors.New("the Hetzner entry's targets can't be read here")
	}
	targets, err := m.EntryRoutes.Targets(ctx, a.Name, s.GetPool(), s.GetLocation(), s.GetFloatingIp())
	if err != nil {
		return nil, s.GetPool(), true, err
	}
	for _, t := range targets {
		servers = append(servers, t.ServerID)
	}
	return servers, s.GetPool(), true, nil
}
