# Server firewall

Each server's **Firewall** page lets you review and apply inbound rules, manage Fail2ban, and inspect rules from other tools on the host ([ADR 0052](adr/0052-a-servers-firewall-ssh-and-fail2ban.md)).

## How rules apply

Dockwell keeps its own nftables table (`inet dockwell`) and applies rules in a fixed order: always-allowed traffic (open connections, loopback, required ICMP and SSH pins), then allow rules, then deny rules, and finally the optional deny-everything-else policy. By default, inbound traffic stays open until you turn on deny everything else or add a deny rule.

Every firewall change is reviewed as a plan and guarded by a 60 s confirmation timer. After applying, test your access (for example, a new SSH login or a new tab on the panel's domain) and choose **Keep**. If you do not confirm in time, the agent rolls the table back to its last confirmed state on its own.

## Blocking an address on every port

An address rule with no port applies to every port for TCP, UDP or all protocols, and must name at least one source address or range. A deny rule cannot include the address you are currently connecting from, and covering an address with an open SSH session is flagged in the plan for confirmation.

On the control server, a TCP or all-protocol deny on every port keeps the control server's configured public ports open:

- outward-facing listeners configured for the control server;
- the panel's HTTPS port behind a proxy;
- the advertised agent port.

Ports bound only to loopback are not excepted. Both the reviewed plan and the rule's row in the **Firewall** table name those ports and state that the control plane and every website served on them stay reachable from those addresses. The excepted ports come only from the control server's configuration, are recorded with the reviewed rule, and take effect on a configuration change only through a new plan.

If a panel proxy or advertised agent port changes before you apply the rule, Dockwell refuses any plan that would block the new port. Review a new plan to include it.

When the control server's configured public ports change later (including on rules waiting to apply, or on a rule left on a former control server after moving the control plane), the rule's row shows **Kept-open ports out of date**, lists the current and recorded ports, and offers **Update the rule** to anyone who can plan firewall changes on that server. The update plan states which ports start or stop staying open, warns if updating the rule will close a port to the blocked addresses (noting that you can add an allow rule for any port you want to keep open), and still runs the lockout guard.

## Multi-step firewall changes

When a plan makes several firewall edits on a server at once (such as importing rules or adding and removing rules in one change), Dockwell checks SSH and control-plane access after each step in the order the server applies them.

- If the original order would cut off access partway through, Dockwell moves widening edits earlier so access stays open across every step, and states that in the plan.
- If no order keeps access safe, Dockwell refuses the change at plan time and names the step that blocks it.

## Taking over an existing ufw firewall

On a server running systemd with an active allow-only `ufw` policy (default incoming deny or reject, outgoing allow, no routed rules, and only allow rules Dockwell's model can express), the **Firewall** page offers **Take these over** ([ADR 0131](adr/0131-preserving-ufw-policy-during-takeover.md)).

The plan merges ufw's IPv4 and IPv6 pairs, installs a boot unit so the kept filter loads before networking and Docker, and disables ufw without uninstalling it or deleting its files. **Undo** restores ufw after checking that SSH and control-plane access remain reachable. Rulesets with unsupported rules stay read-only, naming the first rule or setting that blocks takeover.

An imported ufw policy filters traffic to the server itself, not ports Docker publishes to containers.

## Limits

- Dockwell's table can close a port another firewall leaves open, but cannot open a port that `ufw`, `firewalld` or another firewall tool closes.
- Some container paths bypass host NAT filtering and are called out in the plan: Docker's `routed` and `nat-unprotected` modes, IPv6 published without NAT, and `macvlan` or `ipvlan` networks.
- If a confirmed rule locks you out and you have console access on the server, run `sudo dockwell firewall off` as root to turn Dockwell's table off until you apply a new plan from the panel.
