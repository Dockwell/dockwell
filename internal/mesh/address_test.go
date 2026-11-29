// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"net/netip"
	"testing"
)

func TestServerAndNetworkRanges(t *testing.T) {
	host, pool, err := Ranges(DefaultOverlay, DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[netip.Prefix]bool{}
	for n := uint32(1); n <= MaxServers; n++ {
		address, block := Server(host, pool, n)
		if seen[address] || seen[block] || !host.Contains(address.Addr()) || !pool.Contains(block.Addr()) {
			t.Fatalf("invalid slot %d: %v, %v", n, address, block)
		}
		seen[address], seen[block] = true, true
		for i := range uint32(1 << (NetworkBits - BlockBits)) {
			slice := Network(block, i)
			if seen[slice] || !block.Contains(slice.Addr()) {
				t.Fatalf("invalid bridge slot %d on %d: %v", i, n, slice)
			}
			seen[slice] = true
		}
	}
	for _, overlay := range []string{"10.112.0.0/24", "10.233.0.0/24", "10.127.255.1/24", "192.0.2.0/24"} {
		if _, _, err := Ranges(overlay, DefaultPool); err == nil {
			t.Errorf("accepted invalid overlay %s", overlay)
		}
	}
}
