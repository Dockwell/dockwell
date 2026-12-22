// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"golang.org/x/net/dns/dnsmessage"
)

func addressTTLs(msg dnsmessage.Message, host string, typ dnsmessage.Type) map[string]uint32 {
	out := map[string]uint32{}
	for i := range msg.Answers {
		rr := &msg.Answers[i]
		if rr.Header.Type != typ || !strings.EqualFold(rr.Header.Name.String(), host+".") {
			continue
		}
		var ip netip.Addr
		switch a := rr.Body.(type) {
		case *dnsmessage.AResource:
			ip = netip.AddrFrom4(a.A)
		case *dnsmessage.AAAAResource:
			ip = netip.AddrFrom16(a.AAAA)
		default:
			continue
		}
		out[ip.String()] = max(out[ip.String()], rr.Header.TTL)
	}
	return out
}

// The fake and the HTTP stand-in key recursive answers by resolver endpoint,
// just as they key authoritative answers by nameserver.
func resolverAnswer(ctx context.Context, r DelegationReader, server, name, typ string) (AuthoritativeAnswer, error) {
	if _, ok := r.(*PublicDelegationReader); !ok {
		return r.AuthoritativeLookup(ctx, server, name, typ)
	}
	q := dnsmessage.TypeA
	if typ == "AAAA" {
		q = dnsmessage.TypeAAAA
	}
	ctx, cancel := context.WithTimeout(ctx, DelegationQueryTimeout)
	defer cancel()
	msg, err := exchangeDNS(ctx, server, name, q, true)
	if err != nil {
		return AuthoritativeAnswer{}, err
	}
	return AuthoritativeAnswer{Addresses: extractAddresses(msg, name, q), TTLs: addressTTLs(msg, name, q), RCode: int(msg.RCode)}, nil
}

// ReadOwnerDNS keeps positive sightings even during a split, so they can
// interrupt a departure wait. Only an agreed answer can prove absence.
func ReadOwnerDNS(ctx context.Context, r DelegationReader, name string) (map[string]uint32, bool) {
	a := ReadOwnerAnswer(ctx, r, name)
	return a.Seen, a.Conclusive
}

// OwnerAnswer is one reading of a name whose records its owner keeps: every
// address seen, a public resolver's cached one among them, with the largest TTL
// seen; those the zone's own nameservers answered; and whether the reading was
// conclusive.
type OwnerAnswer struct {
	Seen          map[string]uint32
	Authoritative map[string]bool
	Conclusive    bool
}

// ReadOwnerAnswer reads as ReadOwnerDNS does, and says which addresses the zone's
// own nameservers answered: a resolver's cached sighting counts for a departure's
// wait, never as proof that DNS sends visitors to an address (ADR 0147).
func ReadOwnerAnswer(ctx context.Context, r DelegationReader, name string) OwnerAnswer {
	seen := map[string]uint32{}
	authoritative := map[string]bool{}
	ctx, cancel := context.WithTimeout(WithNameserverCache(ctx), 2*DelegationOverallTimeout)
	defer cancel()
	var ns []string
	for zone := name; strings.Contains(zone, "."); {
		d, err := r.Delegation(ctx, zone)
		if err != nil || d.State == DelegationSplit || d.ParentState == DelegationSplit {
			return OwnerAnswer{Seen: seen, Authoritative: authoritative}
		}
		if d.State == DelegationAgreed {
			ns = NormalizeNameservers(d.Nameservers)
			if d.ParentState == DelegationAgreed && !SameNameserverSet(ns, d.ParentNameservers) {
				return OwnerAnswer{Seen: seen, Authoritative: authoritative}
			}
			break
		}
		_, zone, _ = strings.Cut(zone, ".")
	}
	if len(ns) == 0 || len(ns) > 64 {
		return OwnerAnswer{Seen: seen, Authoritative: authoritative}
	}
	resolvers := DefaultPublicResolvers
	if p, ok := r.(*PublicDelegationReader); ok {
		resolvers = p.resolvers()
	}
	conclusive := true
	for _, typ := range []string{"A", "AAAA"} {
		var wg sync.WaitGroup
		var mu sync.Mutex
		var first []string
		have := false
		for i, server := range slices.Concat(ns, resolvers) {
			wg.Go(func() {
				auth := i < len(ns)
				var a AuthoritativeAnswer
				var err error
				if auth {
					a, err = r.AuthoritativeLookup(ctx, server, name, typ)
				} else {
					a, err = resolverAnswer(ctx, r, server, name, typ)
				}
				mu.Lock()
				defer mu.Unlock()
				if err != nil || auth && !a.Authoritative || a.RCode != 0 && a.RCode != int(dnsmessage.RCodeNameError) {
					if auth {
						conclusive = false
					}
					return
				}
				var ips []string
				if a.RCode == 0 {
					for _, v := range a.Addresses {
						ip, err := netip.ParseAddr(v)
						if err != nil || ip.Zone() != "" || ip.Is4() != (typ == "A") {
							if auth {
								conclusive = false
							}
							continue
						}
						ttl := a.TTLs[v]
						if auth || ttl > 0 {
							key := ip.Unmap().String()
							seen[key] = max(seen[key], ttl)
							if auth {
								authoritative[key] = true
							}
							ips = append(ips, key)
						}
					}
				}
				if auth {
					slices.Sort(ips)
					ips = slices.Compact(ips)
					if have && !slices.Equal(first, ips) {
						conclusive = false
					}
					first, have = ips, true
				}
			})
		}
		wg.Wait()
	}
	return OwnerAnswer{Seen: seen, Authoritative: authoritative, Conclusive: conclusive}
}
