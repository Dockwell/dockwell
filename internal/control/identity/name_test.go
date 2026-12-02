// SPDX-License-Identifier: AGPL-3.0-only

package identity

import (
	"strings"
	"testing"
)

// Every name a joining server is given is one a rename may give, and a rename
// takes no name a join couldn't make (ADR 0128).
func TestARenameFollowsTheRulesOfAJoin(t *testing.T) {
	for _, host := range []string{"web-1", "Web_1.example.com", "--x--", "", "über", strings.Repeat("a", 80), "a.b", "db--1"} {
		name := ServerName(host)
		if got, err := CheckServerName(name); err != nil || got != name {
			t.Errorf("%q joins as %q, which a rename reads as %q, %v", host, name, got, err)
		}
	}
	for _, c := range []struct{ given, want string }{
		{"\tWeb-2 ", "web-2"},
		{"0", "0"},
		{strings.Repeat("z", 63), strings.Repeat("z", 63)},
	} {
		if got, err := CheckServerName(c.given); err != nil || got != c.want {
			t.Errorf("%q reads as %q, %v; want %q", c.given, got, err, c.want)
		}
	}
	for _, bad := range []string{"", " ", "web_1", "web.1", "-web", "web-", "we--b", "wéb", strings.Repeat("z", 64)} {
		if got, err := CheckServerName(bad); err == nil {
			t.Errorf("%q reads as %q", bad, got)
		}
	}
}
