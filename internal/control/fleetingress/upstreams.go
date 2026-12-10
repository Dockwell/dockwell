// SPDX-License-Identifier: AGPL-3.0-only

// Package fleetingress keeps every ingress server's fleet routes current: each
// fleet route's replicas on other servers, reached over the private network, which
// each server's proxy balances across beside its own, the paths through the private
// network that lets it reach them and nothing else, and the DNS records of the
// servers that serve a domain. See docs/adr/0120-fleet-ingress.md.
package fleetingress

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleetmesh "github.com/dockwell/dockwell/internal/mesh"
)

// RegionLabel is the server label whose value is its region (ADR 0091).
const RegionLabel = "region"

// Route is one fleet route, as upstreams are made from it.
type Route struct {
	ID, Environment, Name, Domain, Path string
	// Service is its service, by name, in Environment, and Port the port it
	// listens on in its container.
	Service   string
	Port      uint32
	Sticky    bool
	Slot      uint32
	Protected bool
	// Ingress are the servers the route runs on, each of them ingress for it.
	Ingress []string
	// Replicas are the servers its service runs on.
	Replicas []string
	// Declared is the reviewed placement before adding observed replicas.
	Declared []string
	// Pool candidates are stable when replicas move between eligible servers.
	Scheduled  bool
	Selector   string
	Candidates []string
}

// Server is one server, as upstreams are made for it.
type Server struct {
	ID, Name, Region string
}

// Member is one server of the private network: its address there, and whether
// its tunnel runs.
type Member struct {
	Address netip.Addr
	Block   netip.Prefix
	Running bool
}

// Replica names a service on one server.
type Replica struct {
	Server, Environment, Service string
}

// Inputs is what upstreams are made from, read once.
type Inputs struct {
	Routes  []Route
	Servers map[string]Server
	Mesh    map[string]Member
	Capable map[string]bool
	Fencing map[Replica]bool
	// Addresses are each replica's containers that serve, healthy or running with
	// no check, by their address on the private network.
	Addresses func(Replica) []Address
	// Draining are the replicas leaving, in a rollout or a drain: no new request
	// goes to them.
	Draining map[Replica]bool
	// LinkHeld are the replicas passed over as their link to a database on
	// another server fails (ADR 0134): no new request goes to them, as to one that
	// drains, but they're neither fenced nor waited on, and an ingress that would be
	// left with nothing else to send to sends to them first.
	LinkHeld map[Replica]bool
	// Gone are containers that have left, by ID, which a stale report may still
	// say, and nothing sends to.
	Gone map[string]bool
	// Opened says whether a path through the private network is open at both its
	// ends, from the ingress server to the replica's, as their agents say. Nil takes
	// every one as open. A replica isn't listed to an ingress before its path is, as
	// what it sends would be dropped.
	Opened func(p *agentv1.MeshIngress, from, to string) bool
	// Given says whether an ingress server was last given a replica's address in a
	// route's list. One it was given stays listed while its path waits to be said
	// open again, as a missing confirmation never takes away what a server sends
	// to (ADR 0120). Nil gives none.
	Given func(server, environment, name, address string) bool
	// Legacy allows an exact, checkpointed path to remain in its handoff.
	Legacy func(ingress string, route *Route, replica, dial, container string) bool

	// holds are what LinkHeld was decided from, for the keeper to keep.
	holds map[Replica]LinkHold
}

// Address is one container's address on the private network.
type Address struct {
	Address, Container string
}

// Plan is what each server is given: its fleet routes, and the paths through the
// private network it's an end of.
type Plan struct {
	Calls   map[string]*agentv1.PutFleetCall
	Paths   map[string][]*agentv1.MeshIngress
	Members map[string]Member
	// Kept are the replicas held for their link that an ingress sends to still, as
	// it has nothing else to send to (ADR 0134).
	Kept map[Replica]bool
}

// meshOn says whether the private network carries traffic from and to a server.
func (in Inputs) meshOn(server string) bool {
	m, ok := in.Mesh[server]
	return ok && m.Running && m.Address.IsValid()
}

