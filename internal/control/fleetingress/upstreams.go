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
	"github.com/dockwell/dockwell/internal/ingress/fleetlink"
)

// RegionLabel is the server label whose value is its region (ADR 0091).
const RegionLabel = "region"

// Route is one fleet route, as upstreams are made from it.
type Route struct {
	ID, Environment, Name, Domain, Path string
	// Service is its service, by name, in Environment, and Port the port it
	// listens on in its container.
	Service string
	Port    uint32
	Sticky  bool
	// Ingress are the servers the route runs on, each of them ingress for it.
	Ingress []string
	// Replicas are the servers its service runs on.
	Replicas []string
}

// Server is one server, as upstreams are made for it.
type Server struct {
	ID, Name, Region string
}

// Member is one server of the private network: its address there, and whether
// its tunnel runs.
type Member struct {
	Address netip.Addr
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
	// Addresses are each replica's containers that serve, healthy or running with
	// no check, by their address on the private network.
	Addresses func(Replica) []Address
	// Draining are the replicas leaving, in a rollout or a drain: no new request
	// goes to them.
	Draining map[Replica]bool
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
	// Identity supplies each endpoint's credential. The keeper retains an
	// endpoint's credential across refreshes and in its checkpoint.
	Identity func(server, address, container string) string
}

// Address is one container's address on the private network.
type Address struct {
	Address, Container string
}

// Plan is what each server is given: its fleet routes, and the paths through the
// private network it's an end of.
type Plan struct {
	Calls map[string]*agentv1.PutFleetCall
	Paths map[string][]*agentv1.MeshIngress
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
		ingress := slices.Clone(r.Ingress)
		slices.Sort(ingress)
		for _, at := range slices.Compact(ingress) {
			call := out.Calls[at]
			if call == nil {
				call = &agentv1.PutFleetCall{Region: in.Servers[at].Region}
				out.Calls[at] = call
			}
			fr := &agentv1.FleetRoute{Environment: r.Environment, Name: r.Name, Service: r.Service, Port: r.Port, Sticky: r.Sticky}
			local := slices.Contains(r.Replicas, at)
			type found struct {
				up   *agentv1.FleetUpstream
				path *agentv1.MeshIngress
				to   string
			}
			var ups []found
			if in.meshOn(at) {
				for _, s := range r.Replicas {
					if s == at || !in.meshOn(s) {
						continue
					}
					replica := Replica{Server: s, Environment: r.Environment, Service: r.Service}
					for _, a := range in.Addresses(replica) {
						addr, err := netip.ParseAddr(a.Address)
						if err != nil || !addr.Is4() || a.Container != "" && in.Gone[a.Container] ||
							in.Identity != nil && a.Container == "" {
							continue
						}
						dial := netip.AddrPortFrom(addr, uint16(min(r.Port, 65535))).String()
						up := &agentv1.FleetUpstream{ServerId: s, Address: dial, Region: in.Servers[s].Region, Draining: in.Draining[replica]}
						path := &agentv1.MeshIngress{From: in.Mesh[at].Address.String(), To: addr.String(), Port: r.Port}
						if in.Identity != nil {
							up.ContainerId, up.Key = a.Container, in.Identity(s, dial, a.Container)
							target := fleetlink.Target{Address: dial, Container: a.Container, Key: up.Key}
							path.Port = uint32(target.Wire().Port())
							if out.Calls[s] == nil {
								out.Calls[s] = &agentv1.PutFleetCall{Region: in.Servers[s].Region}
							}
							addTarget(out.Calls[s], &agentv1.FleetTarget{Address: dial, ContainerId: a.Container, Key: up.Key})
						}
						ups = append(ups, found{up: up, path: path, to: s})
					}
				}
			}
			fr.LocalDraining = local && in.Draining[Replica{Server: at, Environment: r.Environment, Service: r.Service}]
			// What still serves once the drains take theirs out: if nothing would, nothing
			// is taken out here.
			// Every path is opened; a replica is listed once its path is open, or while
			// it was listed to this server already.
			var listed []found
			for _, f := range ups {
				addPath(f.path, at, f.to)
				dial := f.up.GetAddress()
				if in.Identity != nil {
					target := fleetlink.Target{Address: dial, Container: f.up.GetContainerId(), Key: f.up.GetKey()}
					dial = target.Wire().String()
				}
				if in.Opened == nil || in.Opened(f.path, at, f.to) || in.Given != nil && in.Given(at, r.Environment, r.Name, dial) {
					listed = append(listed, f)
				}
			}
			serving := local && !fr.LocalDraining
			for _, f := range listed {
				serving = serving || !f.up.GetDraining()
			}
			if !serving {
				fr.LocalDraining = false
				for _, f := range listed {
					f.up.Draining = false
				}
			}
			slices.SortFunc(listed, func(a, b found) int { return strings.Compare(a.up.GetAddress(), b.up.GetAddress()) })
			for _, f := range listed {
				fr.Upstreams = append(fr.Upstreams, f.up)
			}
			call.Routes = append(call.Routes, fr)
		}
	}
	for _, c := range out.Calls {
		slices.SortFunc(c.Targets, func(a, b *agentv1.FleetTarget) int {
			return cmp.Or(strings.Compare(a.GetAddress(), b.GetAddress()), strings.Compare(a.GetContainerId(), b.GetContainerId()))
		})
	}
	for s := range out.Paths {
		slices.SortFunc(out.Paths[s], func(a, b *agentv1.MeshIngress) int {
			return cmp.Or(strings.Compare(a.GetFrom(), b.GetFrom()), strings.Compare(a.GetTo(), b.GetTo()), cmp.Compare(a.GetPort(), b.GetPort()))
		})
	}
	return out
}

func addTarget(call *agentv1.PutFleetCall, target *agentv1.FleetTarget) {
	if !slices.ContainsFunc(call.Targets, func(v *agentv1.FleetTarget) bool {
		return v.GetAddress() == target.GetAddress() && v.GetContainerId() == target.GetContainerId()
	}) {
		call.Targets = append(call.Targets, target)
	}
}
