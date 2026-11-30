// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type cloudProxy struct {
	Proxy
	calls [][]string
	set   func([]string)
}

func (p *cloudProxy) SetProxyProtocol(_ context.Context, sources []string) error {
	p.calls = append(p.calls, slices.Clone(sources))
	if p.set != nil {
		p.set(sources)
	}
	return nil
}

func TestCloudEntryValidatesAndCachesTrust(t *testing.T) {
	const marker = "dw-00000000000000000000000000000000"
	proxy := &cloudProxy{}
	m := &Manager{Dir: t.TempDir(), Proxy: proxy}
	for _, trial := range []struct {
		marker string
		config CloudEntry
	}{
		{"wrong", CloudEntry{Sources: []string{"198.51.100.8"}}},
		{marker, CloudEntry{Sources: []string{"invalid"}}},
		{marker, CloudEntry{Floating: "2001:db8::8"}},
		{marker, CloudEntry{Sources: []string{"198.51.100.8", "198.51.100.9", "2001:db8::8"}}},
	} {
		if err := m.ConfigureCloudEntry(t.Context(), trial.marker, trial.config); err == nil {
			t.Errorf("accepted invalid entry: %+v", trial)
		}
	}
	if len(proxy.calls) != 0 {
		t.Fatal("invalid input reached the proxy")
	}
	config := CloudEntry{Sources: []string{"198.51.100.8"}}
	for range 2 {
		if err := m.ConfigureCloudEntry(t.Context(), marker, config); err != nil {
			t.Fatal(err)
		}
	}
	if entries, err := m.cloudEntries(); err != nil || !slices.Equal(entries[marker].Sources, config.Sources) || len(proxy.calls) != 1 {
		t.Fatalf("trust was not cached or idempotent: %+v, %v, calls %v", entries, err, proxy.calls)
	}
	if err := m.ForgetCloudEntries(t.Context()); err != nil {
		t.Fatal(err)
	}
	if entries, err := m.cloudEntries(); err != nil || len(entries) != 0 || len(proxy.calls) != 2 || len(proxy.calls[1]) != 0 {
		t.Fatalf("revocation did not clear trust: %+v, %v, calls %v", entries, err, proxy.calls)
	}
}

func TestCloudEntryUndoesAConfigWhenTheCacheWriteFails(t *testing.T) {
	const marker = "dw-00000000000000000000000000000000"
	proxy := &cloudProxy{}
	m := &Manager{Dir: t.TempDir(), Proxy: proxy}
	proxy.set = func(sources []string) {
		if len(sources) != 0 {
			if err := os.Mkdir(filepath.Join(m.Dir, cloudEntryFile), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	configs := []bool{}
	m.cloudAddress = func(_ context.Context, ip string, add, _ bool) (bool, error) {
		if ip != "198.51.100.9" {
			t.Errorf("unexpected address %s", ip)
		}
		configs = append(configs, add)
		return true, nil
	}
	if err := m.ConfigureCloudEntry(t.Context(), marker, CloudEntry{Sources: []string{"198.51.100.8"}, Floating: "198.51.100.9"}); err == nil {
		t.Fatal("the fake cache write succeeded")
	}
	if len(proxy.calls) != 2 || len(proxy.calls[1]) != 0 || !slices.Equal(configs, []bool{true, false}) {
		t.Fatalf("the listener and address were not both undone: %v, %v", proxy.calls, configs)
	}
}

func TestRunFleetRestoresACachedFloatingAddress(t *testing.T) {
	const marker = "dw-00000000000000000000000000000000"
	m := &Manager{Dir: t.TempDir(), cloudAddress: func(context.Context, string, bool, bool) (bool, error) { return true, nil }}
	if err := m.ConfigureCloudEntry(t.Context(), marker, CloudEntry{Floating: "198.51.100.9"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var restored bool
	restarted := &Manager{Dir: m.Dir, cloudAddress: func(_ context.Context, ip string, add, owned bool) (bool, error) {
		restored = ip == "198.51.100.9" && add && owned
		cancel()
		return true, nil
	}}
	restarted.RunFleet(ctx)
	if !restored {
		t.Fatal("fleet startup did not restore the floating IP")
	}
}
