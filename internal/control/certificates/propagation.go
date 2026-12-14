// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
)

// Nameservers waits until every one of a zone's own nameservers answers a record,
// as a CA asks them, not a resolver that may have cached the name's absence.
type Nameservers struct {
	// Within is how long it waits: 2 minutes unless set.
	Within time.Duration
	// Every is how often it asks: every 5 seconds unless set.
	Every time.Duration
	// lookupNS and check are optional test seams; nil uses real DNS queries.
	lookupNS func(ctx context.Context, name string) ([]string, error)
	check    func(ctx context.Context, ns, name, value string) bool
}

// nameserverWaiter waits for a challenge TXT record directly at a zone's
// assigned authoritative nameservers instead of reading NS records from the
// host resolver, which may still cache the retiring provider's nameservers
// during a move's quiet period (ADR 0138, section 8, part d1).
type nameserverWaiter interface {
	WaitAt(ctx context.Context, nameservers []string, name, value string) error
}

// Wait asks each nameserver of the zone that holds name for its TXT records until
// every one has value.
func (n Nameservers) Wait(ctx context.Context, name, value string) error {
	within := n.Within
	if within == 0 {
		within = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	lookup := nameserversOf
	if n.lookupNS != nil {
		lookup = n.lookupNS
	}
	servers, err := lookup(ctx, name)
	if err != nil {
		return err
	}
	return n.waitServers(ctx, within, servers, name, value)
}

// WaitAt asks each listed authoritative nameserver directly for name's TXT
// records until every one answers value (ADR 0138, section 8, part d1).
func (n Nameservers) WaitAt(ctx context.Context, nameservers []string, name, value string) error {
	if len(nameservers) == 0 {
		return n.Wait(ctx, name, value)
	}
	within := n.Within
	if within == 0 {
		within = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	return n.waitServers(ctx, within, nameservers, name, value)
}

func (n Nameservers) waitServers(ctx context.Context, within time.Duration, servers []string, name, value string) error {
	every := n.Every
	if every == 0 {
		every = 5 * time.Second
	}
	check := answers
	if n.check != nil {
		check = n.check
	}
	pending := slices.Clone(servers)
	for {
		pending = slices.DeleteFunc(pending, func(ns string) bool { return check(ctx, ns, name, value) })
		if len(pending) == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the zone's nameservers %s didn't answer %s's challenge record within %s; check the DNS provider's zone", strings.Join(pending, ", "), name, within)
		case <-time.After(every):
		}
	}
}

// nameserversOf are the nameservers of the zone that holds name: the first of name
// and the names above it that has NS records.
func nameserversOf(ctx context.Context, name string) ([]string, error) {
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	for i := range len(labels) - 1 {
		candidate := strings.Join(labels[i:], ".")
		ns, err := net.DefaultResolver.LookupNS(ctx, candidate)
		if err == nil && len(ns) > 0 {
			out := make([]string, 0, len(ns))
			for _, n := range ns {
				out = append(out, strings.TrimSuffix(n.Host, "."))
			}
			slices.Sort(out)
			return out, nil
		}
	}
	return nil, errors.New("no nameservers answer for " + name)
}

// answers says whether nameserver ns has value among name's TXT records.
func answers(ctx context.Context, ns, name, value string) bool {
	addrs, err := net.DefaultResolver.LookupHost(ctx, ns)
	if err != nil || len(addrs) == 0 {
		return false
	}
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort(addrs[0], "53"))
	}}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	txts, err := r.LookupTXT(ctx, name)
	return err == nil && slices.Contains(txts, value)
}
