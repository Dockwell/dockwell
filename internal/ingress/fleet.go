// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress/fleetaddr"
	"github.com/dockwell/dockwell/internal/resource"
)

// Fleet is what the control plane last gave this server of its fleet routes: each
// one's replicas on other servers, which this server's proxy balances across beside
// its own (ADR 0120). The agent keeps it on disk, so traffic keeps its upstreams
// with the control plane away, and through a restart of the agent.
type Fleet struct {
	Generation uint64 `json:"generation"`
	// Region is this server's region label, empty for none.
	Region  string             `json:"region,omitempty"`
	Routes  []FleetRoute       `json:"routes,omitempty"`
	Targets []fleetaddr.Target `json:"targets,omitempty"`
}

// FleetRoute is one fleet route's replicas off this server.
type FleetRoute struct {
	Environment string          `json:"environment"`
	Name        string          `json:"name"`
	Service     string          `json:"service,omitempty"`
	Port        uint32          `json:"port,omitempty"`
	Upstreams   []FleetUpstream `json:"upstreams,omitempty"`
	Sticky      bool            `json:"sticky,omitempty"`
	// LocalDraining is set while this server's own replicas are being drained.
	LocalDraining      bool     `json:"local_draining,omitempty"`
	Candidates         []string `json:"candidates,omitempty"`
	LocalAddress       string   `json:"local_address,omitempty"`
	AddressOnlyRetired bool     `json:"address_only_retired,omitempty"`
	LocalLegacyRetired bool     `json:"-"`
}

// ID is the route's ID in the proxy.
func (r FleetRoute) ID() string {
	return RouteID(resource.Ref{Kind: "route", Scope: r.Environment, Name: r.Name})
}

// FleetUpstream is one replica on another server.
type FleetUpstream struct {
	Server       string `json:"server"`
	Address      string `json:"address"`
	Region       string `json:"region,omitempty"`
	Draining     bool   `json:"draining,omitempty"`
	Container    string `json:"container,omitempty"`
	FleetAddress string `json:"fleet_address,omitempty"`
}

// FleetStatus is one replica as this server's proxy sees it.
type FleetStatus struct {
	Environment, Name, Address string
	// Server is the replica's server, empty for one on this server.
	Server               string
	FleetAddress         string
	FleetAddressReady    bool
	FleetAddressSelected bool
	Healthy              bool
	InFlight             int
	Sampled              uint64
	Draining             bool
	SameRegion           bool
}

// The fleet's timings (ADR 0120).
const (
	// FleetProbeEvery is how often each replica a fleet route may send to is
	// probed, its own and those on other servers.
	FleetProbeEvery = 2 * time.Second
	// fleetProbeTimeout bounds one probe.
	fleetProbeTimeout = time.Second
	// ShareWindow is how far back a replica's share of requests goes.
	ShareWindow = 5 * time.Minute
	// maxFleetUpstreams bounds what one route may be given, past any fleet this
	// slice is for.
	maxFleetUpstreams = 250
)

const (
	fleetFile           = "fleet.json"
	fleetCutoverPending = "fleet-cutover-pending"
)

// fleetBoard is what the manager keeps of the fleet: the list, and what probing and
// sampling found of each address.
type fleetBoard struct {
	mu     sync.Mutex
	kernel sync.Mutex
	loaded bool
	fleet  Fleet
	// probed is whether each address answered its last probe; an address not
	// probed yet isn't there.
	probed map[string]bool
	// samples are each address's requests in flight, a sample every probe.
	samples map[string][]fleetSample
	// inFlight is each address's latest sample.
	inFlight map[string]int
	// ejected are addresses the proxy saw fail, and until when they're passed over,
	// with how long the last ejection was, which doubles while they go on failing.
	ejected map[string]ejection
	// passed are the addresses passed over as of the last look, and fails what the
	// proxy last counted of each as failing.
	passed map[string]bool
	fails  map[string]int
	// dialing is what each fleet route dials, by its ID, as last applied, and of
	// that, own its own replicas and listed those on other servers.
	dialing map[string][]string
	own     map[string][]string
	listed  map[string][]string
	// passiveOff are the fleet routes whose passive check is off, as every replica
	// they dial failed the agent's probes, and passing when each address's probes
	// began to pass in a row (N14).
	passiveOff map[string]bool
	passing    map[string]time.Time
	// kick asks RunFleet to look at the lists now, as the mesh rules loaded.
	kick chan struct{}
	// drained are a fleet route's own replicas on this server taken out of what it
	// dials while they drain, by the route's ID, so their requests are still
	// counted until they end (ADR 0120).
	drained map[string][]string
	// status is what FleetStatus last said, for a second, as several ask at once.
	status   []FleetStatus
	statusAt time.Time
	running  bool
}

// ejection is one address passed over for failing.
type ejection struct {
	until time.Time
	last  time.Duration
}

// How long a replica the proxy saw fail is passed over: 5 s at first, doubling while
// it fails again within twice that, up to a minute (ADR 0120).
const (
	ejectFirst = 5 * time.Second
	ejectMost  = time.Minute
)

type fleetSample struct {
	at time.Time
	n  int
}

// checkFleet refuses what no fleet route may dial: an address that isn't an IPv4
// private one with a port, as only the private network's are.
func checkFleet(f Fleet, accept func(netip.AddrPort) bool) error {
	for i := range f.Routes {
		r := &f.Routes[i]
		if r.Environment == "" || r.Name == "" {
			return errors.New("a fleet route came without its environment or name")
		}
		if len(r.Upstreams) > maxFleetUpstreams {
			return fmt.Errorf("the fleet route %s came with %d replicas, past the %d one route may have", r.Name, len(r.Upstreams), maxFleetUpstreams)
		}
		for _, u := range r.Upstreams {
			for _, dial := range []string{u.Address, u.FleetAddress} {
				if dial == "" {
					continue
				}
				ap, err := netip.ParseAddrPort(dial)
				if err == nil && accept != nil && accept(ap) {
					continue
				}
				if err != nil || !ap.Addr().Is4() || !ap.Addr().IsPrivate() || ap.Port() == 0 {
					return fmt.Errorf("the fleet route %s came with %q, which isn't a private IPv4 address and port, as a replica on the private network has", r.Name, dial)
				}
			}
		}
		for _, dial := range append(slices.Clone(r.Candidates), r.LocalAddress) {
			if dial == "" {
				continue
			}
			ap, err := netip.ParseAddrPort(dial)
			if err == nil && accept != nil && accept(ap) {
				continue
			}
			if err != nil || !ap.Addr().Is4() || !ap.Addr().IsPrivate() || ap.Port() == 0 {
				return errors.New("a fleet route came with an invalid candidate address")
			}
		}
	}
	return nil
}

