// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"crypto/x509"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/certificates"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/health"
	meshcontrol "github.com/dockwell/dockwell/internal/control/mesh"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// fleetIngress is fleet ingress on the control plane (ADR 0120): the keeper of each
// ingress server's fleet routes, the keeper of their DNS records, and what a
// domain's traffic path reads.
type fleetIngress struct {
	keeper  *fleetingress.Keeper
	records *fleetingress.Records
	view    *fleetingress.View
	changes *revision.Engine
	// guarded is the fleet guard the engine asks, once the publisher is there
	// (ADR 0147).
	guarded *fleetguard.Guard
	// watch stands in for changes.WatchAll, and wake for waking both keepers, in a
	// test.
	watch func(context.Context) <-chan revision.Update
	wake  func()
}

// hearChanges wakes both keepers as each change ends, as one may have made,
// changed or removed a fleet route, which they otherwise read only now and then
// while there's none. A watcher the engine drops for falling behind watches again,
// and wakes both, as what it missed isn't known.
func (f *fleetIngress) hearChanges(ctx context.Context) {
	watch := f.watch
	if watch == nil {
		if f.changes == nil {
			return
		}
		watch = f.changes.WatchAll
	}
	wake := f.wake
	if wake == nil {
		wake = func() {
			f.keeper.Wake()
			f.records.Wake()
		}
	}
	updates := watch(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case u, ok := <-updates:
			switch {
			case !ok:
				if ctx.Err() != nil {
					return
				}
				updates = watch(ctx)
				wake()
			case u.State == store.ChangeApplied, u.State == store.ChangeFailed, u.State == store.ChangeDiscarded:
				wake()
			}
		}
	}
}

func newFleetIngress(cfg Config) *fleetIngress {
	hub := cfg.Fleet
	keeper := &fleetingress.Keeper{
		DB: cfg.Store, Decoder: cfg.Secrets, Agents: balancers{cfg.Agents}, Servers: hub.List, Excluded: hub.Admissions, Logger: cfg.Logger,
	}
	if cfg.mesh != nil {
		keeper.Mesh = meshMembers{cfg.mesh}
		// Each replica's links to databases on other servers, as their checks say,
		// which ingress follows (ADR 0134).
		keeper.Links = linkFailures(cfg.mesh)
		// Whether an ingress's server reaches a held replica's, for a drain.
		keeper.Reaches = cfg.mesh.Reaches
	}
	if cfg.DataDir != "" {
		keeper.LingerFile = filepath.Join(cfg.DataDir, "fleet-lingering.json")
		keeper.PlanFile = filepath.Join(cfg.DataDir, "fleet-plan.json")
	}
	// Before the private network first asks for each server's paths.
	keeper.Init()
	records := &fleetingress.Records{
		DB: cfg.Store, Decoder: cfg.Secrets, Logger: cfg.Logger,
		Excluded: hub.Admissions,
		Healthy: func(ctx context.Context, server, domain string, paths []string, family fleetingress.Family) (bool, bool) {
			if hub.Admissions()[server] {
				return false, true
			}
			return ingressHealthy(ctx, hub.List(), cfg.Agents, server, domain, paths, family, cfg.FleetProbeRoots, cfg.FleetProbePort)
		},
		IPv6: (&ipv6Reach{}).ok,
		Addresses: func() map[string][]netip.Addr {
			out := map[string][]netip.Addr{}
			for _, s := range hub.List() {
				for _, p := range []*dockwellv1.PublicAddress{s.GetNetwork().GetIpv4(), s.GetNetwork().GetIpv6()} {
					if a, err := netip.ParseAddr(p.GetAddress()); err == nil {
						out[s.GetId()] = append(out[s.GetId()], a.Unmap())
					}
				}
			}
			return out
		},
	}
	view := &fleetingress.View{Keeper: keeper, Records: records, Servers: hub.List}
	// Traffic path, a trace and the Ingress tab ask each agent at most once per
	// sampling period, however many people look (ADR 0144).
	view.Statuses = &fleetingress.StatusCache{Fetch: view.Status, Fleet: func() []string {
		var ids []string
		for _, s := range hub.List() {
			ids = append(ids, s.GetId())
		}
		return ids
	}}
	return &fleetIngress{keeper: keeper, records: records, changes: cfg.Changes, view: view}
}

// useHealth has fleet ingress read how replicas are from the health handler.
func (f *fleetIngress) useHealth(h *health.Handler) {
	f.keeper.Health = replicaHealth{h}
	f.view.Health = replicaHealth{h}
}

