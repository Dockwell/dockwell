// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"encoding/json"
	"net/netip"
	"slices"
)

// SetProxyProtocol applies Dockwell's source allowlist before the TLS listener.
// A source outside the list speaks plain HTTP or TLS directly.
func (c *Caddy) SetProxyProtocol(ctx context.Context, sources []string) error {
	prefixes := make([]string, 0, len(sources))
	for _, source := range sources {
		ip, err := netip.ParseAddr(source)
		if err != nil {
			return err
		}
		prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()).String())
	}
	return c.mutateServers(ctx, func(servers map[string]json.RawMessage, generation string) error {
		if err := c.editServers(servers, func(r []json.RawMessage) ([]json.RawMessage, error) { return r, nil }, generation); err != nil {
			return err
		}
		for _, name := range []string{serverName, httpServerName} {
			if raw := servers[name]; len(raw) != 0 {
				next, err := proxyListener(raw, prefixes, name == serverName)
				if err != nil {
					return err
				}
				servers[name] = next
			}
		}
		return nil
	})
}

func proxyListener(raw json.RawMessage, prefixes []string, secure bool) (json.RawMessage, error) {
	var server map[string]json.RawMessage
	if err := json.Unmarshal(raw, &server); err != nil {
		return nil, err
	}
	var wrappers []map[string]any
	if err := unmarshalIf(server["listener_wrappers"], &wrappers); err != nil {
		return nil, err
	}
	wrappers = slices.DeleteFunc(wrappers, func(w map[string]any) bool { return w["wrapper"] == "proxy_protocol" })
	if len(prefixes) > 0 {
		if secure && !slices.ContainsFunc(wrappers, func(w map[string]any) bool { return w["wrapper"] == "tls" }) {
			wrappers = append(wrappers, map[string]any{"wrapper": "tls"})
		}
		wrappers = slices.Insert(wrappers, 0, map[string]any{
			"wrapper": "proxy_protocol", "allow": prefixes, "fallback_policy": "REJECT", "timeout": "2s",
		})
	}
	if len(prefixes) == 0 && len(wrappers) == 1 && wrappers[0]["wrapper"] == "tls" {
		wrappers = wrappers[1:]
	}
	if len(wrappers) == 0 {
		delete(server, "listener_wrappers")
	} else {
		b, err := json.Marshal(wrappers)
		if err != nil {
			return nil, err
		}
		server["listener_wrappers"] = b
	}
	return json.Marshal(server)
}

// proxyPrefixes reads the source allowlist from the managed TLS server, which
// remains in the config even when there are no plain HTTP routes.
func proxyPrefixes(server map[string]json.RawMessage) ([]string, error) {
	var wrappers []struct {
		Wrapper string
		Allow   []string
	}
	if err := unmarshalIf(server["listener_wrappers"], &wrappers); err != nil {
		return nil, err
	}
	for _, w := range wrappers {
		if w.Wrapper == "proxy_protocol" {
			return w.Allow, nil
		}
	}
	return nil, nil
}
