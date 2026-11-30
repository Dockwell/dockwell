// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/resource"
)

const cloudEntryFile = "cloud-entry.json"

// ForgetCloudEntries removes all provider listener settings on revocation.
func (m *Manager) ForgetCloudEntries(ctx context.Context) error {
	entries, err := m.cloudEntries()
	if err != nil {
		return err
	}
	for marker := range entries {
		err = errors.Join(err, m.ConfigureCloudEntry(ctx, marker, CloudEntry{}))
	}
	return err
}

// CloudEntry is the per-entry configuration held by an agent on disk.
type CloudEntry struct {
	Sources  []string `json:"sources,omitempty"`
	Floating string   `json:"floating,omitempty"`
}

// ConfigureCloudEntry changes one entry, keeping what other entries need.
func (m *Manager) ConfigureCloudEntry(ctx context.Context, id string, entry CloudEntry) error {
	if len(id) != 35 || !strings.HasPrefix(id, "dw-") {
		return errors.New("the cloud entry ownership marker is invalid")
	}
	if len(entry.Sources) > 2 {
		return errors.New("an entry can trust at most two load balancer addresses")
	}
	for _, raw := range append(slices.Clone(entry.Sources), entry.Floating) {
		if raw == "" {
			continue
		}
		ip, err := netip.ParseAddr(raw)
		if err != nil || !resource.IsPublicAddress(ip) || raw == entry.Floating && !ip.Is4() {
			return errors.New("the cloud entry needs public source addresses and a public IPv4 floating address")
		}
	}
	if err := m.mu.lock(ctx); err != nil {
		return err
	}
	defer m.mu.unlock()
	entries, err := m.cloudEntries()
	if err != nil {
		return err
	}
	was, found := entries[id]
	if found && slices.Equal(was.Sources, entry.Sources) && was.Floating == entry.Floating && entry.Floating == "" {
		return nil
	}
	if !found && len(entry.Sources) == 0 && entry.Floating == "" {
		return nil
	}
	before := maps.Clone(entries)
	if len(entry.Sources) == 0 && entry.Floating == "" {
		delete(entries, id)
	} else {
		entries[id] = entry
	}
	undo, err := m.applyCloudEntries(ctx, before, entries)
	recoverChanges := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return undo(cleanup)
	}
	if err != nil {
		return errors.Join(err, recoverChanges())
	}
	raw, err := json.Marshal(entries)
	if err == nil {
		err = os.MkdirAll(m.Dir, 0o700)
	}
	if err == nil {
		err = writeDurably(filepath.Join(m.Dir, cloudEntryFile), raw)
	}
	if err != nil {
		return errors.Join(err, recoverChanges())
	}
	return nil
}

func (m *Manager) cloudEntries() (map[string]CloudEntry, error) {
	out := map[string]CloudEntry{}
	b, err := os.ReadFile(filepath.Join(m.Dir, cloudEntryFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return out, nil
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &out); err != nil {
			return nil, err
		}
		if out == nil {
			return nil, errors.New("the cached cloud entry configuration is empty")
		}
		return out, nil
	}
}

func cloudAddresses(entries map[string]CloudEntry) (sources, floating []string) {
	for _, e := range entries {
		sources = append(sources, e.Sources...)
		if e.Floating != "" {
			floating = append(floating, e.Floating)
		}
	}
	slices.Sort(sources)
	slices.Sort(floating)
	return slices.Compact(sources), slices.Compact(floating)
}

func (m *Manager) applyCloudEntries(ctx context.Context, before, after map[string]CloudEntry) (func(context.Context) error, error) {
	var revert []func(context.Context) error
	undo := func(ctx context.Context) error {
		var err error
		for _, action := range slices.Backward(revert) {
			err = errors.Join(err, action(ctx))
		}
		return err
	}
	wasProxy, wasIPs := cloudAddresses(before)
	proxy, ips := cloudAddresses(after)
	for _, ip := range ips {
		changed, err := m.changeCloudAddress(ctx, ip, true, slices.Contains(wasIPs, ip))
		if err != nil {
			return undo, err
		}
		if changed && !slices.Contains(wasIPs, ip) {
			revert = append(revert, func(ctx context.Context) error {
				_, err := m.changeCloudAddress(ctx, ip, false, true)
				return err
			})
		}
	}
	if !slices.Equal(wasProxy, proxy) {
		c, ok := m.Proxy.(interface {
			SetProxyProtocol(context.Context, []string) error
		})
		if !ok {
			return undo, errors.New("the ingress proxy cannot accept PROXY protocol from the load balancer")
		}
		revert = append(revert, func(ctx context.Context) error { return c.SetProxyProtocol(ctx, wasProxy) })
		if err := c.SetProxyProtocol(ctx, proxy); err != nil {
			return undo, err
		}
	}
	for _, ip := range wasIPs {
		if slices.Contains(ips, ip) {
			continue
		}
		changed, err := m.changeCloudAddress(ctx, ip, false, true)
		if err != nil {
			return undo, err
		}
		if changed {
			revert = append(revert, func(ctx context.Context) error {
				_, err := m.changeCloudAddress(ctx, ip, true, true)
				return err
			})
		}
	}
	return undo, nil
}

func (m *Manager) changeCloudAddress(ctx context.Context, ip string, add, owned bool) (bool, error) {
	if m.cloudAddress != nil {
		return m.cloudAddress(ctx, ip, add, owned)
	}
	return loopbackAddress(ctx, ip, add, owned)
}

func (m *Manager) restoreCloudEntries(ctx context.Context) error {
	if err := m.mu.lock(ctx); err != nil {
		return err
	}
	defer m.mu.unlock()
	entries, err := m.cloudEntries()
	if err != nil {
		return err
	}
	sources, addresses := cloudAddresses(entries)
	for _, ip := range addresses {
		_, err := m.changeCloudAddress(ctx, ip, true, true)
		if err != nil {
			return err
		}
	}
	if len(sources) > 0 {
		if proxy, ok := m.Proxy.(interface {
			SetProxyProtocol(context.Context, []string) error
		}); ok {
			return proxy.SetProxyProtocol(ctx, sources)
		}
		return errors.New("the ingress proxy cannot restore the load balancer's source addresses")
	}
	return nil
}

func loopbackAddress(ctx context.Context, ip string, add, owned bool) (bool, error) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !resource.IsPublicAddress(addr) {
		return false, errors.New("the floating address must be public IPv4")
	}
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		return false, fmt.Errorf("read the loopback interface: %w", err)
	}
	addrs, err := lo.Addrs()
	if err != nil {
		return false, err
	}
	cidr := addr.String() + "/32"
	present := slices.ContainsFunc(addrs, func(a net.Addr) bool { return a.String() == cidr })
	if add && present && !owned {
		return false, errors.New("the floating address is already configured on loopback outside Dockwell")
	}
	if add == present {
		return false, nil
	}
	verb := "del"
	if add {
		verb = "add"
	}
	if err := exec.CommandContext(ctx, "ip", "address", verb, cidr, "dev", "lo").Run(); err != nil { //nolint:gosec // verb is fixed and cidr is a validated IPv4 host address
		return false, fmt.Errorf("configure the floating address on loopback. Check that iproute2 is installed and the agent has network access: %w", err)
	}
	return true, nil
}