// ingressHealthy says whether a server serves a domain (ADR 0120): its agent
// balances fleet routes, and an HTTPS request with the domain's name to its public
// address gets the domain's certificate and an answer from the route. Where its
// address isn't known, its agent being connected with its ingress running and no
// problem is what's known.
func ingressHealthy(ctx context.Context, servers []*dockwellv1.Server, agents *agentapi.Agents, id, domain string, paths []string, family fleetingress.Family, roots *x509.CertPool, port string) (healthy, known bool) {
	for _, s := range servers {
		if s.GetId() != id {
			continue
		}
		connected := s.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED
		if session, ok := agents.Session(id); ok && !session.BalancesFleet() {
			return false, true // an older agent serves its own replicas, or none
		}
		ok := connected && (s.GetIngress() == nil || s.GetIngress().GetRunning() && s.GetIngress().GetProblem() == dockwellv1.IngressProblem_INGRESS_PROBLEM_UNSPECIFIED)
		// Each family's records follow a probe of the server's address of that family.
		address := s.GetNetwork().GetIpv4().GetAddress()
		if family == fleetingress.IPv6 {
			address = s.GetNetwork().GetIpv6().GetAddress()
		}
		if address == "" {
			return ok, true
		}
		return fleetingress.ProbeDomain(ctx, address, port, domain, paths, roots), true
	}
	return false, false
}

// ipv6Reach says whether the control server can reach IPv6: a route out to a
// global address, from a global address of its own. It asks the kernel which way
// it would send, which sends nothing, and keeps the answer for a minute (N15).
type ipv6Reach struct {
	mu  sync.Mutex
	at  time.Time
	can bool
}

func (r *ipv6Reach) ok() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.at.IsZero() && time.Since(r.at) < time.Minute {
		return r.can
	}
	r.at, r.can = time.Now(), routesIPv6()
	return r.can
}

// routesIPv6 says whether a datagram to a documentation address would leave from
// a global IPv6 address of this server's.
func routesIPv6() bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "udp6", "[2001:db8::1]:443")
	if err != nil {
		return false
	}
	defer conn.Close()
	a, ok := conn.LocalAddr().(*net.UDPAddr)
	return ok && a.IP.IsGlobalUnicast() && !a.IP.IsPrivate()
}

type balancers struct{ agents *agentapi.Agents }

func (b balancers) Connected() []string { return b.agents.Connected() }

func (b balancers) Balancer(server string) (fleetingress.Balancer, bool) {
	s, ok := b.agents.Session(server)
	if !ok {
		return nil, false
	}
	return s, true
}

type meshMembers struct{ m *meshcontrol.Manager }

func (m meshMembers) Members() map[string]fleetingress.Member {
	out := map[string]fleetingress.Member{}
	for id, member := range m.m.Members() {
		out[id] = fleetingress.Member{Address: member.Address, Block: member.Block, Running: member.Running}
	}
	return out
}

func (m meshMembers) SetIngress(fn func(server string) []*agentv1.MeshIngress) { m.m.SetIngress(fn) }
func (m meshMembers) Wake()                                                    { m.m.Wake() }
func (m meshMembers) Heard(server string) bool                                 { return m.m.Heard(server) }

func (m meshMembers) Applied(server string) ([]*agentv1.MeshIngress, bool) {
	return m.m.Applied(server)
}

type replicaHealth struct{ h *health.Handler }

func (r replicaHealth) Addresses(ref resource.Ref, server string) []fleetingress.Address {
	var out []fleetingress.Address
	for _, a := range r.h.MeshAddresses(ref, server) {
		out = append(out, fleetingress.Address{Address: a.Address, Container: a.Container})
	}
	return out
}

func (r replicaHealth) Reported(server string) bool { return r.h.Reported(server) }

func (r replicaHealth) Replica(ref resource.Ref, server string) dockwellv1.HealthState {
	state, _ := r.h.Replica(ref, server)
	return state
}

func (f *fleetIngress) probeUpgrade(ctx context.Context, server, domain string, paths []string) bool {
	addresses := f.records.Addresses()[server]
	if len(addresses) == 0 {
		return false
	}
	for _, addr := range addresses {
		family := fleetingress.IPv4
		if addr.Is6() {
			family = fleetingress.IPv6
		}
		if healthy, known := f.records.Healthy(ctx, server, domain, paths, family); !healthy || !known {
			return false
		}
	}
	return true
}

