// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"slices"
	"strings"
	"testing"
)

// nft refuses a whole table when one rule matches an address of a family the
// rule excludes, so the probe rules would never load. The privileged tests
// catch it only where nft runs; this one catches it everywhere.
func TestPathRulesMatchOnlyTheFamiliesTheyAllow(t *testing.T) {
	for _, families := range [][]string{{"ipv4"}, {"ipv6"}, {"ipv4", "ipv6"}} {
		rules := pathRules(families, pathLease)
		for line := range strings.SplitSeq(rules, "\n") {
			for family, match := range map[string]string{"ipv4": "ip saddr", "ipv6": "ip6 saddr"} {
				if !strings.Contains(line, match) {
					continue
				}
				if !slices.Contains(families, family) {
					t.Errorf("with %v, a rule matches %s, a family the host doesn't listen on:\n%s", families, match, line)
				}
				if !strings.Contains(line, "meta nfproto "+family+" ") {
					t.Errorf("with %v, a rule matches %s without limiting itself to %s:\n%s", families, match, family, line)
				}
			}
		}
		for _, family := range families {
			set := map[string]string{"ipv4": "@sources4", "ipv6": "@sources6"}[family]
			if !strings.Contains(rules, "update "+set) || !strings.Contains(rules, "!= "+set+" drop") {
				t.Errorf("with %v, %s has no per-source limit", families, family)
			}
		}
	}
}