// PutFleet keeps what the control plane gave this server of its fleet routes, in
// place of what it had, on disk first, then has the proxy balance each across its
// replicas as they are now (ADR 0120).
func (m *Manager) PutFleet(ctx context.Context, f Fleet) error {
	if err := checkFleet(f, m.AcceptFleet); err != nil {
		return err
	}
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return fmt.Errorf("can't create %s: %w", m.Dir, err)
	}
	if err := writeDurably(filepath.Join(m.Dir, fleetFile), b); err != nil {
		return fmt.Errorf("can't keep this server's fleet routes on its disk: %w. Check that %s is writable", err, m.Dir)
	}
	m.fleet.mu.Lock()
	m.fleet.loaded, m.fleet.fleet, m.fleet.status = true, f, nil
	m.fleet.mu.Unlock()
	// RunFleet waits for routes on a server that had none. It looks once these are
	// probed and applied, so it doesn't apply them a second time against no probes,
	// and still looks when the apply fails.
	defer m.KickFleet()
	if err := m.syncFleetTargets(ctx); err != nil {
		return err
	}
	if m.PathsInspected != nil && !m.PathsInspected() {
		return errors.New("the private network is restoring its policy. Fleet serving files are kept until that finishes")
	}
	// A replica on another server isn't sent to before it's been seen to answer: what
	// it hasn't probed yet, it probes now.
	m.probeNew(ctx, f)
	return m.applyFleet(ctx)
}

// Read the latest targets after taking the lock so a periodic check cannot
// reapply an older target set after the agent has acknowledged a drain.
func (m *Manager) syncFleetTargets(ctx context.Context) error {
	if m.FleetKernel == nil {
		return nil
	}
	m.fleet.kernel.Lock()
	defer m.fleet.kernel.Unlock()
	f, err := m.fleetState()
	if err != nil {
		return err
	}
	targets := slices.Clone(f.Targets)
	legacy := make(map[string]string)
	for i := range f.Routes {
		route := &f.Routes[i]
		if ap, err := netip.ParseAddrPort(route.LocalAddress); err == nil && !route.AddressOnlyRetired {
			legacy[route.ID()] = ap.Addr().String()
		}
	}
	if len(legacy) > 0 && len(targets) > 0 {
		live, err := m.Proxy.Routes(ctx)
		if err != nil {
			return err
		}
		for i := range live {
			r := &live[i]
			address := legacy[r.ID]
			if address == "" || r.Edited || r.Balance == nil {
				continue
			}
			for n := range targets {
				if targets[n].Address == address {
					targets[n].LocalLegacyDials = slices.Concat(targets[n].LocalLegacyDials, r.Upstreams, r.FleetCandidates)
				}
			}
		}
	}
	return m.FleetKernel.Sync(ctx, targets)
}

// probeNew probes, side by side, each replica on another server the list names that
// hasn't been probed yet.
func (m *Manager) probeNew(ctx context.Context, f Fleet) {
	if m.PathsInspected != nil && !m.PathsInspected() {
		return
	}
	var fresh []string
	m.fleet.mu.Lock()
	add := func(a string) {
		if _, known := m.fleet.probed[a]; a != "" && !known && !slices.Contains(fresh, a) {
			fresh = append(fresh, a)
		}
	}
	for i := range f.Routes {
		r := &f.Routes[i]
		if !r.LocalDraining && m.localFleetReserved(r.LocalAddress) {
			add(r.LocalAddress)
		}
		for _, u := range r.Upstreams {
			if !u.Draining {
				add(u.Address)
				add(u.FleetAddress)
			}
		}
	}
	m.fleet.mu.Unlock()
	if len(fresh) == 0 {
		return
	}
	results := make([]bool, len(fresh))
	var wg sync.WaitGroup
	for i, a := range fresh {
		wg.Go(func() { results[i] = m.probe(ctx, a) })
	}
	wg.Wait()
	m.fleet.mu.Lock()
	defer m.fleet.mu.Unlock()
	if m.fleet.probed == nil {
		m.fleet.probed = map[string]bool{}
	}
	for i, a := range fresh {
		m.fleet.probed[a] = results[i]
	}
}

// loadFleet returns the last readable fleet policy for status and probes.
func (m *Manager) loadFleet() Fleet {
	f, _ := m.fleetState()
	return f
}