// Compute makes each ingress server's fleet routes: for each, its service's
// replicas on other servers, each by its address on the private network, its
// region and whether it's draining. With the private network off at either end, a
// server reaches only its own replicas. A drain never leaves an ingress server
// with nothing to send to: a replica stays in, as it serves still, where taking
// it out would. It's pure.
func Compute(in Inputs) Plan {
	out := Plan{Calls: map[string]*agentv1.PutFleetCall{}, Paths: map[string][]*agentv1.MeshIngress{}}
	addPath := func(p *agentv1.MeshIngress, servers ...string) {
		for _, s := range servers {
			if !slices.ContainsFunc(out.Paths[s], func(q *agentv1.MeshIngress) bool {
				return q.GetFrom() == p.GetFrom() && q.GetTo() == p.GetTo() && q.GetPort() == p.GetPort()
			}) {
				out.Paths[s] = append(out.Paths[s], p)
			}
		}
	}
	routes := slices.Clone(in.Routes)
	slices.SortFunc(routes, func(a, b Route) int {
		return cmp.Or(strings.Compare(a.Environment, b.Environment), strings.Compare(a.Name, b.Name))
	})
	for iR := range routes {
		r := &routes[iR]
		declared := r.Declared
		if declared == nil {
			declared = r.Replicas
		}
		targets := slices.Concat(declared, r.Candidates)
		slices.Sort(targets)
		for _, server := range slices.Compact(targets) {
			a := in.endpoint(server, r.Slot)
			if !a.IsValid() {
				continue
			}
			replica := Replica{Server: server, Environment: r.Environment, Service: r.Service}
			t := &agentv1.FleetTarget{FleetAddress: a.String(), Environment: r.Environment, Service: r.Service}
			if slices.Contains(r.Replicas, server) {
				t.Ports = []uint32{r.Port}
				t.Draining = in.Fencing[replica]
				for _, observed := range in.Addresses(replica) {
					if observed.Container != "" && !in.Gone[observed.Container] {
						t.ContainerId, t.DockerAddress = observed.Container, observed.Address
						break
					}
				}
			}
			ensureCall(out.Calls, in.Servers, server)
			addTarget(out.Calls[server], t)
		}
		ingress := slices.Clone(r.Ingress)
		slices.Sort(ingress)
		for _, at := range slices.Compact(ingress) {
			call := ensureCall(out.Calls, in.Servers, at)
			fr := &agentv1.FleetRoute{Environment: r.Environment, Name: r.Name, Service: r.Service, Port: r.Port, Sticky: r.Sticky, AddressOnlyRetired: r.Protected}
			local := slices.Contains(r.Replicas, at)
			if a := in.endpoint(at, r.Slot); a.IsValid() && (slices.Contains(declared, at) || slices.Contains(r.Candidates, at)) {
				fr.LocalAddress = netip.AddrPortFrom(a, uint16(min(r.Port, 65535))).String()
				fr.Candidates = append(fr.Candidates, fr.LocalAddress)
			}
			if in.Capable[at] && in.Mesh[at].Block.IsValid() {
				for _, server := range slices.Concat(declared, r.Candidates) {
					if server == at || !in.Mesh[server].Block.IsValid() {
						continue
					}
					if a := in.endpoint(server, r.Slot); a.IsValid() {
						fr.Candidates = append(fr.Candidates, netip.AddrPortFrom(a, uint16(min(r.Port, 65535))).String())
					}
				}
			}
			var listed []*agentv1.FleetUpstream
			// The upstreams held for their link alone, each its replica's (ADR 0134).
			held := map[*agentv1.FleetUpstream]Replica{}
			if in.meshOn(at) {
				for _, s := range r.Replicas {
					if s == at || !in.meshOn(s) {
						continue
					}
					replica := Replica{Server: s, Environment: r.Environment, Service: r.Service}
					var direct string
					if a := in.endpoint(s, r.Slot); in.Capable[at] && a.IsValid() {
						direct = netip.AddrPortFrom(a, uint16(min(r.Port, 65535))).String()
					}
					for _, a := range in.Addresses(replica) {
						addr, err := netip.ParseAddr(a.Address)
						if err != nil || !addr.Is4() || a.Container != "" && in.Gone[a.Container] {
							continue
						}
						dial := netip.AddrPortFrom(addr, uint16(min(r.Port, 65535))).String()
						up := &agentv1.FleetUpstream{ServerId: s, Region: in.Servers[s].Region, Draining: in.Draining[replica], ContainerId: a.Container}
						open := func(p *agentv1.MeshIngress, dial string) bool {
							addPath(p, at, s)
							return in.Opened == nil || in.Opened(p, at, s) || in.Given != nil && in.Given(at, r.Environment, r.Name, dial)
						}
						if !r.Protected && (in.Legacy == nil || in.Legacy(at, r, s, dial, a.Container)) {
							path := &agentv1.MeshIngress{From: in.Mesh[at].Address.String(), To: addr.String(), Port: r.Port}
							if open(path, dial) {
								up.Address = dial
							}
						}
						if direct != "" && slices.Contains(fr.Candidates, direct) {
							destination, _ := netip.ParseAddrPort(direct)
							path := &agentv1.MeshIngress{From: in.Mesh[at].Address.String(), To: destination.Addr().String(), Port: r.Port, DockerAddress: addr.String()}
							if open(path, direct) {
								up.FleetAddress = direct
							}
						}
						if up.GetAddress() != "" || up.GetFleetAddress() != "" {
							if in.LinkHeld[replica] && !up.GetDraining() {
								up.Draining, held[up] = true, replica
							}
							listed = append(listed, up)
						}
					}
				}
			}
			self := Replica{Server: at, Environment: r.Environment, Service: r.Service}
			fr.LocalDraining = local && in.Draining[self]
			selfHeld := local && !fr.LocalDraining && in.LinkHeld[self]
			fr.LocalDraining = fr.LocalDraining || selfHeld
			// A replica held for its link is passed over only where this ingress has
			// another that serves: its own, where it's placed and reported serving, or
			// one listed of the others. Where it hasn't, those held come back first,
			// before any that drains, and the plan says it keeps them (ADR 0134).
			if selfHeld || len(held) > 0 {
				other := local && !fr.LocalDraining && (!in.meshOn(at) || len(in.Addresses(self)) > 0)
				for _, f := range listed {
					other = other || !f.GetDraining()
				}
				if !other {
					if selfHeld {
						fr.LocalDraining = false
						keep(&out, self)
					}
					for f, replica := range held {
						f.Draining = false
						keep(&out, replica)
					}
				}
			}
			serving := local && !fr.LocalDraining
			for _, f := range listed {
				serving = serving || !f.GetDraining()
			}
			if !serving && !r.Protected {
				fr.LocalDraining = false
				for _, f := range listed {
					f.Draining = false
				}
			}
			slices.SortFunc(listed, func(a, b *agentv1.FleetUpstream) int {
				return strings.Compare(cmp.Or(a.GetFleetAddress(), a.GetAddress()), cmp.Or(b.GetFleetAddress(), b.GetAddress()))
			})
			slices.Sort(fr.Candidates)
			fr.Candidates = slices.Compact(fr.Candidates)
			fr.Upstreams = listed
			call.Routes = append(call.Routes, fr)
		}
	}
	for s := range out.Paths {
		slices.SortFunc(out.Paths[s], func(a, b *agentv1.MeshIngress) int {
			return cmp.Or(strings.Compare(a.GetFrom(), b.GetFrom()), strings.Compare(a.GetTo(), b.GetTo()), cmp.Compare(a.GetPort(), b.GetPort()))
		})
	}
	for server := range out.Calls {
		if member := in.Mesh[server]; member.Address.IsValid() && member.Block.IsValid() {
			if out.Members == nil {
				out.Members = make(map[string]Member)
			}
			out.Members[server] = member
		}
	}
	return out
}

