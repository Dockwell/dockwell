// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"testing"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestTestAddressUsesAPublicWayIn(t *testing.T) {
	tests := []struct {
		name    string
		network *dockwellv1.ServerNetwork
		want    string
	}{
		{"IPv4 first", &dockwellv1.ServerNetwork{
			Ipv4: &dockwellv1.PublicAddress{Address: "203.0.113.10"},
			Ipv6: &dockwellv1.PublicAddress{Address: "2001:db8::10"},
		}, "shop.203-0-113-10.sslip.io"},
		{"IPv6 when IPv4 is egress", &dockwellv1.ServerNetwork{
			Ipv4: &dockwellv1.PublicAddress{Address: "203.0.113.10", Unproven: true},
			Ipv6: &dockwellv1.PublicAddress{Address: "2001:db8::10"},
		}, "shop.2001-db8--10.sslip.io"},
		{"IPv6 trailing zeros", &dockwellv1.ServerNetwork{
			Ipv6: &dockwellv1.PublicAddress{Address: "2001:db8:1::"},
		}, "shop.2001-db8-1--0.sslip.io"},
		{"unknown", nil, ""},
		{"private", &dockwellv1.ServerNetwork{Ipv4: &dockwellv1.PublicAddress{Address: "10.0.0.1"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := testAddress("shop", tt.network)
			if got != tt.want || (err == nil) != (tt.want != "") {
				t.Fatalf("test address = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
