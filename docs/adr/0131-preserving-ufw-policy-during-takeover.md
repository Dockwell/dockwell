# 0131. Preserving ufw policy during takeover

- Status: Proposed
- Date: 2026-12-05

## Context

Issue #857 asks Dockwell to take over existing ufw rules in one reviewed
change. [ADR 0052](0052-a-servers-firewall-ssh-and-fail2ban.md) makes Dockwell's
table independent of ufw. Both policy engines can drop the same packet while
they run together. Dockwell only reads ufw's status, which summarizes the
user rules and leaves out the live before and after chains.

For example, ufw can deny a source on port 22 before allowing the same port
from anywhere. Its first match wins. The same pair in Dockwell puts the
allow first. Applying the pair while ufw is active can appear to work, as
ufw still drops the packet. Disabling ufw opens that source to SSH.

Even without overlapping rows, ufw's defaults can drop routed traffic on
interfaces outside Docker. Dockwell's default inbound deny covers input
and Docker's translated ports, with a different set of built-in exceptions.
A plain port deny also has different scope because Dockwell matches original
ports forwarded to Docker. Standard ufw before and after chains can match
traffic by destination multicast groups, connection state and interface.
An unordered import of the status rows loses these distinctions.

## Decision

Keep ufw active until a reviewed plan can prove that the replacement covers
the complete live policy. Admission needs the live IPv4 and IPv6 INPUT,
OUTPUT and FORWARD paths, defaults, ufw's generated and administrator
chains, and the packet paths used by the server's other firewall managers.
Check the same evidence immediately before applying. A refusal identifies
the chain or rule whose order, matches, action or effect is outside the
supported translation.

The replacement needs an ordered host-input representation that does not
extend a host-input rule to Docker's forwarded traffic. Cover any remaining
ufw packet paths and built-in rules with equivalent policy, or refuse the
plan. A proof with ufw still active must check what the Dockwell rules do on
their own, as ufw can mask a weaker replacement.

Install and read back the complete replacement before turning off ufw.
Keep a durable record of the original ufw state and the replacement's
scope. Arm rollback before either step. If switching off ufw fails or
connectivity is lost, restore and prove ufw before removing the replacement.
The same order applies when undoing a kept change. A restart during a
cutover must recover a complete firewall policy before either ruleset is
removed. Reuse ADR 0052's access claim and confirmation. A host test must
prove an existing SSH connection and a fresh authenticated SSH connection
survive the overlap, the switch and a failed switch followed by rollback.

## Consequences

Eligible ufw rulesets can be taken over as one access change. Other rulesets
stay read-only with the first setting, rule or filter path that blocks the
change.

## Allow-only first slice

[Issue #1070](https://github.com/Dockwell/dockwell/issues/1070) tracks the
first slice. Admit only host-input allows the firewall resource can express,
with equivalent protocol, address and IP-family matches. Check the live IPv4 and IPv6
rules against the installed package's stock before and after chains, with
IPv6 coverage matching ufw's configuration. Require inbound deny or reject, outgoing
allow and routed deny or disabled. An allow-only sequence has the same
result in any order. Check that the replacement preserves stock exceptions
such as mDNS and UPnP and leaves existing Docker-published ports and routed
traffic with the same policy. Refuse on any difference, naming the rule,
exception or path that cannot be kept, and use the cutover proof above.

Dockwell compares the live iptables-nft IPv4 and IPv6 filter chains with the
package's stock before and after chains and the saved rules. The translated
filter retains incoming deny or reject, outgoing allow, routed deny and the
stock exceptions. If ufw's IPv6 setting is off, the kernel's loopback-only
IPv6 policy must match. A numeric app profile is imported only when its
displayed selectors agree with both its live and saved rules. The plan uses
host-input `firewall.rule` revisions, with source and destination prefixes and
the port and protocol. An IPv4 and IPv6 pair can share one rule. Source ports,
port ranges, interface matches and per-rule logging still need other model
fields or behavior.

Ordinary Dockwell default deny also filters Docker's translated ports. An ufw
takeover uses the translated ufw host and forwarding paths and gives its
imported rules no effect on Docker forwarding. Docker's iptables backend can
accept a packet through a jump in the shared FORWARD chain ahead of ufw's drop.
An independent filter at the same hook cannot preserve that exception by
adding a second default drop. The first slice refuses shared Docker chains,
other kernel firewall tables and servers with an existing Dockwell firewall
or managed SSH settings. These paths stay active under their current owners.
If Docker starts after takeover, Dockwell leaves forwarding to Docker on
its bridge interfaces. The default `docker0` bridge can appear before the
agent discovers Docker's networks. Other bridges must be identified by the
Docker Engine. Forwarding for Podman, LXD or libvirt installed later stays
blocked under the imported policy. The takeover plan says so before Keep.
Undo preserves Docker's iptables-nft forwarding, NAT and raw tables, or its
independent nftables bridge tables, while restoring ufw. If ufw had IPv6 off and Docker
has since added shared IPv6 filter chains, Undo reports the configuration
and cleanup needed before ufw can restore its IPv6-off state. Unrecognized
shared chains or other firewall managers still block restoration.

The agent checks SSH's actual listeners and whether a new connection can
reach every SSH port. Later edits must retain the imported allowances on
SSH and control-plane ports. Undo checks the saved ufw rules against live
SSH ports and authenticated peers when planning and at Keep. Uninstall
performs that check before restoring ufw.
The last step loads and reads back the replacement.
When you select **Keep**, it checks the live evidence again and disables ufw
with its own tool. The package and its rules stay on disk. The access claim
prevents concurrent Dockwell changes. Before ufw is disabled, Dockwell arms
the timer, records the switch journal, and enables `dockwell-ufw-filter.service`.
The systemd unit loads the saved replacement before `network-pre.target`
independently of the agent. Servers without running systemd keep ufw
read-only. Recovery restores ufw before removing the replacement.
Undo and uninstall verify that the original ufw policy is active before
removing Dockwell's imported table and boot unit. If ufw's saved files were
edited, restore the original files before retrying.

Protocol additions are `FirewallTool.ufw_takeover` (14),
`FirewallPolicy.ufw_evidence` (4), `FirewallRule.destination` (6) and
`Hello.takes_over_ufw` (453). A control plane checks this capability before
sending an ownership change or a destination match to an agent.

For a later slice, extend `dockwell.resource.v1alpha1.FirewallRule` with
explicit host-input scope for rules without a destination and an evaluation
priority. Use those fields to
preserve ufw's first-match order for allows and denies without applying
host-input rules to Docker forwarding. Keep the same live checks for
defaults and stock exceptions.
