// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"strings"
	"testing"
)

// A delegation names its nameservers' addresses, so outside tests the reader
// asks only servers on the internet (#1275), and in tests only this machine.
func TestDelegationDialsOnlyInternetNameservers(t *testing.T) {
	for _, tc := range []struct {
		addr, why string
	}{
		{"10.0.0.53:53", "private network"},
		{"192.168.1.1:53", "private network"},
		{"100.64.0.1:53", "private network"},
		{"[fd00::53]:53", "private network"},
		{"127.0.0.1:53", "own address"},
		{"[::1]:53", "own address"},
		{"169.254.169.254:53", "metadata"},
		{"[fe80::1]:53", "link-local"},
		{"0.0.0.0:53", "unspecified"},
		{"ns1.example.com:53", "isn't an address"},
	} {
		err := dialTarget(tc.addr, false)
		if err == nil || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: got %v, want a refusal naming %q", tc.addr, err, tc.why)
		}
	}
	for _, addr := range []string{"1.1.1.1:53", "8.8.8.8:53", "[2606:4700:4700::1111]:53", "203.0.113.53:53"} {
		if err := dialTarget(addr, false); err != nil && !strings.Contains(err.Error(), "reserved") {
			t.Errorf("%s: got %v, want it asked", addr, err)
		}
	}
	if err := dialTarget("127.0.0.1:53", true); err != nil {
		t.Errorf("a test's loopback server: %v", err)
	}
	if err := dialTarget("1.1.1.1:53", true); err == nil {
		t.Error("a test reached a public resolver")
	}
}
