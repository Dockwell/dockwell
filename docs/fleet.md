# Running on several servers

Dockwell runs one server or many from the same panel. With one server nothing on this page shows. When a second server joins, the panel offers each step below, and every one is a plan you review before it changes anything.

## Add a server

Open **Servers → Add server** and run the command it gives you on the new server. The new server needs no open ports: its agent dials out to the control server over mutual TLS. Labels such as `region:eu` or `pool:web` group servers for placement.

## Connect the servers privately

Servers reach each other's containers over a private WireGuard network ([ADR 0117](adr/0117-a-private-network-between-servers.md)). It doesn't switch on by itself.

- **Set up mesh** on Servers shows a plan: which servers join, their private addresses, and which apps change Docker networks on their next deploy. An admin approves it with a passkey.
- Each server's key stays on that server. Only public keys travel.
- Traffic is allowed only between the same environment's containers, and between environments only through a link you approve.
- A server behind NAT reaches the others through one that has a public address. When both servers of a pair are behind NAT, a public server in the fleet relays their encrypted traffic without being able to read it ([ADR 0121](adr/0121-private-service-names-relay-and-key-rotation.md)).
- Servers shows each peer's path, its last handshake and what to fix when one is down. `dockwell servers mesh` shows the same.

You need Docker Engine 28.2 or later and the WireGuard kernel module on each server.

## Run an app on several servers

An app's **Placement** sets how many replicas it runs and where ([ADR 0118](adr/0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)):

- A count, from 1 to 250, with at most one replica on each server.
- Any server, a pool such as `pool:web`, or any label selector such as `pool:web region:eu`. Dockwell says why it chose each server.
- A deploy rolls replicas one at a time, and a new one has to pass its health check before the next old one stops.
- An app with data volumes stays pinned to its server, and the plan says why.

**Cordon** a server to keep new replicas off it. **Drain** a server to move its replicas elsewhere, one at a time, before maintenance. Both can be undone.

## Build once, run on several servers

An app built from Git can run replicas on several servers ([ADR 0122](adr/0122-fleet-builders-and-image-distribution.md)):

- One server builds it. **Build server** on the app's Source panel picks one, or leave it on Automatic: the app's first server, or a server labelled `role:builder` that matches the replicas' architecture and can reach them.
- Only the build server gets Git access and build secrets. Each replica's server gets only its runtime settings.
- The other servers pull the image from the build server over the private network, checked by digest, with a ticket that works for that transfer alone. A failed or corrupted transfer stops before any replica changes.
- When the private network can't reach every server, set a private **Build registry** for the project and the image goes through it.
- An app on one server builds where it runs, as before.

## Move an app with data

In the app's **Replicas** panel, select **Move**, choose a destination server, and select **Review move**. The plan shows the volume sizes, disk space required on both servers and estimated downtime. Both servers must be reachable over the private network, and the app must be the only writer to its managed volumes.

Dockwell stages a copy while the app is running. It stops the source, copies and verifies the final data, then starts the destination. Traffic and private names follow the destination after it passes its health check. Dockwell retains the old volumes for seven days. **Move back** reviews a move in the other direction using the app's current data. [ADR 0124](adr/0124-moving-service-data-between-servers.md)

## Replace replicas after server loss

Automatic recovery is off by default. An install admin can review a service policy in the app's **Replicas** panel or a pool policy under **Server loss → Preview placements** on a server in that pool. Under **When a server is lost**, choose **Replace stateless replicas** and set how long to wait. The default wait is five minutes, with a minimum of two. The service policy can override the pool policy.

Dockwell replaces eligible replicas when a server has been away long enough and a destination fits. Stateful and pinned apps stay on their current servers. Recovery pauses when more than half the source pool is unreachable. Alerts show the replacement, capacity shortfall or pending cleanup. When a server returns, Dockwell removes its replaced copies before readmitting it to fleet ingress, Hetzner entries and private discovery.

Use **Rebalance** to review moving one replica to the scheduler's preferred server. Dockwell checks the new replica's health before removing the old copy.

