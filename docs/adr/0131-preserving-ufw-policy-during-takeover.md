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

Dockwell continues to show ufw as an independent firewall until the live
checks and cutover are implemented. This record allocates no protocol numbers.

## Allow-only first slice

[Issue #1070](https://github.com/Dockwell/dockwell/issues/1070) tracks the
first slice. Admit only host-input TCP and UDP port allows with equivalent
address, interface and IP-family matches. Check the live IPv4 and IPv6
rules against the installed package's stock before and after chains, with
IPv6 coverage matching ufw's configuration. Require inbound deny, outgoing
allow and routed deny or disabled. An allow-only sequence has the same
result in any order. Check that the replacement preserves stock exceptions
such as mDNS and UPnP and leaves existing Docker-published ports and routed
traffic with the same policy. Refuse on any difference, naming the rule,
exception or path that cannot be kept, and use the cutover proof above.

For a later slice, extend `dockwell.resource.v1alpha1.FirewallRule` with
explicit host-input scope and an evaluation priority. Use those fields to
preserve ufw's first-match order for allows and denies without applying
host-input rules to Docker forwarding. Keep the same live checks for
defaults and stock exceptions.
