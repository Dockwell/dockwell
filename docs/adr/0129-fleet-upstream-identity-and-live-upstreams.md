# 0129. Fleet upstream identity and live upstreams

- Status: Proposed
- Date: 2026-12-02
- Issues: [#987](https://github.com/Dockwell/dockwell/issues/987), [#986](https://github.com/Dockwell/dockwell/issues/986)

## Context

[ADR 0120](0120-fleet-ingress.md) keeps the last remote replica list when the control plane is away. Docker can assign an old replica's address to a different container while that list is still in use. A TCP probe confirms a listener, with a gap between the probe and the request. Replacing the Caddy config also closes client connections across the whole ingress when replicas change.

## Decision

### Direct addresses

Each fleet service has a stable slot, shown when you plan the domain. A server's highest mesh /26 supplies the addresses for those slots. Current bridge leases take precedence. New mesh bridge allocations reserve the last /26. A server outside the mesh uses the final /26 in the existing local link range. New link allocations skip its eight /29s, and the agent checks Docker's existing networks before it uses the range. Off-mesh addresses are for local ingress only. Placement candidates reserve the range before they start replicas. Caddy can select a local fleet address after the kernel reserves it. A peer's fleet path through the firewall is refused when its destination belongs to an existing Docker subnet.

The service keeps its slot after its final fleet route is removed. An ingress that was away might still have the old configuration, so the slot cannot go to another service. The first slice supports 62 stable service slots. The leases and the upgrade state travel with the control plane's store and its backups.

The agent adds the address as a /32 to loopback in the running container's network namespace. It checks the managed service, full container ID, PID and start time around namespace entry. The host installs a link-scoped route and a permanent neighbor entry through the container's Docker bridge. An unreachable route covers the reserved range. On Docker events and the periodic check, the agent restores the address to the next running container for that service and uses the new neighbor. Until it stamps the new namespace, the address does not reach the app. Reuse of its Docker address by an unrelated workload leaves the fleet address untouched.

Caddy opens the original application port directly. The agent's exit leaves kernel routes, address assignments and Caddy's files available. The forwarding restrictions in [ADR 0117](0117-a-private-network-between-servers.md) use the fleet address with the reviewed receiving bridge. [ADR 0121](0121-private-service-names-relay-and-key-rotation.md) and [ADR 0127](0127-paths-for-the-private-network.md) continue to govern the inner network. Isolation assumes the normal Docker bridge trust boundary. A workload with raw layer 2 access to a replica's bridge can try to forge a neighbor, as it can for other bridge destinations. Pinning the neighbor to the veth is a follow-up.

An app that binds only its Docker address needs to bind the fleet address or use a wildcard listener. The agent checks namespace and route privileges in a scratch namespace before advertising support. A conflicting bridge lease or unusable endpoint is reported by the receiving server.

### Serving files

Stock Caddy uses stable candidate addresses from the service's placement or pool. A local Caddy listener checks a serving file for a route and upstream. The file matcher checks the active probe's target header, with a 500 ms interval and 400 ms timeout. The agent publishes an empty file to allow each selected upstream. Caddy checks the files from its read-only bootstrap mount and can restart and serve from them while the agent is away.

The candidate list and visitor rules determine the file group. The agent stages new groups before loading a new config. The previous config keeps its old group if Caddy refuses the load. When a serving set changes completely, the new files are visible for an entire health check before the previous files are removed. Replica, drain and health changes update files. A route or candidate placement change can reload. Caddy continues to choose least connections or the sticky cookie from the serving set. The agent retains region and passive failure decisions.

### Drain

The controller withdraws the replica's file on each connected ingress, waits for acknowledgement and gives Caddy a full health check period to observe the withdrawal. The receiving kernel then rejects new TCP connections to the fleet address and app port. The agent reads matching TCP sockets in the replica namespace on each poll. Two fresh empty readings, at least 100 ms apart, let the normal rollout stop the replica. At the drain bound the controller logs sockets' peer addresses and the known mesh ingress names.

Caddy keeps client connections, including upgrades and uploads. Fleet upstream connections are per request. The spike confirmed that withdrawing a file lets a 3 s idle timeout expire, and that a Caddy with a stale serving file can keep sending POSTs over an established connection indefinitely despite that timeout. Per-request upstream connections let the kernel's new-connection fence take effect at a disconnected ingress. A refused dial can retry before the request body is sent.

### Upgrade

The controller keeps existing address-only lists and DNS eligibility until the direct addresses have been verified. During a mixed upgrade, capable pairs can try the fleet address while the old path remains available. A route retains its working address-only candidates if either side lacks support or the direct probe fails. Cutover requires capable agents throughout the placement pool and a selected fleet address at every ingress. Each ingress verifies all the replica addresses it can reach, with the off-mesh case using its local address. Then the control plane records the transition in Activity and durably withdraws address-only upstreams for that service. Traffic path names replica agents that need updating and reports stamp or probe problems. First contact with a capable agent reconciles the full target set, including an empty set.

## Alternatives

The first implementation used mTLS through an agent at each end and SRV lookups from Caddy to the ingress agent. It authenticated an endpoint strongly, but tied every stream and cache refresh to running agents. A process outage could take down Caddy traffic. An agent health check alone would also leave a gap between probe and dial. Per-replica namespace addresses and Caddy's file checks keep both away from visitor traffic.

Caddy admin PATCH still replaces the HTTP app and can close idle client connections. SRV and A sources need a resolver at refresh time. Caddy's stock active health checks can read persistent files through its own local listener.

## Numbers

Agent Hello uses 570 for `fleet_address`. `PutFleetCall.targets` is 4, `FleetRoute` uses 8 to 10, `FleetUpstream` uses 5 and 6, `FleetStatusResult.targets` is 4, `FleetUpstreamStatus` uses 10 to 12, and `MeshIngress.docker_address` is 4. New target and target status messages number from 1. `FleetTargetStatus.peer_addresses` is 8. `RouteFleet.address_slot` is 4 and `TrafficReplica.fleet_address_problem` is 9. Migration 0070 stores address leases. The existing RPCs carry these fields.
