// SPDX-License-Identifier: AGPL-3.0-only

package netguard

import (
	"context"
	"errors"
	"net"
	"net/netip"
)

// DrainPolicy rebuilds exclusions for each new TCP connection. A failed
// inventory is never treated as an empty inventory.
type DrainPolicy struct {
	Local   func(context.Context) ([]netip.Prefix, error)
	Docker  func(context.Context) ([]netip.Prefix, error)
	Mesh    func(context.Context) ([]netip.Prefix, error)
	Control func(context.Context) ([]netip.Prefix, error)
}

// Options verifies all four sources. This also runs before a TLS-only check.
func (p DrainPolicy) Options(ctx context.Context, private bool) (Options, error) {
	o := Options{Private: private, Refuse: []netip.Prefix{netip.MustParsePrefix("10.233.0.0/16")}}
	for i, source := range []func(context.Context) ([]netip.Prefix, error){p.Local, p.Docker, p.Mesh, p.Control} {
		if source == nil {
			return Options{}, ErrForbidden
		}
		list, err := source(ctx)
		if err != nil || (i == 0 || i == 3) && len(list) == 0 {
			return Options{}, errors.Join(ErrForbidden, err)
		}
		for _, prefix := range list {
			if !prefix.IsValid() {
				return Options{}, ErrForbidden
			}
		}
		o.Refuse = append(o.Refuse, list...)
	}
	return o, nil
}

// Dialer is shared by probes and deliveries, including DNS re-resolution.
func (p DrainPolicy) Dialer(private bool) DialFunc {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		o, err := p.Options(ctx, private)
		if err != nil {
			return nil, err
		}
		if Forbidden(address, o) != "" {
			return nil, ErrForbidden
		}
		return Dialer(o)(ctx, network, address)
	}
}

// InterfaceHosts returns host prefixes, never the entire LAN.
func InterfaceHosts(context.Context) ([]netip.Prefix, error) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, a := range addresses {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			return nil, err
		}
		out = append(out, netip.PrefixFrom(p.Addr().Unmap(), p.Addr().Unmap().BitLen()))
	}
	return out, nil
}
