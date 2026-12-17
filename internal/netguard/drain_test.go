// SPDX-License-Identifier: AGPL-3.0-only

package netguard

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestDrainPolicy(t *testing.T) {
	source := func(cidr string) func(context.Context) ([]netip.Prefix, error) {
		return func(context.Context) ([]netip.Prefix, error) { return []netip.Prefix{netip.MustParsePrefix(cidr)}, nil }
	}
	p := DrainPolicy{Local: source("192.168.1.2/32"), Docker: source("172.20.0.0/16"), Mesh: source("10.22.0.0/16"), Control: source("192.0.2.4/32")}
	for _, private := range []bool{false, true} {
		opts, err := p.Options(t.Context(), private)
		if err != nil {
			t.Fatal(err)
		}
		for _, ip := range []string{"127.0.0.1", "::1", "169.254.169.254", "fd00:ec2::254", "100.100.100.200", "192.168.1.2", "172.20.9.4", "10.22.0.31", "10.233.0.2", "192.0.2.4"} {
			if ForbiddenAtDial(netip.MustParseAddr(ip), opts) == "" {
				t.Errorf("permitted %s", ip)
			}
		}
		if (ForbiddenAtDial(netip.MustParseAddr("192.168.1.3"), opts) == "") != private {
			t.Error("private approval ignored")
		}
	}
	p.Mesh = source("192.168.1.3/32")
	opts, err := p.Options(t.Context(), true)
	if err != nil || ForbiddenAtDial(netip.MustParseAddr("192.168.1.3"), opts) == "" {
		t.Fatal("new mesh missing")
	}
	p.Docker = func(context.Context) ([]netip.Prefix, error) { return nil, errors.New("unavailable") }
	if _, err = p.Dialer(true)(t.Context(), "tcp", "192.0.2.1:443"); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}
