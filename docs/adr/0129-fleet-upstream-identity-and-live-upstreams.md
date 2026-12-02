# 0129. Fleet upstream identity and live upstreams

- Status: Proposed
- Date: 2026-12-02
- Issues: [#987](https://github.com/Dockwell/dockwell/issues/987), [#986](https://github.com/Dockwell/dockwell/issues/986)

## Context

Visitor sign-in and rate-limit checks already depend on the ingress agent. [Issue #1017](https://github.com/Dockwell/dockwell/issues/1017) tracks both paths.

[ADR 0120](0120-fleet-ingress.md) keeps the last remote replica list when the control plane is away. Docker can assign an old replica's address to a different container while that list is still in use. A TCP probe confirms a listener, with a gap between the probe and the request. Replacing the Caddy config also closes client connections across the whole ingress when replicas change.

## Decision

### Direct addresses

Each fleet service has a stable slot. A draft previews a slot without taking a lease. The revision transaction reserves the reviewed slot and refuses a stale collision before any agent makes changes. A server's highest mesh /26 supplies the addresses for those slots. Current bridge leases take precedence. New mesh bridge allocations reserve the last /26. A server outside the mesh uses the final /26 in the existing local link range. New link allocations skip its eight /29s. Explicit Dockwell bridge pools also exclude it. The agent checks Docker IPAM, host routes in every IPv4 table, and policy rules on each reconciliation. An overlapping Tailscale route or earlier policy rule blocks reservation and the agent withdraws its own rule. Off-mesh addresses are for local ingress only. Placement candidates reserve the range before they start replicas. Caddy can select a local fleet address after the kernel reserves it. A peer's fleet path through the firewall is refused when its destination belongs to an existing Docker subnet.

The service keeps its slot after its final fleet route is removed. An ingress that was away might still have the old configuration, so the slot cannot go to another service. The first slice supports 62 stable service slots. The leases and the upgrade state travel with the control plane's store and its backups.

The agent adds the address as a /32 to loopback in the running container's network namespace. It checks the managed service, full container ID, PID and start time around namespace entry. The host installs a link-scoped route and a permanent neighbor entry through the container's Docker bridge. Routing table 24629 holds each /32 and an unreachable route covering the reserved range. A destination-specific rule at priority 10000 selects the table. Dockwell journals the exact routes and rules before creating them and refuses unowned entries in the table. The stamp journal also records the full container ID, namespace inode and device, bridge name and index, and neighbor MAC. A crash or partial failure leaves a pending record to clean up before the next attempt. A bridge handoff removes the old owned neighbor and namespace address. On Docker events and the periodic check, the agent restores the address to the next running container for that service and uses the new neighbor. Until it stamps the new namespace, the address does not reach the app. Reuse of its Docker address by an unrelated workload leaves the fleet address untouched.

Caddy opens the original application port directly. The agent's exit leaves kernel routes, address assignments and Caddy's files available. The forwarding restrictions in [ADR 0117](0117-a-private-network-between-servers.md) use the fleet address with the reviewed receiving bridge. [ADR 0121](0121-private-service-names-relay-and-key-rotation.md) and [ADR 0127](0127-paths-for-the-private-network.md) continue to govern the inner network. Isolation assumes the normal Docker bridge trust boundary. A workload with raw layer 2 access to a replica's bridge can try to forge a neighbor, as it can for other bridge destinations. Pinning the neighbor to the veth is a follow-up.

An app that binds only its Docker address needs to bind the fleet address or use a wildcard listener. The agent checks namespace and route privileges in a scratch namespace before advertising support. A conflicting bridge lease or unusable endpoint is reported by the receiving server.

### Serving files

Stock Caddy uses stable candidate addresses from the service's placement or pool. A local Caddy listener checks a serving file for a route and upstream. The file matcher checks the active probe's target header, with a 500 ms interval and 400 ms timeout. The agent publishes an empty file to allow each selected upstream. Caddy checks the files from its read-only bootstrap mount and can restart and serve from them while the agent is away.

The candidate list and visitor rules determine the file group. The agent stages new groups before loading a new config. The previous config keeps its old group if Caddy refuses the load. When a serving set changes completely, the new files are visible for an entire health check before the previous files are removed. Replica, drain and health changes update files. Candidate addresses come from the declared placement and its pool. A route or candidate placement change can reload. A legacy route carries its previously serving Docker addresses into one staged group and switches them off through files. Changes to assigned Docker IPs and retirement of a legacy pair leave that group intact. Caddy continues to choose least connections or the sticky cookie from the serving set. The agent retains region and passive failure decisions.

An agent restart leaves the installed set in place while the mesh policy is unknown. Docker launches new Caddy containers below a dedicated cgroup parent. The mesh matches that parent across Caddy container restarts, as long as the host stays up. The systemd driver uses the active `dockwellproxy.slice` and the cgroupfs driver uses `/dockwellproxy`. A reviewed fleet route change can recreate a legacy Caddy container under that parent. Caddy retries another loopback health port if its first listener loses the bind race. An already installed listener retains its port.

Each mesh endpoint marks the connection in conntrack when the exact fleet tuple is allowed. After health withdrawal, only those established packets can continue across the mesh. At the receiver the mark also records the admitting bridge's interface index. The keeper removes the admission for new TCP connections, and the agent keeps a withdrawn stamp and its bridge route while the namespace still has matching sockets.

### Drain

A rollout that promises availability first checks for a healthy alternate at each ingress. The controller withdraws the replica's file on connected ingresses, waits for acknowledgement and gives Caddy a full health check period to observe the withdrawal. A last replica in a change that allows downtime also goes through withdrawal and fencing.

The receiving kernel rejects new TCP connections to the fleet address and app port. The replica agent reads the installed rules before and after dumping live TCP sockets in the namespace. The controller requires two empty readings at least 100 ms apart with the same fence witness. If a firewall reload removes the fence, reconciliation reinstalls it with a new witness. At the deadline, the revision fails and leaves the replica running when evidence is missing or sockets remain open. The error says what to check or wait for, and the log names known ingresses holding sockets.

Caddy reuses HTTP upstream connections and closes idle ones after 3 s. The spike observed idle connections close after serving-file withdrawal while another replica handled traffic. A stopped ingress with a stale file can keep a pooled connection busy beyond 3 s, so the idle timeout sets no bound on drain completion. The socket proof covers both active and still-pooled connections. The real-Caddy Docker test reports p95, p99, and new upstream connections per second at 5 ms and 30 ms simulated mesh RTT with the ordinary 2 s keep-alive baseline, the fleet 3 s setting and keep-alive disabled.

### Upgrade

New fleet routes require direct addresses. A legacy route can keep an exact pair from the checkpoint during handoff. Both endpoints must support fleet addresses before the ingress can try one. Once an ingress selects the direct address, it records retirement for that pair. A later direct probe failure cannot make the old Docker address eligible. Changing the replica's Docker address also ends the old pair's eligibility. The remaining legacy pairs appear in Traffic path, where an operator can check agent support and address problems.

A controller restart matches saved replicas by server and fleet address, using the old address for compatibility. It retains direct attachments in declared placement while reports are missing and preserves the receiving bridge metadata. A known unhealthy report, explicit withdrawal, or failing ingress probe can remove a serving file. First contact with a capable agent reconciles the full target set, including an empty set.

## Alternatives

The first implementation used mTLS through an agent at each end and SRV lookups from Caddy to the ingress agent. It authenticated an endpoint strongly, but tied every stream and cache refresh to running agents. A process outage could take down Caddy traffic. An agent health check alone would also leave a gap between probe and dial. Per-replica namespace addresses and Caddy's file checks keep both away from visitor traffic.

Caddy admin PATCH still replaces the HTTP app and can close idle client connections. SRV and A sources need a resolver at refresh time. Caddy's stock active health checks can read persistent files through its own local listener.

## Numbers

Agent Hello uses 570 for `fleet_address`. `PutFleetCall.targets` is 4, `FleetRoute` uses 8 to 10, `FleetUpstream` uses 5 and 6, `FleetStatusResult.targets` is 4, `FleetUpstreamStatus` uses 10 to 12, and `MeshIngress.docker_address` is 4. New target and target status messages number from 1. `FleetTargetStatus.peer_addresses` is 8 and `FleetTargetStatus.fence` is 9. `RouteFleet.address_slot` is 4 and `TrafficReplica.fleet_address_problem` is 9. Migration 0070 stores address leases. The existing RPCs carry these fields.