// fleetState distinguishes an absent policy from one that could not be read.
func (m *Manager) fleetState() (Fleet, error) {
	m.fleet.mu.Lock()
	defer m.fleet.mu.Unlock()
	if m.fleet.loaded {
		return m.fleet.fleet, nil
	}
	f := &Fleet{}
	path := filepath.Join(m.Dir, fleetFile)
	b, err := os.ReadFile(path) //nolint:gosec // the fleet policy is in the agent data directory
	if err == nil {
		err = json.Unmarshal(b, &f)
		if err == nil && f == nil {
			err = errors.New("the policy is empty")
		}
		if err == nil {
			err = checkFleet(*f, m.AcceptFleet)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return m.fleet.fleet, fmt.Errorf("could not read fleet policy %s: %w. Restore the file or resend the policy", path, err)
	}
	m.fleet.loaded, m.fleet.fleet = true, *f
	return *f, nil
}

// fleetRoute is the fleet's entry for a route, by its ID in the proxy.
func (m *Manager) fleetRoute(id string) (FleetRoute, string, bool) {
	f := m.loadFleet()
	for i := range f.Routes {
		r := &f.Routes[i]
		if r.ID() == id {
			return *r, f.Region, true
		}
	}
	return FleetRoute{}, f.Region, false
}

// health is whether an address answered its last probe, and isn't passed over for
// failing; known is false before the first probe.
func (m *Manager) health(address string) (healthy, known bool) {
	m.fleet.mu.Lock()
	defer m.fleet.mu.Unlock()
	healthy, known = m.fleet.probed[address]
	if e, out := m.fleet.ejected[address]; out && m.now().Before(e.until) {
		healthy = false
	}
	return healthy, known
}

// Remote picks which of a fleet route's replicas on other servers its proxy sends
// to: none that's draining, nor one not seen to answer yet; those in its own region
// that answer, while it has any there or a replica of its own that answers; else
// any that answer, in any region; else every one not draining, for the proxy to
// try, as passing over every replica would leave it nothing. It's pure, for the
// tests.
func Remote(r FleetRoute, region string, local []string, health func(string) (healthy, known bool)) []string {
	up := func(a string) bool {
		ok, _ := health(a)
		return ok
	}
	same := func(u FleetUpstream) bool { return region == "" || u.Region == "" || u.Region == region }
	localUp := !r.LocalDraining && slices.ContainsFunc(local, up)
	var near, far, all []string
	for _, u := range r.Upstreams {
		if u.Draining {
			continue
		}
		addr := u.Address
		if addr == "" || u.FleetAddress != "" && up(u.FleetAddress) {
			addr = u.FleetAddress
		}
		if addr == "" {
			continue
		}
		if u.Address != "" || len(r.Candidates) == 0 || up(addr) {
			all = append(all, addr)
		}
		switch {
		case !up(addr):
		case same(u):
			near = append(near, addr)
		default:
			far = append(far, addr)
		}
	}
	switch {
	case len(near) > 0 || localUp:
		return near
	case len(far) > 0:
		return far
	case len(local) > 0:
		// Its own replicas are sent to whatever their probes say, so the route has
		// something; the others would add nothing that answers.
		return nil
	}
	return all
}

// keptLocal is what a fleet route dials of its own replicas, but those passed over
// for failing, unless that's every one it has anywhere that answers.
func (m *Manager) keptLocal(local, remote []string) []string {
	var kept []string
	for _, a := range local {
		if ok, known := m.health(a); ok || !known {
			kept = append(kept, a)
		}
	}
	if len(kept) == 0 && len(remote) == 0 {
		return local
	}
	return kept
}

// localDials are what a fleet route reaches of its service on this server: what the
// proxy dials of it now, by the table, or where none is, the instances its running
// containers have, given addresses. Nothing while they're drained.
func (m *Manager) localDials(ctx context.Context, r FleetRoute, have []string) ([]string, error) {
	if r.LocalDraining || r.Service == "" {
		return nil, nil
	}
	if m.localFleetReserved(r.LocalAddress) {
		if healthy, _ := m.health(r.LocalAddress); healthy {
			return []string{r.LocalAddress}, nil
		}
	}
	if r.AddressOnlyRetired || r.LocalLegacyRetired {
		return nil, nil
	}
	if len(r.Candidates) > 0 {
		// A direct-capable legacy route may keep only its already-serving
		// local addresses. A fresh Docker IP is never a handoff candidate.
		var local []string
		for _, dial := range have {
			kept, err := m.isLocalLegacy(ctx, r, dial)
			if err != nil {
				return nil, err
			}
			if kept {
				local = append(local, dial)
			}
		}
		return local, nil
	}
	s := Service{Project: docker.Project(r.Environment), Name: r.Service}
	running, err := m.runsHere(ctx, s)
	if err != nil || !running {
		return nil, err
	}
	var local []string
	for _, up := range have {
		if i, known := m.instanceOf(up); known && i.service() == s {
			local = append(local, up)
		}
	}
	if len(local) > 0 {
		return local, nil
	}
	if err := m.ensureNetwork(ctx); err != nil {
		return nil, err
	}
	instances, err := m.reserveAll(ctx, s)
	if err != nil {
		return nil, err
	}
	return m.dialsOf(instances, r.Port), nil
}

// isLocalLegacy checks that a staged address still belongs to its service.
func (m *Manager) isLocalLegacy(ctx context.Context, r FleetRoute, dial string) (bool, error) {
	i, known := m.instanceOf(dial)
	if m.Client == nil || !known || i.Project != docker.Project(r.Environment) || i.Service != r.Service {
		return false, nil
	}
	ap, _ := netip.ParseAddrPort(dial)
	if !ap.IsValid() || uint32(ap.Port()) != r.Port {
		return false, nil
	}
	c, err := m.Client.ContainerOf(ctx, i.Project, i.Service, i.Number)
	switch {
	case docker.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	case c.ID == "" || c.State.Status == "" || c.State.Running && c.NetworkSettings.Networks == nil:
		return false, errors.New("the Docker engine returned incomplete state for a legacy fleet replica")
	}
	endpoint := c.NetworkSettings.Networks[docker.IngressNetwork]
	return c.State.Running && endpoint != nil && endpoint.IPAddress == ap.Addr().String(), nil
}

// runsHere says whether a container of the service runs on this server.
func (m *Manager) runsHere(ctx context.Context, s Service) (bool, error) {
	if m.Client == nil {
		return false, nil
	}
	list, err := m.Client.ListContainers(ctx, map[string][]string{
		"label": {docker.LabelProject + "=" + s.Project, docker.LabelService + "=" + s.Name},
	})
	if err != nil {
		return false, err
	}
	for i := range list {
		if list[i].Labels[docker.LabelOneoff] != "True" && list[i].State == "running" {
			return true, nil
		}
	}
	return false, nil
}

// applyFleet has each fleet route the proxy serves send to its replicas as they are
// now: its own on this server, and those Remote picks of the others. What changes is
// what they dial alone, in one reload, and nothing when nothing does.
func (m *Manager) applyFleet(ctx context.Context) error {
	if err := m.mu.lock(ctx); err != nil {
		return err
	}
	defer m.mu.unlock()
	return m.applyFleetLocked(ctx)
}

// fleetCutoverReady checks every legacy route on this ingress. Existing
// legacy candidates stay on the old config until its whole handoff can load.
func (m *Manager) fleetCutoverReady(routes []Route, f Fleet) bool {
	for i := range routes {
		live := &routes[i]
		if live.Balance == nil || live.Edited || live.Redirect != nil {
			continue
		}
		i := slices.IndexFunc(f.Routes, func(r FleetRoute) bool { return r.ID() == live.ID })
		if i < 0 {
			continue
		}
		r := f.Routes[i]
		if r.AddressOnlyRetired {
			continue
		}
		if !m.handoffReady(r, live) {
			return false
		}
	}
	return true
}

func (m *Manager) handoffReady(r FleetRoute, live *Route) bool {
	isDirect := func(dial string) bool { return slices.Contains(r.Candidates, dial) }
	legacy := slices.DeleteFunc(slices.Concat(live.Upstreams, live.Remote, live.FleetCandidates), isDirect)
	if len(legacy) == 0 {
		return true
	}
	for _, dial := range legacy {
		at := slices.IndexFunc(r.Upstreams, func(up FleetUpstream) bool { return up.Address == dial })
		if at >= 0 {
			upstream := r.Upstreams[at]
			ready, _ := m.health(upstream.FleetAddress)
			if upstream.FleetAddress == "" || !ready {
				return false
			}
		} else if i, local := m.instanceOf(dial); local && i.Project == docker.Project(r.Environment) && i.Service == r.Service {
			ready, _ := m.health(r.LocalAddress)
			if !m.localFleetReserved(r.LocalAddress) || !ready {
				return false
			}
		}
		// A missing pair already lost eligibility and cannot hold a stale dial.
	}
	return len(r.Candidates) > 0
}

func (m *Manager) applyFleetLocked(ctx context.Context) error {
	if err := m.table.load(m.Dir); err != nil {
		return err
	}
	routes, err := m.Proxy.Routes(ctx)
	if err != nil {
		return err
	}
	if m.PathsInspected != nil && !m.PathsInspected() {
		return nil
	}
	f, err := m.fleetState()
	if err != nil {
		return err
	}
	if !m.RemotesClosed() {
		m.probeNew(ctx, f)
	}
	cutover := m.fleetCutoverReady(routes, f)
	var removedLegacy bool
	var changed []Route
	var retiring []string
	applied := map[string]bool{}
	for k := range routes {
		r := routes[k]
		if r.Balance == nil || r.Edited || r.Redirect != nil {
			continue
		}
		applied[r.ID] = true
		fr, region, ok := m.fleetRoute(r.ID)
		if owner := m.table.Fleet[r.ID]; owner != "" && fr.Service != "" && owner != fleetOwner(fr.Service, fr.Port) {
			ok = false
		}
		if !ok {
			fr = FleetRoute{}
		}
		// A proxy reads a route's replicas on other servers back among what it dials;
		// one that keeps them apart says them in Remote. Of a fleet route, what isn't
		// this server's own is another's, given now or before.
		var have, haveRemote []string
		for _, up := range r.Upstreams {
			if up == fr.LocalAddress || m.knownLocal(up) {
				have = append(have, up)
			} else {
				haveRemote = append(haveRemote, up)
			}
		}
		for _, up := range r.Remote {
			if !slices.Contains(haveRemote, up) {
				haveRemote = append(haveRemote, up)
			}
		}
		local := have
		if ok {
			if !cutover && r.Balance.HealthURI == "" && !fr.AddressOnlyRetired &&
				slices.ContainsFunc(slices.Concat(have, haveRemote), func(dial string) bool { return !slices.Contains(fr.Candidates, dial) }) {
				fr.Candidates, fr.LocalAddress = nil, ""
				fr.Upstreams = slices.Clone(fr.Upstreams)
				for i := range fr.Upstreams {
					fr.Upstreams[i].FleetAddress = ""
				}
			}
			pending, err := m.retireSelectedLegacy(&fr, cutover)
			if err != nil {
				return err
			}
			retiring = append(retiring, pending...)
			if local, err = m.localDials(ctx, fr, have); err != nil {
				return err
			}
		}
		// Its own replicas that drain are still counted, until what's on its way to
		// them ends (ADR 0120).
		m.fleet.mu.Lock()
		switch {
		case fr.LocalDraining && len(have) > 0:
			if m.fleet.drained == nil {
				m.fleet.drained = map[string][]string{}
			}
			m.fleet.drained[r.ID] = slices.Clone(have)
		case !fr.LocalDraining:
			delete(m.fleet.drained, r.ID)
		}
		m.fleet.status = nil
		m.fleet.mu.Unlock()
		remote := m.remote(fr, region, local)
		local = m.keptLocal(local, remote)
		candidates := m.fleetCandidates(fr)
		if len(candidates) > 0 && !fr.AddressOnlyRetired {
			// Pin only the exact legacy endpoints still in handoff. Once they
			// leave, no later probe or Docker incarnation can re-add them.
			previous := r.FleetCandidates
			if r.Balance.HealthURI == "" {
				previous = slices.Concat(have, haveRemote)
			}
			for _, dial := range previous {
				remoteLegacy := slices.ContainsFunc(fr.Upstreams, func(up FleetUpstream) bool { return up.Address == dial })
				localLegacy := false
				if !remoteLegacy && !fr.LocalLegacyRetired && dial != fr.LocalAddress {
					localLegacy, err = m.isLocalLegacy(ctx, fr, dial)
					if err != nil {
						return err
					}
				}
				if localLegacy || remoteLegacy {
					candidates = append(candidates, dial)
				}
			}
		}
		if len(candidates) > 0 {
			slices.Sort(candidates)
			candidates = slices.Compact(candidates)
			allowed := func(dial string) bool { return !slices.Contains(candidates, dial) }
			local, remote = slices.DeleteFunc(local, allowed), slices.DeleteFunc(remote, allowed)
		}
		m.fleet.mu.Lock()
		if m.fleet.dialing == nil {
			m.fleet.dialing = map[string][]string{}
		}
		m.fleet.dialing[r.ID] = append(slices.Clone(local), remote...)
		if m.fleet.own == nil {
			m.fleet.own, m.fleet.listed = map[string][]string{}, map[string][]string{}
		}
		m.fleet.own[r.ID], m.fleet.listed[r.ID] = slices.Clone(local), slices.Clone(remote)
		noPassive := m.fleet.passiveOff[r.ID]
		m.fleet.mu.Unlock()

		if slices.Equal(local, have) && slices.Equal(remote, haveRemote) && slices.Equal(candidates, r.FleetCandidates) &&
			(r.Balance.HealthURI != "" || r.Balance.NoPassive == noPassive) {
			continue
		}
		removedLegacy = removedLegacy || len(candidates) > 0 &&
			slices.ContainsFunc(slices.Concat(have, haveRemote, r.FleetCandidates), func(dial string) bool {
				return dial != "" && !slices.Contains(candidates, dial)
			})
		r.Upstreams, r.Remote, r.FleetCandidates = local, remote, candidates
		r.Balance = &Balance{Sticky: r.Balance.Sticky, NoPassive: noPassive}
		changed = append(changed, r)
	}
	// What the proxy passes over, as a route edited by hand, or doesn't have, keeps
	// nothing of what it dialed, so no look reads it as stale for good (N23).
	m.fleet.mu.Lock()
	for id := range m.fleet.dialing {
		if !applied[id] {
			delete(m.fleet.dialing, id)
			delete(m.fleet.own, id)
			delete(m.fleet.listed, id)
		}
	}
	m.fleet.mu.Unlock()
	pending := filepath.Join(m.Dir, fleetCutoverPending)
	if removedLegacy {
		if err := writeDurably(pending, nil); err != nil {
			return err
		}
	}
	if len(changed) > 0 {
		if err := m.Proxy.PutRoutes(ctx, changed); err != nil {
			return err
		}
	}
	_, pendingErr := os.Stat(pending)
	if pendingErr != nil && !errors.Is(pendingErr, os.ErrNotExist) {
		return pendingErr
	}
	if len(retiring) > 0 || pendingErr == nil {
		if proxy, ok := m.Proxy.(interface{ CheckpointFleetConfig(context.Context) error }); ok {
			if err := proxy.CheckpointFleetConfig(ctx); err != nil {
				return err
			}
		}
		for _, path := range retiring {
			if err := writeDurably(path, nil); err != nil {
				return err
			}
		}
		if pendingErr == nil {
			if err := os.Remove(pending); err != nil {
				return err
			}
		}
	}
	return nil
}

// splitRemote moves what a fleet route dials of its replicas on other servers from
// Upstreams, as a proxy reads them back, to Remote.
func (m *Manager) splitRemote(r *Route) {
	if r.Balance == nil {
		return
	}
	_ = m.table.load(m.Dir) // what doesn't load reads as nothing known, below
	var local, remote []string
	for _, up := range r.Upstreams {
		if m.knownLocal(up) {
			local = append(local, up)
		} else {
			remote = append(remote, up)
		}
	}
	r.Upstreams, r.Remote = local, append(remote, r.Remote...)
}

// RunFleet probes every replica the fleet routes may send to, every
// FleetProbeEvery, samples what's in flight to each, passes over one the proxy saw
// fail, and has the proxy follow when which to send to changes, until ctx is done.
// It needs nothing of the control plane, and reads nothing of the proxy while this
// server has no fleet route.
func (m *Manager) RunFleet(ctx context.Context) {
	m.fleet.mu.Lock()
	if m.fleet.running {
		m.fleet.mu.Unlock()
		return
	}
	m.fleet.running = true
	m.fleet.mu.Unlock()
	defer func() {
		m.fleet.mu.Lock()
		m.fleet.running = false
		m.fleet.mu.Unlock()
	}()
	if err := m.restoreCloudEntries(ctx); err != nil && ctx.Err() == nil {
		m.logger().WarnContext(ctx, "could not restore the fleet entry configuration", slog.String("error", err.Error()))
	}
	tick := time.NewTicker(FleetProbeEvery)
	defer tick.Stop()
	// The proxy passes over a failing replica for a second, and counts it as failing
	// that long, so its counts are read more often than the probes go.
	fails := time.NewTicker(failsEvery)
	defer fails.Stop()
	probe := true
	kernelReady := m.FleetKernel == nil
	var closed *bool
	var stopEvents context.CancelFunc
	defer func() {
		if stopEvents != nil {
			stopEvents()
		}
	}()
	kick := m.fleetKick()
	for {
		// A server with no fleet route, which is every server outside a fleet,
		// keeps no timer for them: it waits for PutFleet to give it one (#996).
		f, err := m.fleetState()
		if err != nil {
			m.logger().WarnContext(ctx, "could not restore fleet ingress", slog.String("error", err.Error()))
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			case <-kick:
			}
			probe = true
			continue
		}
		if len(f.Targets) > 0 && stopEvents == nil && m.Client != nil && m.FleetKernel != nil {
			stopEvents = m.watchFleetContainers(ctx)
		} else if len(f.Targets) == 0 && stopEvents != nil {
			stopEvents()
			stopEvents = nil
		}
		if len(f.Routes)+len(f.Targets) == 0 && !m.FleetKernel.Retained() {
			err := m.syncFleetTargets(ctx)
			if err != nil || m.FleetKernel.Retained() {
				if err != nil && ctx.Err() == nil {
					m.logger().WarnContext(ctx, "could not finish withdrawing fleet addresses", slog.String("error", err.Error()))
				}
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				case <-kick:
				}
				probe = true
				continue
			}
			tick.Stop()
			fails.Stop()
			select {
			case <-ctx.Done():
				return
			case <-kick:
			}
			tick.Reset(FleetProbeEvery)
			fails.Reset(failsEvery)
			probe = false
			continue
		}
		if probe {
			err := m.syncFleetTargets(ctx)
			kernelReady = err == nil
			if err != nil && ctx.Err() == nil {
				m.logger().WarnContext(ctx, "could not reconcile fleet replica addresses", slog.String("error", err.Error()))
			}
		}
		changed := len(f.Routes) > 0 && m.ejectFailing(ctx)
		if probe && len(f.Routes) > 0 && (m.PathsInspected == nil || m.PathsInspected()) {
			changed = m.probeFleet(ctx) || changed || m.FleetKernel != nil
		}
		if slices.ContainsFunc(f.Routes, func(r FleetRoute) bool { return len(r.Candidates) == 0 }) {
			changed = m.decidePassive() || changed
		}
		// What a route lists of the others, against what it would now: a list put
		// while the mesh rules loaded, or anything else, is mended here (N17).
		changed = m.listsStale(f) || changed
		// The paths opening or closing to the proxy changes what it lists.
		if now := m.RemotesClosed(); closed == nil || *closed != now {
			changed, closed = changed || closed != nil, &now
			remote := slices.ContainsFunc(f.Routes, func(r FleetRoute) bool { return len(r.Upstreams) > 0 })
			if now && remote {
				m.logger().Warn("the proxy lists no fleet replicas on other servers, as the private network doesn't let it through to them yet; it lists them once the mesh rules name its cgroup")
			}
		}
		if changed && kernelReady {
			if err := m.applyFleet(ctx); err != nil && ctx.Err() == nil {
				m.logger().Warn("can't have the proxy follow its fleet routes' replicas; it tries again at the next probe", slog.String("error", err.Error()))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			probe = true
		case <-fails.C:
			probe = false
		case <-kick:
			probe = len(f.Targets) > 0
		}
	}
}

