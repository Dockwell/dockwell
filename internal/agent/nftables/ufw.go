// SPDX-License-Identifier: AGPL-3.0-only

package nftables

import (
	"fmt"
	"strings"
)

// UFW is the verified nft translation of ufw's live IPv4 and IPv6 filter
// pipelines. Chains contain only rules from the agent's local evidence.
type UFW struct {
	Evidence string
	Files    string
	Chains   []UFWChain
	Imported []string
}

// UFWChain is one chain of the verified ufw replacement.
type UFWChain struct {
	Name string
	// Hook and Family are set on the original base chains. Each gets a
	// family-specific dispatch from the corresponding inet hook.
	Hook   string
	Family string
	Policy string
	Lines  []string
	User   bool
}

func (t Table) ufwScript(b *strings.Builder) {
	for _, chain := range t.UFW.Chains {
		fmt.Fprintf(b, "\tchain %s {\n", chain.Name)
		for _, line := range chain.Lines {
			fmt.Fprintf(b, "\t\t%s\n", line)
		}
		if chain.User {
			t.Pins = nil
			t.rules(b, inputMatch, false, false)
		}
		if chain.Policy == "DROP" {
			b.WriteString("\t\tdrop\n")
		}
		b.WriteString("\t}\n")
	}
	for _, hook := range []string{"input", "output", "forward"} {
		fmt.Fprintf(b, "\tchain %s {\n\t\ttype filter hook %s priority filter; policy accept;\n", hook, hook)
		if hook == "forward" {
			// The default Docker bridge may appear before the agent reads the
			// Engine's networks. No other interface gets a name-based exception.
			b.WriteString("\t\tiifname \"docker0\" meta iifkind \"bridge\" accept\n\t\toifname \"docker0\" meta oifkind \"bridge\" accept\n")
			if set := t.dockerSet(); set != "" {
				fmt.Fprintf(b, "\t\tiifname %s meta iifkind \"bridge\" accept\n\t\toifname %s meta oifkind \"bridge\" accept\n", set, set)
			}
		}
		for _, chain := range t.UFW.Chains {
			if chain.Hook == hook {
				fmt.Fprintf(b, "\t\tmeta nfproto %s jump %s\n", chain.Family, chain.Name)
			}
		}
		b.WriteString("\t}\n")
	}
}
