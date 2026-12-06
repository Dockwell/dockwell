// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"context"
	"net"
	"net/netip"
	"strings"
)

// envTestDNS names what a test resolves, as "panel.example.com=192.0.2.10,...":
// a test asks no DNS server beyond the machine it runs on.
const envTestDNS = "DOCKWELL_TEST_DNS"

// resolverFor looks names up as the control plane does: the system's resolver,
// and in a test only the stand-ins DOCKWELL_TEST_DNS names.
func resolverFor(getenv func(string) string) func(context.Context, string) ([]netip.Addr, error) {
	if !isSet(getenv(envTest)) {
		return func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	names := map[string][]netip.Addr{}
	for _, pair := range strings.Split(getenv(envTestDNS), ",") {
		name, addr, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if a, err := netip.ParseAddr(addr); ok && err == nil {
			names[name] = append(names[name], a)
		}
	}
	return func(_ context.Context, host string) ([]netip.Addr, error) {
		if a, ok := names[host]; ok {
			return a, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
}
