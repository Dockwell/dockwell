# 0124. Moving a service's data between servers

- Status: Proposed
- Date: 2026-11-29

## Decision

An install admin can review a move for a running image service on one server
when its named, managed local volumes have one placement and no other writers.
The review names the servers, measured volume sizes and disk requirement. A
2 MiB sample follows the same mesh path and rate cap as the copy. The downtime
estimate uses the measured rate and allows for archive overhead. The review
refuses a move that needs more than 15 minutes for the final transfer. The
review estimates packing, transfer, unpacking and verified import separately.
Startup and the health check take additional time. The source needs space for
its staging archive and the target needs space for staged archives and unpacked
files.

The revision engine places the volumes and managed networks on the target
first. It stages an isolated live archive while the source service runs. It
then removes the source container, checks that nobody still mounts each volume,
and stages the final archives. The target verifies each archive before
unpacking, and its service's usual health gate runs before ingress follows.
Dockwell plans managed routes with the service. DNS outside Dockwell can require
a change at its provider.

The copy path borrows the peer-bound ticket design from
ADR 0122 without requiring the
builder implementation. The source listens on its approved WireGuard address
on TCP 51824 for one publication. Both firewalls match the agent cgroup on a
new TCP connection and allow subsequent packets only on the same established
path. The paths last for the publication and the receive call, respectively,
and load in the same transaction as ingress, DNS and transit rules. The source
accepts the ticket from the reviewed peer's address. The target dials the
peer's literal mesh address on the transfer port and declines redirects.
The control connection carries receipts and tickets. File
bytes travel over WireGuard. An isolated, networkless volume helper handles
the volume's files, with the same archive rules as backups. HTTP ranges resume
from the on-disk offset across calls. The source stages its archive while the
control plane polls for a receipt. Each receive fetches at most 32 MiB with a
128 KiB buffer and a 16 MiB/s cap. A matching final archive reuses the staged
bytes. Import checks the whole archive's SHA-256 and unpacks in a polled job.
Packing and import have their own deadlines. The control plane retries calls
lost during a stream change for up to two minutes. A later import poll finds
the same job and receipt while the agent process stays up.
The maximum archive is 16 GiB. The listener closes when the transfer ends or
its renewal runs out. Startup removes abandoned publications and samples.
Move partials survive restarts and are removed after import or rollback.

Before the destination passes its health check, rollback checks that the target
copy is gone before starting the old copy. If the target disappears while it
might still run, rollback waits for it. After the destination passes its health
check the revision records the cutover and keeps the service and its current
writes there. Any later failure leaves cleanup pending, opens an alert and
retries unfinished steps with backoff on connected agents. An install admin can
request an immediate retry from the alert. An offline agent must reconnect
before its cleanup can run.
The source keeps its volume under the existing seven-day retained-volume guard
after a successful cutover. The reviewed move includes the volume retirement.
The retained-volume collector removes it after the window closes. Move back
reviews a reverse relocation, copying current data instead of starting on
the retained snapshot.

A live copy requires both agents and their private network. A database
primary with an existing replica, of any engine, is directed to the promotion
flow of [ADR 0119](0119-postgresql-read-replicas.md) and
[ADR 0123](0123-sql-and-key-value-read-replicas.md). The copy
planner refuses shared storage, unmanaged and anonymous volumes, bind mounts,
and dependent application links whose target endpoint it cannot repoint. The
review names each unsupported link or the dependent apps that will restart.
The move reserves a private endpoint on the destination's managed mesh
bridge and revalidates it before cutover. It updates supported connection variables with the same planner as
database replica promotion. Dependent apps roll out after the service passes its
health gate on the destination.

## Loss versus partition

An install admin can review a service or pool policy to replace lost stateless
replicas. The policy defaults to off with a five-minute bound when enabled.
The minimum bound is two minutes. A service override takes precedence over
the pool policy of the replica's server. Both control-plane uptime and the
server's absence must reach the bound. If more than half of the source pool
is unreachable, recovery waits because the control plane's own network is
more likely to be the cause. A returning agent in admission does not count
as lost.

Stateful, pinned, volume-backed and unverified services stay on their servers.
For a stateless replica, a partition can leave a temporary copy on the lost
server without requiring a fence. Fleet ingress and DNS drop that server
through the failed health check within 30 seconds under
[ADR 0120](0120-fleet-ingress.md). As the review explains, "While a
lost server is cut off but still running, its copy can keep serving visitors
who reach that server directly. It stops when the server reconnects." The
control plane waits for stale replica removal before publishing the returning
server in the fleet. The hub holds admission across a dropped stream, and the
control plane restores holds for pending replacements before starting ingress.
A held agent can accept cleanup calls. Admission retries only that server's
pending loss changes, with backoff. The ingress keeper excludes it from Caddy
upstreams and mesh paths, including any paths held across a restart. The record
keeper withdraws the returning server's public DNS records until admission
completes. Private discovery excludes the held replicas from every server's
answers and clears the returning server's local records during admission.
The move stages its first copy before private DNS withdrawal, and discovery
follows the destination's live placement. Each keeper reads the hub outside
its own lock.

Server loss preview shows the candidate destinations using
[ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)'s
scheduler, which also checks selectors, spread and available capacity for
replacement. Each automatic replacement runs as a system revision and records
an audit event and an alert. If no server fits, the alert explains the missing
replica and how to restore capacity. Recovery alerts use the configured delivery
channels and resolve as capacity returns or stale-copy cleanup finishes. A returning server receives replicas
through a reviewed rebalance. Each such plan moves one replica toward the
scheduler's current preferred placement and checks its health before removing
the old copy.

## Numbers

ADR 0124. Agent and public extension fields 600 through 609 are held. The
change uses existing revisions and their progress records. No migration is
required. Migration 0068 is the next available number after the other fleet
branches.
