// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// ProvenFor is how recent both looks that show a server serving a domain must be
// for the fleet guard to count them (ADR 0147). Looks run every 5 s, and the
// record keeper takes a server out after three bad looks, 15 s: evidence older
// than that could miss a failure the keeper itself would act on, and anything
// shorter would refuse a change whenever one look was slow.
const ProvenFor = 15 * time.Second

// proof is a server's evidence that it serves a domain over one family: the
// times of its last healthy looks in a row, at most two, each at the same
// address and the same route paths. An unknown or failed look, or another
// address or set of paths, starts it over, so it never outlives what it was
// evidence of. It's apart from looks, whose standing is sticky by design.
type proof struct {
	address netip.Addr
	paths   string
	at      []time.Time
}

// lookedAt is the address a look of family went to: the server's first of it.
func lookedAt(addresses []netip.Addr, family Family) netip.Addr {
	for _, a := range addresses {
		a = a.Unmap()
		if a.Is4() == (family == IPv4) {
			return a
		}
	}
	return netip.Addr{}
}

// prove counts one look as evidence. The caller holds r.mu.
func (r *Records) prove(k lookKey, address netip.Addr, paths string, healthy, known bool, at time.Time) {
	if r.proofs == nil {
		r.proofs = map[lookKey]*proof{}
	}
	count(r.proofs, k, address, paths, healthy && known, at)
}

// count adds one look to the evidence in m: a healthy look at the same address
// and paths extends it, keeping the last two; anything else starts it over.
func count(m map[lookKey]*proof, k lookKey, address netip.Addr, paths string, healthy bool, at time.Time) {
	p := m[k]
	if !healthy || !address.IsValid() {
		delete(m, k)
		return
	}
	if p == nil || p.address != address || p.paths != paths {
		p = &proof{address: address, paths: paths}
		m[k] = p
	}
	p.at = append(p.at, at)
	if len(p.at) > 2 {
		p.at = p.at[len(p.at)-2:]
	}
}

// PeerLook counts a look at a server's IPv6 address, made by another server's
// agent, as evidence of that server's IPv6 for domain (ADR 0147): an IPv4 look
// never stands for IPv6, but a look over IPv6 from another server of the fleet
// does, judged as the control plane judges its own. It's asked for only while
// the fleet guard checks a change, and it's kept apart from the control plane's
// own looks: it stands only where the control server can't reach IPv6, and goes
// once it's older than ProvenFor.
func (r *Records) PeerLook(server, domain string, address netip.Addr, paths []string, serving bool, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.peers == nil {
		r.peers = map[lookKey]*proof{}
	}
	count(r.peers, lookKey{server, domain, IPv6}, address.Unmap(), joinPaths(paths), serving && address.Unmap().Is6(), at)
}

// peerProven is the evidence of a server's IPv6 for domain from other servers'
// looks, while it holds: two in a row, both within ProvenFor of now, and only
// where the control server can't reach IPv6. The caller holds r.mu.
func (r *Records) peerProven(server, domain string, now time.Time) *proof {
	if !r.noIPv6 {
		return nil
	}
	p := r.peers[lookKey{server, domain, IPv6}]
	if p == nil || len(p.at) < 2 || now.Sub(p.at[0]) > ProvenFor || p.at[1].After(now) {
		return nil
	}
	return p
}

// forgetPeers lets go of other servers' looks that no longer prove anything, so
// what's kept stays bounded by what the guard last asked. The caller holds r.mu.
func (r *Records) forgetPeers(now time.Time) {
	for k, p := range r.peers {
		if len(p.at) == 0 || now.Sub(p.at[len(p.at)-1]) > ProvenFor {
			delete(r.peers, k)
		}
	}
}

// Proven says whether a server is shown to serve a domain over family now: its
// last two looks of that family in a row were healthy, at address and with
// paths, and both fall within ProvenFor. at is when the later one was. An IPv4
// look never stands for IPv6: where the control server has no IPv6, no server's
// IPv6 is proven.
func (r *Records) Proven(server, domain string, family Family, address netip.Addr, paths []string) (at time.Time, ok bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.proofs[lookKey{server, domain, family}]
	if family == IPv6 && r.noIPv6 {
		p = r.peerProven(server, domain, now)
	}
	if p == nil || len(p.at) < 2 || p.address != address.Unmap() || p.paths != joinPaths(paths) {
		return time.Time{}, false
	}
	if now.Sub(p.at[0]) > ProvenFor {
		return time.Time{}, false
	}
	return p.at[1], true
}

// joinPaths is a domain's route paths as a set, as Look joins them.
func joinPaths(paths []string) string {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	return strings.Join(slices.Compact(paths), "\n")
}

// ShownAt is when a server was last shown to serve a domain over family, by two
// healthy looks of that family in a row within ProvenFor, for Traffic path; or
// false while it isn't. An IPv4 look never shows IPv6.
func (r *Records) ShownAt(server, domain string, family Family) (time.Time, bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.proofs[lookKey{server, domain, family}]
	if family == IPv6 && r.noIPv6 {
		p = r.peerProven(server, domain, now)
	}
	if p == nil || len(p.at) < 2 || now.Sub(p.at[0]) > ProvenFor {
		return time.Time{}, false
	}
	return p.at[1], true
}

// LookProof is one server's evidence that it serves a domain over one family,
// exactly as its looks had it: the address and the route paths its last healthy
// looks in a row went to, and when each of them finished, at most the last two
// (ADR 0147). Nothing about it is judged here: the fleet guard matches it key by
// key against what a change needs, and judges its age as it decides.
type LookProof struct {
	Server, Domain string
	Family         Family
	Address        netip.Addr
	Paths          []string
	At             []time.Time
}

// Proofs are the evidence the record keeper holds for domain, a copy. Where the
// control server can't reach IPv6, its IPv6 evidence is only other servers'
// looks over IPv6 (PeerLook): an IPv4 look never stands for it.
func (r *Records) Proofs(domain string) []LookProof {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []LookProof
	all := maps.All(r.proofs)
	if r.noIPv6 {
		own := maps.All(r.proofs)
		all = func(yield func(lookKey, *proof) bool) {
			for k, p := range own {
				if k.family != IPv6 && !yield(k, p) {
					return
				}
			}
			for k, p := range r.peers {
				if !yield(k, p) {
					return
				}
			}
		}
	}
	for k, p := range all {
		if !strings.EqualFold(k.domain, domain) {
			continue
		}
		var paths []string
		if p.paths != "" || len(p.at) > 0 {
			paths = strings.Split(p.paths, "\n")
		}
		out = append(out, LookProof{Server: k.server, Domain: k.domain, Family: k.family, Address: p.address, Paths: paths, At: slices.Clone(p.at)})
	}
	slices.SortFunc(out, func(a, b LookProof) int {
		return strings.Compare(a.Server+fmt.Sprint(a.Family), b.Server+fmt.Sprint(b.Family))
	})
	return out
}