## Serve one domain from every server

Once a second server is on the private network, a domain's row offers **Serve from every server** ([ADR 0120](adr/0120-fleet-ingress.md)):

- Every server that can serve the domain takes its traffic and sends each request to a healthy replica: one on the same server first, others over the private network.
- Unhealthy replicas leave the list within seconds. Before a replica stops for a deploy, a drain or a scale-down, every server stops sending it new requests and waits for its open ones to finish.
- One certificate is issued for the domain and installed on every server.
- For a domain in a connected Cloudflare zone, Dockwell keeps A and AAAA records for every server that can serve it, with a 60 s TTL. A failing server leaves the records within about 30 s, and the last record is never removed.
- **Traffic path** shows the records, the servers with their health and share of requests, and the replicas.
- If the control server goes away, every server keeps serving with what it had.

## Call another app by name

Apps in the same environment reach each other at `<service>.<environment>.dockwell.internal`, such as `api.production.dockwell.internal`, wherever their replicas run. An app in another environment needs an approved link, and then uses the name with the project, `api.production.shop.dockwell.internal`. Names an environment can't see don't resolve. An app's **Variables** shows its name.

## Database replicas

PostgreSQL, MySQL, MariaDB, Redis and Valkey databases can have a read replica on another server over the private network ([ADR 0119](adr/0119-postgresql-read-replicas.md), [ADR 0123](adr/0123-sql-and-key-value-read-replicas.md)):

- **Add a replica** in the database's **Replicas** section. The plan shows the first copy and how much of the primary's disk replication may use. On MySQL, MariaDB, Redis and Valkey the first replica restarts the primary once, and the plan says what apps see.
- A Redis or Valkey primary that doesn't save to disk is refused, with an action that turns on append-only persistence first.
- The page shows each replica's lag, and an alert says when one falls behind.
- An app can connect to a replica for reads only. On Redis and Valkey its read-only user sees only that app's keys when apps on the cache keep to their own.
- **Promote replica** makes a replica the primary, with a passkey. Dockwell stops writes on the old primary first when it can reach it, and keeps it from starting writable again until you rebuild it. Redis and Valkey replicate asynchronously, so their plan says which recent writes can be lost.
- Dockwell never promotes a replica by itself.

Replicas follow the primary, mistakes included. Keep backups to recover earlier data.

## Create servers and a fleet entry on Hetzner

In **Integrations**, find **Hetzner Cloud** and choose **Connect**. Enter a **Project API token** with Read & Write access to the Hetzner project, then choose **Review connection**. An admin approves each Hetzner plan with a passkey.

- On **Servers**, choose **Create on Hetzner**. Enter a **Server name**, check the **Location** and **Server type**, and compare the hourly and monthly prices. Choose **Review server** to see what Dockwell will create. After approval, the server installs the agent and joins the fleet automatically. If setup fails, Dockwell tries to delete the server. If it remains at Hetzner, **Review deletion** on **Servers** shows what to clean up. The server can still incur charges until deleted.
- When removing a provisioned server, select **Delete at Hetzner too** to delete it after evacuation. This also deletes its local disks and backups stored only there.
- For a domain using **Serve from every server** with direct records managed through Cloudflare, open **Traffic path** and choose **Choose Hetzner entry**. Pick **Load balancer** or **Floating IP**, select a pool of Hetzner ingress servers, and choose **Review entry**. TLS still terminates on the servers and they see visitors' original IP addresses. A floating IP goes to one server at a time in its location. IPv6 keeps using direct records with a floating IP.
- Dockwell keeps the last target during health checks. An ordinary removal of that server restores other healthy servers' direct DNS and waits for the DNS TTL before removing the entry. If no other server can serve the domain, add a server to the pool or remove the entry first. A compromised target is detached immediately. If it was the last target and no other server can serve the domain, Dockwell withdraws the entry's DNS and raises a critical alert.

## Not yet

- DNS providers other than Cloudflare for fleet domains.
- Automatic database failover.

The [milestones](https://github.com/Dockwell/dockwell/milestones) show what's next.
