# 0123. MySQL, MariaDB, Redis and Valkey read replicas

- Status: Proposed
- Date: 2026-11-29

## Decision

Extend the [database replica resource and plans](0119-postgresql-read-replicas.md) to MySQL, MariaDB, Redis and Valkey. Use the primary's pinned official image on a different server in the same environment. Both agents must support this engine and have a working mesh path. Dockwell refuses a different major, a second primary placement, and a layout with custom mounts or networks. The database port can be published on loopback. It stays on the old server until promotion removes the old container. New primary endpoints use the promoted private address. When a plan pins the primary’s private address, connection strings show that IP in place of the service name. The same role checks, passkey confirmation, audit action, API, CLI, alerts and backup policy move apply to each engine.

## MySQL and MariaDB

Dockwell uses the image's dump client and GTID replication. Both engines read InnoDB data with a single transaction. Dockwell reports incompatible tables at review and checks again before seeding. MySQL 8.0.29 or later uses the dump client's initial lock to capture the position. MariaDB 12.3 records the lock session's connection ID and GTID position, then exports accounts with `mariadb-dump --system=users`. A second connection kills the lock session as soon as the data dump reports its snapshot coordinate. Writes can wait up to 28 seconds, including up to eight seconds to acquire the lock and up to 20 seconds before the session releases it on its own. Dockwell checks the dump's GTID against the position recorded under the lock before importing. The standby imports on its local socket and starts networking read-only only after recording that the seed is ready. The MariaDB account import preserves the standby's image-created healthcheck credentials and their matching file.

The source's generated login is restricted to the standby's private address and loses its dump privileges after the import. Failed seeds terminate connections from that login even if the target's exec outlives the control call. Login management and observer setup use sessions with binary logging off so passwords stay out of binary and relay logs. Dockwell seals credentials in the replica revision and removes the temporary administrator password files before retiring or promoting a standby.

A source that needs GTID, binary logging or tighter retention gets a service revision in the same plan. The restart reconnects apps. MySQL enforces GTID consistency and enables automatic purge after up to 24 hours, with no minimum connected replica count in MySQL 8.4. MariaDB sets `slave_connections_needed_for_purge=0` and purges at rotation after up to 24 hours or when logs exceed 2 GiB. Existing tighter bounds stay in force. A standby that misses expired logs needs a new seed. Removing the last replica leaves those bounds and the primary running. Replicas offers a separate reviewed restart to turn off the primary's replication settings.

MySQL uses `super_read_only`. MariaDB 12 uses `NO_LOCK_NO_ADMIN` to enforce read-only mode even for privileged users. App links use ordinary unprivileged accounts. The status shows the replica SQL thread's delay and connection state.

A connected promotion holds a global read lock even against privileged writers. It takes the final source GTID under that lock, waits for the standby to apply it through an observer login restricted to the source's private address, and holds the lock until the old instance stops. Queries can wait up to 25 seconds during the drain. The promoted database drops its replication channel and temporary logins. It keeps the standby volume and address. A failback seeds a fresh volume and promotes it through the same plan.

## Redis and Valkey

The standby config sets `replicaof`, `masterauth`, `replica-read-only yes` and a bounded backlog. Apply sets the primary's backlog live. A smaller existing backlog stays in place, with a cap of 16 MiB. If the standby falls beyond it, the engine requests a full sync. The review reads persistence from the primary. A cache with no saved data needs append-only persistence before addition. A restart to pin the address also needs append-only persistence so recent writes are saved. A cache whose address is already pinned can set the backlog without restarting. The settings action writes the live data to AOF before a restart.

The target copies the primary's ACL users. Each link gets its own sealed read-only password. When scoped users exist on the primary, the link uses the app's verified key and channel prefix. On a cache without scoped users, the link reads existing keys across all prefixes and sets no prefix variable. A new read link cannot overwrite a prefix variable another link sets. A connected promotion refreshes primary ACLs and preserves the standby's separately managed link users and their permissions, including the isolation checks on the promoted primary.

A change that introduces scoped users requires any unscoped read link and its user to be removed in an earlier change. Both server placements count, including a user whose deletion is still applying. Read links disable `SCAN` and `RANDOMKEY` even on unscoped caches. This keeps the same command permissions on both types of cache and keeps broad key enumeration off the replica.

Redis and Valkey copy data asynchronously. A connected promotion pauses primary writes and waits for the standby's acknowledged offset to cover the final writes, then runs `REPLICAOF NO ONE` on the target. Without a reachable primary, acknowledged writes that did not arrive can be lost. The away plan says this and calls out that the last write's age is unknown. An away promotion carries the ACLs available on the standby.

The page shows the replica's state and the primary's outstanding replication bytes. It also reports the age of the last acknowledgment while bytes are outstanding. The alert warns as the replica nears the backlog limit. The same database and backup endpoints follow the new primary. The target retains the copied ACL file for ordinary managed restarts and keeps append-only persistence for the copied volume.

## Shared follow-ups

The PostgreSQL slot alert uses the source's current cluster-wide cap. An add that lowers the reviewed cap says it applies to every standby. A Docker volume deletion clears its local fence under the create and start guard. A delayed fence checks the volume generation before acting. Revocation retires queued jobs that cannot reach the old agent, resolves the pending fence alert, and records that the primary was revoked before fencing. A resumed PostgreSQL promotion can finish without a post-promotion checkpoint. A slow or unreachable replica status reads as unknown.

## Numbers

ADR 0123. The existing resource and job settings need no migration. Agent fields 590 to 599 are reserved. Field 590 advertises support for additional replica engines. Older agents can still serve PostgreSQL replicas using the existing call fields.