func (m *Manager) watchFleetContainers(ctx context.Context) context.CancelFunc {
	ctx, stop := context.WithCancel(ctx)
	go m.runFleetContainerWatch(ctx)
	return stop
}

func (m *Manager) runFleetContainerWatch(ctx context.Context) {
	for ctx.Err() == nil {
		_ = m.Client.InventoryEvents(ctx, m.KickFleet, func(e docker.Event) {
			if e.Type == "container" {
				switch e.Action {
				case "start", "die", "stop", "destroy":
					m.KickFleet()
				}
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-time.After(FleetProbeEvery):
		}
	}
}

// fleetKick is the channel KickFleet signals.
func (m *Manager) fleetKick() chan struct{} {
	m.fleet.mu.Lock()
	defer m.fleet.mu.Unlock()
	if m.fleet.kick == nil {
		m.fleet.kick = make(chan struct{}, 1)
	}
	return m.fleet.kick
}

// KickFleet has the fleet's lists looked at now, as the private network's rules
// loaded and what the proxy may reach could have changed. It doesn't block.
func (m *Manager) KickFleet() {
	select {
	case m.fleetKick() <- struct{}{}:
	default:
	}
}

// listsStale says whether a fleet route lists other servers' replicas other than
// what it would list now.
func (m *Manager) listsStale(f Fleet) bool {
	for i := range f.Routes {
		fr := &f.Routes[i]
		id := fr.ID()
		m.fleet.mu.Lock()
		own, listed, applied := m.fleet.own[id], m.fleet.listed[id], m.fleet.own != nil
		_, known := m.fleet.dialing[id]
		m.fleet.mu.Unlock()
		if !applied || !known {
			continue
		}
		if !slices.Equal(m.remote(*fr, f.Region, own), listed) {
			return true
		}
	}
	return false
}

// passiveBack is how long one of a route's replicas has to pass the agent's probes
// in a row before the route's passive check, off while every one failed them, is
// on again (N14).
const passiveBack = 10 * time.Second

// decidePassive turns a route's passive check off once every replica it dials
// fails the agent's probes, and on again once one has passed them for passiveBack,
// and says whether that changed. It reads the agent's own probes alone: with the
// check off, the proxy counts no failure, so its counts would turn it on again at
// once.
func (m *Manager) decidePassive() bool {
	now := m.now()
	m.fleet.mu.Lock()
	defer m.fleet.mu.Unlock()
	if m.fleet.passiveOff == nil {
		m.fleet.passiveOff = map[string]bool{}
	}
	changed := false
	for id, dials := range m.fleet.dialing {
		failing := len(dials) > 0
		back := false
		for _, a := range dials {
			healthy, known := m.fleet.probed[a]
			failing = failing && known && !healthy
			if since, ok := m.fleet.passing[a]; ok && now.Sub(since) >= passiveBack {
				back = true
			}
		}
		switch off := m.fleet.passiveOff[id]; {
		case !off && failing:
			m.fleet.passiveOff[id], changed = true, true
			m.logger().Info("every replica of a fleet route fails its probe, so the proxy stops passing over the ones that fail requests, which would leave it none", slog.String("route", id))
		case off && back:
			delete(m.fleet.passiveOff, id)
			changed = true
		}
	}
	for id := range m.fleet.passiveOff {
		if _, ok := m.fleet.dialing[id]; !ok {
			delete(m.fleet.passiveOff, id)
		}
	}
	return changed
}

// failsEvery is how often the agent reads what the proxy counts as failing.
const failsEvery = 500 * time.Millisecond

// ejectFailing passes over each address the proxy saw fail since the last look,
// for a time that grows while it goes on failing, and says whether that changed
// which are passed over (ADR 0120).
func (m *Manager) ejectFailing(ctx context.Context) bool {
	fails, err := m.Proxy.UpstreamFails(ctx)
	if err != nil {
		return false
	}
	now := m.now()
	m.fleet.mu.Lock()
	defer m.fleet.mu.Unlock()
	if m.fleet.ejected == nil {
		m.fleet.ejected = map[string]ejection{}
	}
	m.fleet.fails = fails
	out := func() map[string]bool {
		set := map[string]bool{}
		for a, e := range m.fleet.ejected {
			if now.Before(e.until) {
				set[a] = true
			}
		}
		return set
	}
	for a, e := range m.fleet.ejected {
		// Long enough back in without failing, it starts again from the first time.
		if now.After(e.until.Add(2 * e.last)) {
			delete(m.fleet.ejected, a)
		}
	}
	for a, n := range fails {
		e := m.fleet.ejected[a]
		if n == 0 || now.Before(e.until) {
			continue
		}
		next := ejectFirst
		if e.last > 0 {
			next = min(2*e.last, ejectMost)
		}
		m.fleet.ejected[a] = ejection{until: now.Add(next), last: next}
	}
	// What the proxy was last made to pass over, against what it should now.
	after := out()
	changed := !maps.Equal(m.fleet.passed, after)
	m.fleet.passed = after
	return changed
}

// probeFleet probes each address once and samples what's in flight to it, and says
// whether any answer changed.
func (m *Manager) probeFleet(ctx context.Context) bool {
	addresses, draining := m.fleetAddresses(ctx)
	if len(addresses)+len(draining) == 0 {
		return false
	}
	results := make([]bool, len(addresses))
	var wg sync.WaitGroup
	for i, a := range addresses {
		wg.Go(func() { results[i] = m.probe(ctx, a) })
	}
	wg.Wait()
	now := m.now()
	changed := false
	m.fleet.mu.Lock()
	if m.fleet.probed == nil {
		m.fleet.probed = map[string]bool{}
	}
	if m.fleet.samples == nil {
		m.fleet.samples, m.fleet.inFlight = map[string][]fleetSample{}, map[string]int{}
	}
	if m.fleet.passing == nil {
		m.fleet.passing = map[string]time.Time{}
	}
	for i, a := range addresses {
		if was, known := m.fleet.probed[a]; !known || was != results[i] {
			changed = true
		}
		m.fleet.probed[a] = results[i]
		if _, ok := m.fleet.passing[a]; results[i] && !ok {
			m.fleet.passing[a] = now
		} else if !results[i] {
			delete(m.fleet.passing, a)
		}
	}
	// What isn't dialed any more, nor drained, is forgotten.
	for a := range m.fleet.probed {
		if !slices.Contains(addresses, a) && !slices.Contains(draining, a) {
			delete(m.fleet.probed, a)
			delete(m.fleet.samples, a)
			delete(m.fleet.inFlight, a)
			delete(m.fleet.passing, a)
		}
	}
	m.fleet.mu.Unlock()
	for _, a := range append(slices.Clone(addresses), draining...) {
		n, err := m.Proxy.InFlight(ctx, a)
		if err != nil {
			continue
		}
		m.fleet.mu.Lock()
		kept := m.fleet.samples[a]
		cut := 0
		for cut < len(kept) && now.Sub(kept[cut].at) > ShareWindow {
			cut++
		}
		m.fleet.samples[a] = append(kept[cut:], fleetSample{at: now, n: n})
		m.fleet.inFlight[a] = n
		m.fleet.mu.Unlock()
	}
	return changed
}

// fleetAddresses are what the fleet routes may send to: each route's replicas on
// other servers, but those draining, and what it dials on this one; and apart, the
// addresses draining, still counted, not probed.
func (m *Manager) fleetAddresses(ctx context.Context) (live, draining []string) {
	f := m.loadFleet()
	add := func(to *[]string, a string) {
		if !slices.Contains(*to, a) {
			*to = append(*to, a)
		}
	}
	for i := range f.Routes {
		r := &f.Routes[i]
		if !r.LocalDraining && m.localFleetReserved(r.LocalAddress) {
			add(&live, r.LocalAddress)
		}
		for _, u := range r.Upstreams {
			dst := &live
			if u.Draining {
				dst = &draining
			}
			for _, a := range []string{u.Address, u.FleetAddress} {
				if a != "" {
					add(dst, a)
				}
			}
		}
	}
	m.fleet.mu.Lock()
	for _, list := range m.fleet.drained {
		for _, a := range list {
			add(&draining, a)
		}
	}
	m.fleet.mu.Unlock()
	// What a route dials of this server's own is the table's, which m.mu guards.
	if err := m.mu.lock(ctx); err != nil {
		slices.Sort(live)
		return live, draining
	}
	defer m.mu.unlock()
	if routes, err := m.Proxy.Routes(ctx); err == nil && m.table.load(m.Dir) == nil {
		for k := range routes {
			r := &routes[k]
			if r.Balance == nil {
				continue
			}
			for _, up := range r.Upstreams {
				if m.knownLocal(up) {
					add(&live, up)
				}
			}
		}
	}
	slices.Sort(live)
	slices.Sort(draining)
	return live, draining
}

// FleetProbe stands in for a TCP connect in tests; nil connects.
type FleetProbe func(ctx context.Context, address string) bool

// probe says whether an address takes a connection within fleetProbeTimeout. The
// private network lets it through to a replica on another server by the agent's
// cgroup, as it lets the proxy by its own; nothing set on the socket counts (ADR
// 0120).
func (m *Manager) probe(ctx context.Context, address string) bool {
	if m.FleetProbe != nil {
		return m.FleetProbe(ctx, address)
	}
	ctx, cancel := context.WithTimeout(ctx, fleetProbeTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// statusFor is how long FleetStatus says what it said, as a drain and the traffic
// path ask several times a second.
const statusFor = time.Second

// FleetStatus says how each fleet route's replicas are, as this server's proxy
// sees them: its own and those on other servers, each with its last probe and its
// requests in flight. A draining one's are read live, as a drain waits on them
// (ADR 0120).
func (m *Manager) FleetStatus(ctx context.Context) (uint64, []FleetStatus, error) {
	f := m.loadFleet()
	if len(f.Routes) == 0 {
		return f.Generation, nil, nil
	}
	m.fleet.mu.Lock()
	hasDraining := slices.ContainsFunc(f.Routes, func(r FleetRoute) bool {
		return r.LocalDraining || slices.ContainsFunc(r.Upstreams, func(u FleetUpstream) bool { return u.Draining })
	})
	if !hasDraining && m.fleet.status != nil && m.now().Sub(m.fleet.statusAt) < statusFor {
		out := slices.Clone(m.fleet.status)
		m.fleet.mu.Unlock()
		return f.Generation, out, nil
	}
	m.fleet.mu.Unlock()
	routes, err := m.Proxy.Routes(ctx)
	if err != nil {
		return f.Generation, nil, err
	}
	m.fleet.mu.Lock()
	sampled := func(a string) uint64 {
		var n uint64
		for _, s := range m.fleet.samples[a] {
			n += uint64(max(s.n, 0))
		}
		return n
	}
	var out []FleetStatus
	for i := range f.Routes {
		fr := &f.Routes[i]
		id := fr.ID()
		i := slices.IndexFunc(routes, func(r Route) bool { return r.ID == id })
		var own []string
		var selected []string
		if i >= 0 {
			if routes[i].Balance != nil && routes[i].Balance.HealthURI != "" && !routes[i].Edited {
				selected = append(slices.Clone(routes[i].Upstreams), routes[i].Remote...)
			}
			for _, up := range routes[i].Upstreams {
				if !slices.ContainsFunc(fr.Upstreams, func(u FleetUpstream) bool { return u.Address == up || u.FleetAddress == up }) {
					own = append(own, up)
				}
			}
		}
		drained := m.fleet.drained[id]
		for _, up := range append(slices.Clone(own), drained...) {
			healthy, known := m.fleet.probed[up]
			out = append(out, FleetStatus{
				Environment: fr.Environment, Name: fr.Name, Address: up, Healthy: (healthy || !known) && !slices.Contains(drained, up),
				FleetAddress: fr.LocalAddress, FleetAddressReady: m.fleet.probed[fr.LocalAddress], FleetAddressSelected: slices.Contains(selected, fr.LocalAddress) && (fr.AddressOnlyRetired || m.retired(fr, "", fr.LocalAddress)),
				InFlight: m.fleet.inFlight[up], Sampled: sampled(up), Draining: slices.Contains(drained, up), SameRegion: true,
			})
		}
		for _, u := range fr.Upstreams {
			healthy := m.fleet.probed[u.Address] || m.fleet.probed[u.FleetAddress]
			out = append(out, FleetStatus{
				Environment: fr.Environment, Name: fr.Name, Address: u.Address, Server: u.Server, FleetAddress: u.FleetAddress, FleetAddressReady: m.fleet.probed[u.FleetAddress], FleetAddressSelected: slices.Contains(selected, u.FleetAddress) && (u.Address == "" || m.retired(fr, u.Server, u.FleetAddress)),
				Healthy: !u.Draining && healthy, InFlight: m.fleet.inFlight[u.Address] + m.fleet.inFlight[u.FleetAddress], Sampled: sampled(u.Address) + sampled(u.FleetAddress),
				Draining: u.Draining, SameRegion: f.Region == "" || u.Region == "" || u.Region == f.Region,
			})
		}
	}
	m.fleet.mu.Unlock()
	// What drains is read now, not from the last sample.
	for k := range out {
		if !out[k].Draining {
			continue
		}
		out[k].InFlight = 0
		for _, addr := range []string{out[k].Address, out[k].FleetAddress} {
			if addr == "" {
				continue
			}
			n, err := m.Proxy.InFlight(ctx, addr)
			if err != nil {
				return f.Generation, nil, err
			}
			out[k].InFlight += n
		}
	}
	m.fleet.mu.Lock()
	m.fleet.status, m.fleet.statusAt = slices.Clone(out), m.now()
	m.fleet.mu.Unlock()
	return f.Generation, out, nil
}

// FleetAddress reports the host setup capability before the controller assigns targets.
func (m *Manager) FleetAddress() bool { return m.FleetKernel.Supported() }

// FleetAddressProblem explains why this host needs the legacy upstream path.
func (m *Manager) FleetAddressProblem() string { return m.FleetKernel.Problem() }

// FleetAddressReason is what FleetAddressProblem says, as a code the panel words.
func (m *Manager) FleetAddressReason() dockwellv1.FleetAddressReason {
	return m.FleetKernel.Reason()
}

// FleetTargets reads receiving-side drain state directly from the kernel.
func (m *Manager) FleetTargets(ctx context.Context) ([]fleetaddr.Status, error) {
	return m.FleetKernel.Status(ctx, m.loadFleet().Targets)
}

// RefreshFleetFence restores any fleet rules removed by a host firewall reload.
func (m *Manager) RefreshFleetFence(ctx context.Context) error { return m.syncFleetTargets(ctx) }

// fleetRouteFor is a route's Balance and its replicas on other servers, as put
// gives a fleet route as it applies.
func (m *Manager) fleetRouteFor(id, service string, port uint32, local []string, sticky, directOnly bool) (*Balance, []string, []string, []string) {
	fr, region, ok := m.fleetRoute(id)
	if directOnly || m.retired(&fr, "", fr.LocalAddress) {
		local = nil
		fr.LocalLegacyRetired = true
	}
	if directOnly {
		fr.AddressOnlyRetired = true
		fr.Upstreams = slices.Clone(fr.Upstreams)
		for i := range fr.Upstreams {
			fr.Upstreams[i].Address = ""
		}
	}
	if !ok || fr.Service != "" && (fr.Service != service || fr.Port != port) {
		return &Balance{Sticky: sticky}, local, nil, nil
	}
	if healthy, _ := m.health(fr.LocalAddress); healthy && !fr.LocalDraining && m.localFleetReserved(fr.LocalAddress) {
		local = []string{fr.LocalAddress}
	} else if fr.AddressOnlyRetired || fr.LocalDraining {
		local = nil
	}
	fr.Upstreams = slices.Clone(fr.Upstreams)
	for i := range fr.Upstreams {
		u := &fr.Upstreams[i]
		if u.FleetAddress != "" && m.retired(&fr, u.Server, u.FleetAddress) {
			u.Address = ""
		}
	}
	remote := m.remote(fr, region, local)
	candidates := m.fleetCandidates(fr)
	if len(candidates) > 0 {
		local = slices.DeleteFunc(slices.Clone(local), func(dial string) bool { return !slices.Contains(candidates, dial) })
		remote = slices.DeleteFunc(remote, func(dial string) bool { return !slices.Contains(candidates, dial) })
	}
	return &Balance{Sticky: sticky}, local, remote, candidates
}

func (m *Manager) localFleetReserved(dial string) bool {
	ap, err := netip.ParseAddrPort(dial)
	return err == nil && m.FleetKernel.Reserved(ap.Addr())
}

func (m *Manager) fleetCandidates(route FleetRoute) []string {
	return slices.Clone(route.Candidates)
}

func (m *Manager) retirementFile(route *FleetRoute, server, direct string) string {
	raw, _ := json.Marshal([]string{route.ID(), route.Service, server, direct})
	digest := sha256.Sum256(raw)
	return filepath.Join(m.Dir, fmt.Sprintf("fleet-retired-%x", digest))
}

func (m *Manager) retired(route *FleetRoute, server, direct string) bool {
	_, err := os.Stat(m.retirementFile(route, server, direct))
	return err == nil
}

// retireSelectedLegacy removes a selected pair's fallback from the next
// config. The caller records retirement after the live and saved configs agree.
func (m *Manager) retireSelectedLegacy(route *FleetRoute, cutover bool) ([]string, error) {
	if route.AddressOnlyRetired || len(route.Candidates) == 0 {
		return nil, nil
	}
	type pair struct{ direct, server string }
	var pairs []pair
	if route.LocalAddress != "" {
		pairs = append(pairs, pair{direct: route.LocalAddress})
	}
	for _, u := range route.Upstreams {
		if u.Address != "" && u.FleetAddress != "" {
			pairs = append(pairs, pair{direct: u.FleetAddress, server: u.Server})
		}
	}
	var pending []string
	for _, p := range pairs {
		marker := m.retirementFile(route, p.server, p.direct)
		_, err := os.Stat(marker)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if errors.Is(err, os.ErrNotExist) {
			healthy, _ := m.health(p.direct)
			if !cutover || !healthy || p.server == "" && !m.localFleetReserved(p.direct) {
				continue
			}
			pending = append(pending, marker)
		}
		if p.server == "" {
			route.LocalLegacyRetired = true
		} else {
			route.Upstreams = slices.Clone(route.Upstreams)
			for i := range route.Upstreams {
				if route.Upstreams[i].Server == p.server {
					route.Upstreams[i].Address = ""
				}
			}
		}
	}
	return pending, nil
}

func fleetOwner(service string, port uint32) string {
	return service + ":" + strconv.FormatUint(uint64(port), 10)
}

// remote is Remote's pick, while the paths are open to the proxy, and none while
// they aren't (ADR 0120).
func (m *Manager) remote(fr FleetRoute, region string, local []string) []string {
	if m.RemotesClosed() {
		return nil
	}
	return Remote(fr, region, local, m.health)
}

// RemotesClosed says the proxy lists no replica on another server now, as the
// private network doesn't let it through to them.
func (m *Manager) RemotesClosed() bool {
	return m.PathsReady == nil || !m.PathsReady()
}

// ownFleet records which service and port a fleet route sends to. The caller holds
// m.mu.
func (m *Manager) ownFleet(id, service string, port uint32) error {
	if err := m.table.load(m.Dir); err != nil {
		return err
	}
	owner := fleetOwner(service, port)
	if m.table.Fleet[id] == owner {
		return nil
	}
	if m.table.Fleet == nil {
		m.table.Fleet = map[string]string{}
	}
	m.table.Fleet[id] = owner
	return m.table.save(m.Dir)
}

// knownLocal says whether an address is one of this server's own instances, or a
// port on the server.
func (m *Manager) knownLocal(up string) bool {
	if _, known := m.instanceOf(up); known {
		return true
	}
	host, _, err := splitUpstream(up)
	return err == nil && host == ServerHost
}

// ownFleetKey records the fingerprint of a fleet route's sign-in key. The caller
// holds m.mu.
func (m *Manager) ownFleetKey(id, fingerprint string) error {
	if err := m.table.load(m.Dir); err != nil {
		return err
	}
	if m.table.FleetKeys[id] == fingerprint {
		return nil
	}
	if m.table.FleetKeys == nil {
		m.table.FleetKeys = map[string]string{}
	}
	m.table.FleetKeys[id] = fingerprint
	return m.table.save(m.Dir)
}

// fleetKeyOf is the fingerprint of the sign-in key a fleet route was put with.
func (m *Manager) fleetKeyOf(id string) string {
	if err := m.table.load(m.Dir); err != nil {
		return ""
	}
	return m.table.FleetKeys[id]
}