func (f *fleetIngress) ownerDNS(cfg *Config) {
	reader, agents := cfg.publisher.Delegation, cfg.Agents
	// One reading of a domain's public DNS at a time, shared by owner-kept
	// records' checks and a trace, which starts one only through a reader that
	// refuses private nameservers (ADR 0144, #1275).
	reading := &fleetingress.PublicReading{
		Read: func(ctx context.Context, domain string) (map[string]uint32, bool) {
			return dnsproviders.ReadOwnerDNS(ctx, reader, domain)
		},
		ReadAnswer: func(ctx context.Context, domain string) fleetingress.Reading {
			a := dnsproviders.ReadOwnerAnswer(ctx, reader, domain)
			return fleetingress.Reading{Addresses: a.Seen, Conclusive: a.Conclusive, Authoritative: a.Authoritative}
		},
		Guarded: dnsproviders.DialsOnlyInternet,
	}
	f.view.Reading = reading
	o := &fleetingress.OwnerDNS{
		KeysConfirmed: revision.KeysConfirmed, Records: f.records, Servers: f.view.Servers,
		HasNetworkReport: cfg.Fleet.HasNetworkReport,
		Observe: func(ctx context.Context, domain string, fresh bool) (fleetingress.Reading, bool) {
			r, outcome := reading.Scheduled(ctx, domain, fresh)
			return r, outcome == fleetingress.Got
		},
	}
	f.view.AnswersChallenges = func(id string) bool { s, ok := agents.Session(id); return ok && s.AnswersChallenges() }
	f.view.Owner = o
	if m := cfg.certificates; m != nil {
		o.Certificate = m.OwnerCertificate
		m.HTTP01 = &certificates.HTTP01{Fresh: o.Fresh, IPv6: f.records.IPv6, Put: func(ctx context.Context, id string, put *agentv1.PutChallengeCall) error {
			if s, ok := agents.Session(id); ok {
				return s.PutChallenge(ctx, put)
			}
			return resource.ErrNotConnected
		}}
		o.Ready = m.HTTP01.Ready
		o.Refresh = m.HTTP01.Refresh
	}
	cfg.Changes.SetOwnerDNSIngress(func(id string) (string, []string, bool) {
		for _, s := range f.view.Servers() {
			if s.GetId() == id {
				var ips []string
				for _, a := range f.records.Addresses()[id] {
					ips = append(ips, a.String())
				}
				return s.GetName(), ips, f.view.MeshRunning()[id]
			}
		}
		return id, nil, false
	})
}

// RemovalNotes warns only about records still directing visitors to this server.
func ownerRemovalNotes(ctx context.Context, o *fleetingress.OwnerDNS, id string) ([]revision.Note, error) {
	routes, err := o.Routes(ctx)
	if err != nil {
		return nil, err
	}
	var notes []revision.Note
	for _, r := range routes {
		if !slices.Contains(r.Servers, id) {
			continue
		}
		path, _, _, err := o.Check(ctx, r, fleetingress.Scheduled)
		if err != nil {
			return nil, err
		}
		for _, a := range o.Records.Addresses()[id] {
			ip := a.String()
			if slices.Contains(path.Seen, ip) {
				notes = append(notes, revision.Note{Reason: "owner_dns_remove", Names: []string{r.Domain, ip}, Message: "Remove " + ip + " from " + r.Domain + "'s DNS first, or visitors sent there get no answer"})
			}
		}
	}
	return notes, nil
}

// guard has the engine refuse a change that would leave a fleet domain with no
// server shown to serve it in an address family (ADR 0147): what's shown comes
// from the record keeper's evidence and each ingress's own status, and DNS is
// read live through the publisher, under its leases.
func (f *fleetIngress) guard(cfg *Config) {
	g := &fleetguard.Guard{
		DB: cfg.Store, Decoder: cfg.Secrets, Records: f.records, DNS: publish.FleetDNS{P: cfg.publisher},
		Status: func(ctx context.Context, server string) (*agentv1.FleetStatusResult, time.Time, error) {
			st := f.view.Statuses.Get(ctx, server)
			return st.Result, st.ReadAt, st.Err
		},
		Names: func() map[string]string {
			out := map[string]string{}
			for _, s := range f.view.Servers() {
				out[s.GetId()] = s.GetName()
			}
			return out
		},
	}
	if o := f.view.Owner; o != nil {
		g.Owner = o.Guard
	}
	if cfg.Agents != nil {
		g.Peers = peerLooks{cfg.Agents}
	}
	f.guarded = g
	f.changes.SetFleetProver(g)
}

// peerLooks are the agents the fleet guard asks to look over IPv6 (ADR 0147).
type peerLooks struct{ agents *agentapi.Agents }

func (p peerLooks) LooksFleet(server string) bool {
	s, ok := p.agents.Session(server)
	return ok && s.LooksFleet()
}

func (p peerLooks) Look(ctx context.Context, looker, domain string, address netip.Addr, paths []string) (bool, error) {
	s, ok := p.agents.Session(looker)
	if !ok {
		return false, resource.ErrNotConnected
	}
	serving, _, err := s.FleetLook(ctx, domain, address.String(), paths)
	return serving, err
}
