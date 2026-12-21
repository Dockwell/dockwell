// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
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
	p := r.proofs[k]
	if !known || !healthy || !address.IsValid() {
		delete(r.proofs, k)
		return
	}
	if p == nil || p.address != address || p.paths != paths {
		p = &proof{address: address, paths: paths}
		r.proofs[k] = p
	}
	p.at = append(p.at, at)
	if len(p.at) > 2 {
		p.at = p.at[len(p.at)-2:]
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
	if family == IPv6 && r.noIPv6 {
		return time.Time{}, false
	}
	p := r.proofs[lookKey{server, domain, family}]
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
	if family == IPv6 && r.noIPv6 {
		return time.Time{}, false
	}
	p := r.proofs[lookKey{server, domain, family}]
	if p == nil || len(p.at) < 2 || now.Sub(p.at[0]) > ProvenFor {
		return time.Time{}, false
	}
	return p.at[1], true
}