// keep records a replica held for its link that an ingress sends to still.
func keep(p *Plan, r Replica) {
	if p.Kept == nil {
		p.Kept = map[Replica]bool{}
	}
	p.Kept[r] = true
}

func (in Inputs) endpoint(server string, slot uint32) netip.Addr {
	if !in.Capable[server] || slot == 0 {
		return netip.Addr{}
	}
	r := fleetmesh.LocalFleetRange
	if m := in.Mesh[server]; m.Block.IsValid() {
		r = fleetmesh.FleetRange(m.Block)
	}
	return fleetmesh.FleetAddress(r, slot)
}

func ensureCall(calls map[string]*agentv1.PutFleetCall, servers map[string]Server, server string) *agentv1.PutFleetCall {
	call := calls[server]
	if call == nil {
		call = &agentv1.PutFleetCall{Region: servers[server].Region}
		calls[server] = call
	}
	return call
}

func addTarget(call *agentv1.PutFleetCall, next *agentv1.FleetTarget) {
	for _, t := range call.GetTargets() {
		if t.GetFleetAddress() != next.GetFleetAddress() {
			continue
		}
		t.Ports = append(t.Ports, next.Ports...)
		slices.Sort(t.Ports)
		t.Ports = slices.Compact(t.Ports)
		if next.GetContainerId() != "" {
			t.ContainerId, t.DockerAddress = next.GetContainerId(), next.GetDockerAddress()
		}
		t.Draining = t.GetDraining() || next.GetDraining()
		return
	}
	call.Targets = append(call.Targets, next)
}
