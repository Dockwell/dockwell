# 0129. Fleet upstream identity and live upstreams

- Status: Proposed
- Date: 2026-12-02
- Issues: [#987](https://github.com/Dockwell/dockwell/issues/987), [#986](https://github.com/Dockwell/dockwell/issues/986)

## Context

[ADR 0120](0120-fleet-ingress.md) keeps remote replica addresses through a control-plane outage. Docker can assign a vacated address to a different container while those lists are still in use. A TCP probe confirms a listener at that address. It cannot identify the container, and an address can change owners between a probe and a request. Caddy's full reload also interrupts connections across the server when a replica joins, drains or changes health.

## Decision

### Check the replica on every new connection

The control plane pairs the health report's full Docker container ID with its mesh address and application port. It creates a random credential for that endpoint and sends it to the ingress agents and the agent hosting the replica. The fleet plan and the agents' root-only checkpoints retain the credential across a restart. A replacement container gets its own credential, even if Docker assigns it the same address.

The receiving agent opens a separate TCP port in the expected container's network namespace. It checks Docker's full ID, running instance and address on both sides of opening the namespace. Each accepted connection checks a Linux process descriptor for that instance before it makes the app connection available. The remote endpoint requires a kernel with process descriptors. The listener stays bound to that namespace. After mutual TLS 1.3 proves possession of the endpoint key, the agent opens the application port through the namespace's loopback device. This confines the app connection to the namespace if the mesh attachment disappears. The ingress agent sends request bytes only after the receiving agent acknowledges the connection to the app. The active probe uses the same authenticated dial. There is no address-only remote fallback. A port occupied by an app or another listener blocks the verified endpoint for that replica. The agent tries again while the target remains assigned.

[ADR 0117](0117-a-private-network-between-servers.md) still restricts the WireGuard path at both ends. The path now admits the endpoint's separate transport port, and only the ingress agent originates its connections. A nonzero shift derived from the container ID maps each app port to a separate transport port for that container. The port is a locator. The TLS key proves identity, including if transport ports collide across container IDs. Local service replicas still use the ingress bridge. The discovery, relay and key rotation decisions in [ADR 0121](0121-private-service-names-relay-and-key-rotation.md) and the path selection in ADR 0127 continue to apply to the inner network.

An updated agent discards address-only remote entries, including after a restart. An updated control plane drops the legacy paths it reads from disk and sends current lists to agents that announce the new capability. While you upgrade a mixed fleet, servers that still run the earlier agent need that update to resume remote balancing from the new control plane.

We considered binding an identity check to the periodic probe. The gap before each dial and the lifetime of cached results would still allow a reused address to receive visitor data. We also considered trusting the transport port alone. A workload can occupy that port too, so the dial checks the endpoint key before passing any request.

### Publish the upstreams through DNS

The existing Caddy image uses its built-in SRV source against an agent resolver on loopback. The resolver answers only the fleet names it manages and never forwards DNS. Its records name owner-only Unix sockets in Caddy's read-only bootstrap mount. The agent connects each socket to a local replica or to a verified remote endpoint. Visitor access rules still execute in Caddy before selection. Least connections, the sticky cookie and the safe-method retry rule stay in Caddy.

The route's DNS name stays stable across replica, region, drain and health changes. The agent changes the answers in memory, and Caddy refreshes them within 100 ms. It keeps a withdrawn socket listening long enough for cached answers to age out, so existing requests and streams can finish. The drain reads the withdrawn endpoint twice, at least 250 ms apart, so an empty reading during the resolver cache window cannot stop a replica early. Caddy keeps reporting passive failures. The agent applies the ejections and all-replicas-failed fallback through the live answers, so changing that policy needs no reload. A route configuration change still goes through Caddy's ordinary config path.

The resolver and replica sockets start on demand and are released when the last configured fleet route goes away. An agent that only hosts a remote target runs its target listener while a fleet route uses it. There is no new listener or per-route state on a server without fleet routes or fleet targets.

We considered a custom Caddy upstream module. It would give Caddy a direct agent interface and require a separate Caddy build and image. The stock SRV source keeps the existing Caddy distribution. ADR 0121's private resolver serves workloads under their environment rules. Fleet lookups use an independent loopback listener because Caddy needs a different, local view, and agents outside the mesh also serve their own fleet replicas.

## Numbers

Agent Hello adds field 570, `secure_fleet_ingress`. `PutFleetCall` adds field 4, `targets`. `FleetUpstream` adds fields 5 and 6, `container_id` and `key`. `FleetTarget` uses fields 1 to 3. No new RPC or database migration.
