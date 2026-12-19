# 0141. Log and metric drains

- Status: Accepted
- Date: 2026-12-16
- Revised: 2026-12-16, after review round 1: one memory budget with admission, explicit allowlists, export permissions, masking per source, positions and an honest guarantee, acknowledgement per protocol, destination rules, and one sampling loop.
- Revised: 2026-12-16, after review round 2: containers bound by the agent's own record, a sealed history of secret values for masking, one logical record identity, Loki's 260, one destination policy, grants that expire on agents, metric counts and opaque replica IDs, an outbox for every exported mutation, and requested against admitted concurrency.
- Revised: 2026-12-17, slice 2 as built: OTLP over gRPC is gRPC's framing over the standard library's HTTP/2, not connect's client (section 9); metrics over OTLP HTTP go to the logs URL with `/v1/metrics` in place of `/v1/logs`; the plan's "for hosts" includes the drain's own counts.
- Revised: 2026-12-17, slice 2 review round 1: the metric minutes' 128 KiB became one share a metrics drain, of what the budget leaves once every fixed reservation and the log reader's workspace are set aside, holding its live series, buffered minutes and working memory; a plan is admitted in bytes per server by the same figures the agent reserves (`drain.Fixed`, `drain.Share`, `drain.NeedOf`). gRPC is HTTP/2 only, its frames and windows bounded. A metrics export needs a new metrics token grant.
- Revised: 2026-12-17, slice 2 review rounds 2 to 4: hard counts bound what the byte model covers, checked at plan time or before anything is read (`internal/drain/budget.go`). A metrics drain sends at most 64 services on a server (`MaxServices`), whose health, four series each, the plan counts and the agent folds all four or none; a plan past it is refused. A binding file over 64 KiB (`MaxBindingFile`) isn't read, and counts as unreadable. The agent keeps no bindings between samples: each sample reads a running container's binding by its ID, and counts every other binding of the drain's services as a stopped replica, keeping nothing, so bindings the plan can't see cost nothing. A sample whose bindings changed after it was taken leaves its containers out. A sample with no room for a replica, or with a binding it can't read, leaves its health out and says so (`limit`, `unbound`). The grants are one file, written whole: those an agent before slice 2 reads, and the rest in a field it passes over. An install that fails keeps on disk only the grants both there and in the new set; when that file can't be written either, it removes the file, failing closed, as a revoked grant must never stay on disk, and the control plane sends the rest again as the agent reconnects. Grants kept that way still go at their expiry. A minute that goes out with series left out, as while minutes wait for a retry and take the room the next samples' health needs, shows as `limit` for as long as a lost minute shows as `lost`.
- Revised: 2026-12-18, slice 4a review round 4: a syslog line's time is the server's local time; a rotation scan stopped at its bound is a gap; the first checkpoint is saved before the access log is turned on; with no default logger in Caddy's config, one like Caddy's implicit one is written that leaves the access log out; a selector of no labels is refused; a journal entry with no time is cut; a retired source is never granted (section 11, slice 4a).
- Revised: 2026-12-18, slice 4a review round 3: containers Dockwell didn't make move to slice 4c, with a simpler design: a container Dockwell has ever managed is never read. Every record of a file source is compared with the grant's time at every read, as the journal's are; one with no time of its own is passed as cut; a rotation written since the grant that isn't read is a gap. A form check names a listed drain's servers (section 11, slices 4a and 4c).
- Revised: 2026-12-18, slice 4a review round 2: three gates every path goes through, each failing closed. Whether a stranger's lines may be sent is asked at every attempt to send; every first position is a function of its grant's time alone; every input from Docker's list, the rotation scan and the ingress is charged per object. A source with no approval isn't granted; a selector's decisions are its own; the access log is reconciled with live grants at boot, its cleanup retried, and each part of it set on every enable (section 11, slice 4a).
- Revised: 2026-12-18, slice 4a review round 1: each source has its own grant and run on each server; whether a container is a stranger is decided at each read and again before sending; every position is made and saved as its grant is installed, and read on by exact time; every input is bounded before it's read, and charged; a label edit refreshes grants, and a server back in a selector needs a plan; the journal is read with `--all`; a rotation chain is followed in order; the access log is toggled by the parts of Caddy's config it sets, never the routes, and goes off when a grant expires (section 11, slice 4a).
- Revised: 2026-12-18, slice 4 split in two: slice 4a, a server's own sources from each agent (Dockwell's own logs, the system log, containers Dockwell didn't make, ingress access logs), and slice 4b, the control plane's (Activity and the audit log, with their outbox and migration). Slice 4a as built is in section 11.
- Revised: 2026-12-18, slice 3 review round 3: every record and every group is checked against the time limits, not only a batch's head, as records aren't in time order across streams and a clock set back puts the newest minutes ahead; a range with one past them further on goes as two, split before it.
- Revised: 2026-12-18, slice 3 review round 2: each batched record keeps its own time for the time limits, and the counts of lines passed after it are final only once its position is saved; a refused batch's halves are checked against the limits too; a syslog batch's source is kept until a gap after it can land; a syslog host may end in its root's dot, and an internationalized one is kept as Punycode.
- Revised: 2026-12-18, slice 3 review round 1: Datadog's time limits are checked before every attempt; a syslog gap is saved as it's seen; a syslog host is a DNS name or an IP address, and a token needs both its structured data names; reserved headers belong to the format that sets them; a check sends the drain's sources (`CheckConnectionRequest.drain_sources` 776) and a fixed metric series; `ConnectionInfo.drain_header` 776 and `drain_signs` 777 say which secrets Change key asks a JSON lines connection for; a panic in a connection check fails that check alone.
- Revised: 2026-12-17, slice 3 as built: Datadog, syslog over TLS and JSON lines write into the same batch through the same sender, by the connection's format; a grant for them goes under `spec3`, and in the grant file's third part, which an agent before slice 3 doesn't read; a syslog connection may carry a provider's token in structured data; each kind's working memory and bounds are in `internal/drain/budget.go` (slice 3's "As built" below).

## Context

The PRD's Observe row "Log and metric drains (OpenTelemetry, Loki, Datadog)" (P1) is missing. Dockwell shows logs and metrics in the panel and sends alerts, but nothing leaves an install for a log store or a metrics backend. A team that keeps its logs in Loki, or its dashboards in Datadog, runs a sidecar or an agent of its own on every server, outside Dockwell's plans, permissions and memory budget.

What exists already:

- **Container logs are read on demand and kept nowhere** ([ADR 0025](0025-logs-per-deploy.md)).
  - The agent reads Docker's log API only while someone reads. Every container Dockwell makes logs to `json-file`, 5 files of 10 MiB, the older ones compressed, wherever the engine's default is `json-file`.
  - Before a step removes a container, the agent keeps its newest 32 MiB of lines in `<data>/agent/kept-logs/`, within 256 MiB a server.
  - Budgets bound every stage: a line at 16 KiB, a stream at 2 MiB/s, a server at 4 MiB/s, and reading at 64 MiB/s in all. At most 16 readers follow at once, each of at most 32 containers. `make logs-load` holds the agent to 40 MB, to one core for one reader of a flood and to 150% for 20.
  - ADR 0025 redacts nothing, because Dockwell can't tell what in a line is a secret. Everyone with a role in a project reads its logs, production's included ([ADR 0049](0049-roles-and-invites-by-project.md)). A token needs `TOKEN_GRANT_LOGS`.
- **The system log is an admin's** ([ADR 0067](0067-a-servers-system-services-and-its-system-log.md)). It's read through `journalctl -o json` with a cursor, needs a session, and is never read with a token. Dockwell's own process logs through `log/slog` to standard error, which systemd puts in the journal.
- **Metrics are sampled by every agent** every 10 s, or 5 s while someone watches ([ADR 0040](0040-a-servers-live-use.md)). The sample is also the control stream's heartbeat, so today it's taken for the stream. It covers CPU, memory, swap, load, each disk's use and I/O, each interface's traffic, and per-container CPU and memory for at most 128 containers, from cgroup v2. The control plane keeps them in three tiers ([ADR 0065](0065-a-servers-history-kept-by-the-control-plane.md)).
- **The ingress writes no access log.** Dockwell's Caddy config (`internal/ingress/caddy/caddy.go`) sets a default logger, which filters `key`, `code` and `state` out of a URL. It also sets one for TLS events. It turns on no server's `logs`, so requests aren't logged anywhere. Custom Caddy config may turn them on, to standard error only.
- **Activity and the audit log live in the store** (`audit_events`, [ADR 0020](0020-the-event-timeline.md), [ADR 0047](0047-the-audit-log-for-a-person.md)). No API token reads the audit log. Its export is a CSV or JSON lines file from the panel.
- **Connections hold credentials for things outside Dockwell** ([ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md)).
  - They're sealed (ADR 0022), checked live from where they're used, and reach `none`, named `projects` or `every` project.
  - A connection Dockwell itself uses, as a backup destination or alert email does, serves no app. The engine refuses one that a link uses or that is `shared`.
  - Its checks dial through netguard's `DialFunc`, which checks each address as it's dialled.
- **Agents keep their desired state, with its values sealed, and act while the control plane is away** ([ADR 0054](0054-the-agent-keeps-its-desired-state.md)).
- **Alerts already send to outside services from the control plane,** through an outbox with retries and netguard's rules ([ADR 0044](0044-alerts.md)).
- **The agent's memory is tight.** An idle agent reads about 32 MB against its 40 MB budget, and the binary's pages follow its size ([ADR 0109](0109-the-agents-memory-headroom.md)). The OpenTelemetry Go SDK, an HTTP client stack per exporter, or protobuf descriptors for OTLP would each cost real resident memory.
- **"Drain" already names a server action:** cordon and drain move replicas off a node ([ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)), and fleet ingress drains a server's upstreams ([ADR 0120](0120-fleet-ingress.md)).

## Decision

### 1. What a drain sends

A drain sends one or more **sources**, each a kind of record from one place:

| Source | From | What a record is | Authority | Slice |
| --- | --- | --- | --- | --- |
| Container logs | Each agent, from the containers of the services the drain allows | A line, with its stream, its time and its inferred level (ADR 0025) | Project, or install for many projects | 1 |
| Container metrics | Each agent, for the services the drain allows | A minute's CPU and memory for each replica | Project, or install for many projects | 2 |
| Host metrics | Each agent | A minute's gauges and counters for the server | Install | 2 |
| Dockwell's own logs | Each agent, from the `dockwell` unit's journal, so the control server's covers the control plane too | A line of `slog` output | Install, in a session | 4a |
| System log | Each agent, from the journal or `/var/log/messages` (ADR 0067) | A journal entry, with its unit and priority | Install, in a session | 4a |
| Containers Dockwell didn't make | Each agent | A line, as container logs | Install | 4c |
| Ingress access logs | Each agent that runs an ingress | A request: host, method, path, status, size, duration, the upstream, the client's address | Install | 4a |
| Activity | The control plane | An event as the timeline has it (`Event`) | Install | 4b |
| Audit log | The control plane | An audit event as `ListAuditEvents` returns it | The owner, in a session | 4b |

- **Container logs come first.** They're what people go to a log store for, every PRD persona has them, and they hold the hardest problems: volume, secrets and permissions.
- **No traces.** Dockwell makes none, and an app that does sends them itself.
- **A drain is agent-sourced or control-plane-sourced, never both.** Activity and the audit log are sent by the control plane, and a drain that sends them is placed on no server, so their credentials never reach an agent. The sheet makes two drains when a person picks sources of both kinds, on the same connection.
- **A drain starts from now.** Each source's position is set at its end when the drain starts on a server, and written down before anything is sent (section 4). A container that starts later is read from its start. Sending history on creation is left out: it would arrive out of order at stores that reject old records, and burst a fleet's whole retained logs at a new endpoint.

### 2. A drain is a resource, and its endpoint is a connection

- **Connections gain five kinds,** each a protocol as ADR 0099 says, with templates for common providers. Every part that signs in is `(sensitive)`.

| Kind | Parts | Sends | Slice |
| --- | --- | --- | --- |
| `otlp` | endpoint URL, protocol (`http/protobuf` or `grpc`), headers (each value sensitive), compression | Logs and metrics | 1 (HTTP), 2 (gRPC) |
| `loki` | push URL, tenant (`X-Scope-OrgID`), user, password or token | Logs | 1 |
| `datadog` | site (`datadoghq.com`, `us3`, `us5`, `datadoghq.eu`, `ap1`, `ap2`, `ddog-gov.com`), API key | Logs and metrics | 3 |
| `syslog` | host, port, a CA to trust when it isn't a public one | Logs, RFC 5424 over TLS (RFC 5425), best effort (section 5) | 3 |
| `https_json` | URL, a header name and its value, a signing secret | Logs and metrics as JSON lines | 3 |

  - **Templates** fill the parts for providers that speak these protocols, such as Grafana Cloud (OTLP and Loki), Honeycomb, New Relic and Axiom (OTLP), and Better Stack and Papertrail (syslog). A template is a form with defaults and names only. Dockwell keeps no account with any of them.
  - **No provider account** (`provider.account`) for drains. Nothing is made at a provider. A person pastes an ingest key, and the form says which kind of key it wants: "Paste a key that can only send."
- **A drain** is a resource of kind `drain`:
  - **`connection`,** the connection it sends to;
  - **`sources`,** the source kinds above;
  - **`allow`,** the explicit allowlist of what it may read, resolved when it's planned (below);
  - **`min_level`** for log sources, `info` by default. An inferred level is a guess (ADR 0025), so a line with no level found counts as `info`;
  - **`pace`,** the most a server sends to this drain, 1 MiB/s of log text by default, at most 16 MiB/s;
  - **access log options:** `query_strings` off by default, and `client_addresses` `masked` by default, or `full`;
  - **`paused`.**
- **The allowlist is identities, never a rule.** A person picks a scope in words: one project's environments, several projects, or servers by label selector ([ADR 0091](0091-server-labels.md)). The plan resolves it to IDs, and the drain holds only those:
  - for service sources, each environment's ID and each service's ID in it;
  - for server sources, each server's ID.

  An empty list allows nothing. No list means "everything, now and later".
  - **A drain over one project's environments lives in that project.** One over several projects, or with server sources, lives in the organization.
  - **A new service** in an allowed environment is added to the drain by the change that creates it. The drain's line is in that change's plan ("Sends its logs to Loki"), and only where its proposer passes section 6's checks for the drain. Otherwise the service isn't added, and the drain's page says so: "api in shop/production isn't sent. **Add it**", which is a plan.
  - **A server that comes to match a selector** isn't added until a plan adds it, with "2 servers now match and aren't sent" and **Add them**.
- **Every change to a drain is a revision with a plan** (PRD principle 2): create, edit, pause, resume and delete, through `ChangeService` as alert rules and channels are. Undo puts the previous spec back, under section 6's checks. Resumed sources start from now.
- **Re-authorizing.** These changes put an affected drain's reading on hold until a new plan, checked under section 6, takes it up:
  - an environment that becomes protected;
  - a server that leaves a selector;
  - a service that moves to another server, unless the change that moves it carries the drain's line and passes the checks;
  - any edit of the drain's connection.

  An edit of the connection is a plan that lists each drain it affects, and is checked as making each of them. Narrowing is never held back: what leaves the allowlist stops at once.
- **A connection a drain uses serves no app,** as ADR 0099 holds for backups and alert email. An app that held a drain's key could send forged lines under any service's name. The engine refuses a drain naming a connection that a `link` uses, that is `shared`, or whose secrets an app received, through the shared predicate ADR 0099's as-built sections use. It refuses linking an app to a connection a drain uses.
- **The connection's reach covers the drain:** a project drain needs a connection that reaches its project, and an organization drain an install-level one. Deleting a connection a drain uses is refused, naming the drain.
- **Admission, not a count.** A drain is placed on a server only if the server's drain budget (section 5) has room for it. Slice 1 admits at most **2 drains a server**, and a later slice raises that only after the measurements in section 10 show it fits. A plan that would place a third is refused, naming the server and why: "web-2 has room for 2 drains, and sends to 2. Remove one, or narrow this drain's servers."
- **Words.** The API, the CLI and the resource say `drain`, the PRD's word and the one log stores use. The panel never uses "drain" alone as a state or a verb, so it can't read as a server's drain (ADR 0118). It says "Log and metric drains" for the section and "Sent to Loki" on an app.

### 3. Each agent sends its own, directly

- **Agents send what they read, straight to the endpoint.** The control plane is never on the path of a server's logs or metrics.
  - **It keeps working while the control server is away,** which is when people need logs most, as PRD principle 5 asks, for up to the 7 days a grant lasts (below).
  - **It costs the control plane nothing per line.** The 250 MB budget for control plane and agent would otherwise carry a whole fleet's log traffic.
  - **A fleet's egress is spread** over its servers, not funnelled through one.
  - **The price is a key on every server a drain is placed on,** and egress from each to the endpoint. The plan says both: "Every server in scope holds this key. Use one that can only send." and "Each server sends to otel.example.com:443."
- **The control plane sends what only it has:** Activity and the audit log, from the store, through an outbox (section 9, slice 4b).
- **Placement.** A drain is a desired resource of each server it may read from, and its connection's values are sealed to those servers alone (ADR 0022, ADR 0054):
  - a drain with server sources goes to the servers in its allowlist;
  - a drain with service sources goes to the servers that run an allowed service. The change that first places an allowed service on a server adds the drain there, under the rule above. The change that takes the last one off removes it. So a server that runs nothing the drain allows never holds its key.
  - The agent keeps the drain in its desired record, values included, so it sends after a restart without the control plane.
- **A grant that expires.** An agent holds each drain under a grant that ends 7 days after it was last renewed. The control plane renews it on every connect and daily while the agent stays connected (`DrainGrant`, section 9).
  - **An agent away for 7 days** stops sending that drain when the grant ends, erases its key, and keeps its positions. When it reconnects, the control plane renews the grant and fills the key again (ADR 0054), and the drain reads on from its positions, as far as the sources still hold. The agent says what happened as it reconnects: "web-4 stopped sending to Loki from 12 Dec 09:00 to 14 Dec 10:00. Its grant ended while it was away."
  - So a drain keeps working through a control server outage of up to a week, and no longer.
- **Removal.** Removing a drain, or narrowing it, sends a forget to each affected agent at once (ADR 0054's tombstone).
  - **A connected agent** stops at once. Removing the whole drain deletes its key and its positions. Removing one service or server from the allowlist stops that source alone, and its position goes, while the drain's other sources and positions stay.
  - The sealed entry carries the drain revision that began the service's current authorization. The agent saves it alongside the service's start time. A new revision for that entry resets the time and all its positions, even when the agent missed a removal and the same container still runs. An unrelated drain edit preserves the entry's revision.
  - **An agent that's away** can't hear it, and may send until it reconnects or its grant ends, whichever comes first. Then the forget is the first thing it hears. The plan says so, by server: "web-4 is offline. It may send until it's back, or until 23 Dec at the latest. Rotate the key at Loki to cut it off now."
- **Older agents.** `Hello.drains` says an agent can run drains, and which sources and kinds it can send. A server whose agent can't isn't placed, and the drain's plan says so: "web-4's agent can't send logs to a drain. Upgrade it first." with **Upgrade agent**.
- **One sampling loop.** Metrics are sampled by one loop the agent owns, whether or not it's connected. The control stream and the drains each read from it.
  - Its interval is the pace the control plane last set (ADR 0040), or 10 s while there's no control plane. A drain's minutes don't depend on anyone watching or on the control connection.
  - The stream's heartbeat is still the sample, and still sent only while the stream is up.

### 4. Reading the sources, with a position and no spool of Dockwell's own

Every source already lives somewhere it can be read again from. A drain keeps a **position** in it, not a copy of it, so the agent's disk stays flat however long an endpoint is down.

- **The allowlist comes first.** The agent decides what a drain may read before it opens anything. A container outside the list is never opened, so nothing of it is read or held.
- **A container is a service's only by the agent's own binding,** never by its labels. Compose's labels and a container's name can be copied by anyone with Docker on the server, so a hand-made twin would pass a check by labels.
  - **The binding record.** The agent keeps a record of each container it created or adopted for a service, in `<data>/agent/bindings/`, sealed as desired records are (ADR 0054). It holds:
    - the service's resource ID and its environment's ID;
    - the server and the replica;
    - the revision and change that made the container;
    - the container's ID as Docker gave it to the agent's own create call.
  - **The agent writes it in the step,** as it acts:
    - a create or replace writes it from the container ID Docker returned, so a replica, a rollout's second container and a preview's containers each get their own;
    - an adoption ([ADR 0031](0031-containers-dockwell-didnt-make.md), [ADR 0096](0096-a-taken-on-containers-values-kept-by-name.md)) writes it only when the take-on change is applied, for the container ID the plan named and nothing else;
    - a move writes it on the new server as the container is made there, and ends it on the old one as the old container is removed;
    - a removal ends it.
  - **A name reused** by a new container doesn't inherit the old binding, which names a container ID.
  - **Kept logs carry their binding.** When a step keeps a container's log (ADR 0025's archive), the binding goes with it, sealed in the archive's folder. So an archive the drain may read stays readable after the service moved away, and one it may not stays closed.
  - A cursor stays while its container appears in Docker's full list, including stopped containers, or in the archive. A binding that fails to open blocks reading without erasing progress. An incomplete archive inventory defers pruning.
  - **Ambiguous is refused.** A container that no binding names, or two containers that claim one replica's binding, aren't opened. The drain counts them by service and shows them, without opening their logs: "web-2 runs 2 containers that claim to be shop/api, replica 1. Neither is sent." with **Show containers**.
  - **Containers from before this** have no binding, and aren't sent until their service's next deploy makes them again: "shop/api's containers on web-2 were made before drains. Redeploy it to send its logs." with **Redeploy**.
- **The journal, the ingress's log and unmanaged containers** are read only for a drain whose allowlist names this server.
- **Container logs from Docker's files.** Where a container logs to `json-file` and the engine's data root is readable (`/info`'s `DockerRootDir`, the agent's own Docker), the agent reads `<root>/containers/<id>/<id>-json.log` directly, as log shippers do.
  - One goroutine for all of a server's drains reads allowed containers' files in turn, through buffers from the drain budget.
  - **inotify** watches each allowed container's folder, through one watcher on the server, at most 256 watches.
  - Each line is decoded without allocating, as ADR 0109's journal parser is.
  - **Docker splits a line over 16 KiB** into fragments, and marks every one but the last as partial. The agent puts the fragments back together, up to 64 KiB, before masking (section 6). It masks before it cuts the line to ADR 0025's 16 KiB. What's past 64 KiB isn't sent, and is counted as cut.
  - **The same holds on every reader a drain uses.** ADR 0025's archive reader and its Docker API reader cut at 16 KiB as they read today. For drains, both put fragments together up to 64 KiB and mask before cutting, as the file reader does. A record that a reader can only give cut, before masking, isn't sent at all, and is counted as cut.
  - **Rotation:** the agent holds a file's descriptor through Docker's rename, so it reads a rotated file to its end. If it fell further behind, it reads the compressed older files (`.1.gz`, `.2.gz`) while Docker keeps them, one at a time on the server.
  - **Descriptors:** at most 64 open log files for all drains on a server, each rotated file it still holds included. A drain that needs more reads its containers in turn.
- **Elsewhere through Docker's API.** A container on another driver with dual logging, or on an engine whose data root the agent can't read (rootless Docker), is followed through Docker's log API.
  - **ADR 0025's follow pool** gains a part for drains: at most 8 follows of all drains on a server, apart from the 16 readers' places, so neither takes the other's.
  - Each follow's buffer comes from the drain budget: 16 KiB for a frame, or 64 KiB for a terminal (TTY) container.
  - Containers past 8 aren't read, and the drain says which: "Docker logs 12 containers on web-2 with the local driver. Drains read 8 of them." with **Use json-file** (Docker settings, [ADR 0107](0107-docker-inventory-and-changes-on-a-server.md)).
  - A driver that dual logging can't read back (`none`, or dual logging off) is "unreadable" (section 8).
- **The journal** for Dockwell's own logs and the system log, through `journalctl -o json` with `--after-cursor`, under ADR 0067's rules and output fields.
- **The ingress's access log** to a file Caddy rolls, at 10 MiB and 2 kept (slice 4a). It's turned on only while a drain on that server sends access logs, and off again after.
- **Metrics** fold the shared loop's samples into minutes (section 7), kept in memory only, at most 15 minutes for each drain on a server.

**One logical identity for a container's record.** A container's live file, its rotated and compressed files and its kept log hold the same lines in different forms, at different offsets, with truncation and holes. So a position is the last record sent, named the same way wherever that record now sits:

- **A container record's identity** is the container's ID, the stream (`stdout` or `stderr`), Docker's timestamp in nanoseconds, and a sequence: how many earlier records of that container and stream share the timestamp, counted in the order Docker wrote them. Docker writes a container's records in order, and ADR 0025's archive copies them in that order with their timestamps, so the identity is the same in every form.
- **A physical hint goes with it:** the file's device and inode, its rotation generation and the offset, or the archive's file and its decompressed offset. The hint is only where to look first.
- **Resuming** reads the record at the hint and checks its identity. If it doesn't match, as after a rotation, a compression or a handoff to the archive, the reader looks for the identity through the container's files from newest to oldest, then its archive. It resumes at the first record after it. "After" means a later timestamp, or the same timestamp, stream and a higher sequence.
- **Continuity or a gap.** If the identity is found, nothing was missed. If it isn't, and the oldest record left is later than it, the lines between are gone: one `GAP_UNKNOWN`, from the position's time to the oldest record's. The same holds for:
  - a hole in the archive (ADR 0025's marker);
  - a file truncated under the reader;
  - a kept log that starts after the position.
- **A replaced container** under the same name is a new container ID, so it's a new source, read from its start.
- **A partial line** isn't passed. The position stays before it until the line is whole, and a restart reads it again.

**Other sources' positions:**

| Source | Identity | Continuity |
| --- | --- | --- |
| The journal | The boot ID and the journal's cursor | `--after-cursor`. A cursor the journal no longer has, after a vacuum, is a `GAP_UNKNOWN` from its time to the oldest entry. |
| `/var/log/messages`, where there's no journal (ADR 0067) | The file's device and inode, the offset, and a hash of its first 256 bytes, which tells a copytruncate or a reused inode | Rotation by rename is followed through the held descriptor. A copytruncate, a file that shrank, or a first line that changed is a `GAP_UNKNOWN`, read on from the new file's start. |
| The ingress's log | The file's device and inode, and the offset | As `/var/log/messages`. |
| A container through Docker's API | The container's ID, a time, and how many lines share it (ADR 0025) | **Outside the guarantee.** Lines that share a time are counted, and a count kept across a restart can land early or late if Docker gave that time to more lines meanwhile. Each resume of such a follow can send a line twice or miss one, and is counted as `AMBIGUOUS`. The drain's page says these containers are sent "without a guarantee", with **Use json-file**. |

**Checkpoints.**

- **The first position is written before the first send.** A restart then resumes there, and doesn't jump to a new end and skip what came between.
- **After every batch the endpoint accepted,** the position is written to `<data>/agent/drains/<drain>.pos` and renamed into place. It's synced to disk at most once a second. The file is `0600` in the agent's `0700` data folder and holds no log text.
- **Filtered-only progress has its own trigger.** A line below `min_level`, one cut, and one an endpoint refused for good are counted and passed. When nothing has been sent for a while but records were passed, the position is written after 10,000 such records or 30 s, whichever comes first, so a quiet drain over a noisy service doesn't read them all again after a restart.
- **A write that fails** stops reading for that drain on that server, and says why (section 8).

**The guarantee, said plainly.**

- **Logs from Docker's files and the journal are sent at least once,** on three conditions:
  - the agent can write its checkpoint;
  - the source still holds the records when the drain reaches them;
  - the drain's grant hasn't ended (section 3).

  Containers read through Docker's API are outside it, as above.
- **Duplicates are possible:**
  - **If the agent stops,** the one batch in flight, as its checkpoint is renamed after each accepted batch;
  - **If the machine loses power,** up to a second of accepted batches, as the checkpoint is synced once a second.

  Each log record carries `log.record.uid`, a hash of its logical identity, so a store that deduplicates can. Loki drops exact repeats itself.
- **Order holds** within one source, not across sources.
- **Metrics lose minutes** that were in memory when the agent stopped, and those it didn't sample while it was down. They're counted as section 7 says.
- **Where the source's history is gone,** the size of the gap can't be known. It's counted as one `GAP_UNKNOWN` with its start and end times, never as a number of lines Dockwell can't know. Where a count is known, as a refused batch, it's counted exactly.

### 5. One memory budget, batching, delivery and what's dropped

- **One budget for the server.** All drain work on an agent shares one budget of **4 MiB**, counted by a reservation each part takes before it allocates. That covers:
  - batch buffers;
  - the compressor and decompressor;
  - TLS connections;
  - masking matchers;
  - metric minutes;
  - Docker API follows;
  - read buffers.
- **What a drain reserves** when admitted, against that budget:
  - a batch filling, 256 KiB;
  - a batch in flight, compressed, up to 256 KiB;
  - its connection with TLS, 64 KiB;
  - its metric minutes, 128 KiB from slice 2.

  That's about 0.7 MiB.
- **What's shared, reserved once:**
  - one gzip writer using the standard library’s Huffman-only mode and one gzip reader for rotated files, used in turn. On Go 1.27.3 the writer takes about 327 KiB and reserves 384 KiB. It trades compression ratio for a smaller workspace;
  - one 128 KiB physical JSON line buffer for escaped text and up to 64 KiB of joined fragments per output stream;
  - the matchers, at most 512 KiB (section 6);
  - the 8 Docker API follows' buffers, at most 512 KiB with terminal containers.
- **Admission.** A drain whose reservation doesn't fit isn't admitted on that server. Its plan is refused, and an existing one's state says why. Slice 1's cap of 2 drains follows from the budget, with room for what slice 1 measures. A later slice raises it only after `make budgets`, `make small-host` and `make logs-load` measure more drains, with a stalled endpoint and with 128 containers.
- **Each slice reports** the agent build's binary size, its idle RSS and `make logs-load`'s peak against main's, in its pull request.
- **Batches** close at 1,000 records, 256 KiB of uncompressed payload, or 2 s, whichever comes first, and are compressed with the shared gzip writer. That's within every provider's limits below.
- **The pace is shared fairly,** as ADR 0025's reading is. A drain's `pace` on a server is divided evenly between the services it reads, and a quiet service's unused share goes to the rest. One flooding service can't stop the drain carrying another's lines. A drain's reading also counts against ADR 0025's 64 MiB/s ceiling for the server.
- **A drain that is slow falls behind; it doesn't drop.** Reading stops while a batch waits, and the position stays. What's lost is only what its source loses meanwhile (section 4's guarantee).

**Acknowledgement, by protocol.** A batch is accepted only by what its protocol says, never by the connection taking the bytes:

| Protocol | Accepted | Partly accepted | Sent again | Refused for good |
| --- | --- | --- | --- | --- |
| OTLP over HTTP | 2xx, with no `partial_success` | 2xx with `partial_success.rejected_log_records` or `rejected_data_points` above 0: the rest counts as sent, the rejected as `REJECTED` | 429, 502, 503, 504, a timeout or a broken connection | any other 4xx, after the split below |
| OTLP over gRPC | `OK` in the trailers, with no `partial_success` | as over HTTP | `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `ABORTED`, `OUT_OF_RANGE`, `DATA_LOSS`, `CANCELLED`, and `RESOURCE_EXHAUSTED` only with `RetryInfo` | any other code |
| Loki | 204, and nothing else | none: Loki refuses a push whole | 260 (Loki's answer while ingestion is blocked for the tenant), any other 2xx but 204, 429, 5xx, a timeout | 400 (too old, out of order, a line or labels too long) |
| Datadog logs | 202 | none | 408, 429, 5xx | 400, 413 after the split |
| Datadog metrics | 202 with no `errors` | 202 with `errors`: each named series as `REJECTED` | 408, 429, 5xx | 400, 413 after the split |
| JSON lines | 2xx | none | 408, 429, 5xx | any other 4xx |
| Syslog over TLS | **No receipt.** A message written to the connection counts as sent. | | the batch whose write failed | |

- **A response body is read up to 16 KiB** and parsed for what the table needs: OTLP's `partial_success` counts and Loki's or Datadog's reason, matched to a code such as `too_old`. Its text is never kept, logged or shown, as it may repeat what was sent.
- **A refusal for good** of a batch over one record splits it in two and tries each half once. A half refused again is dropped and counted as `REJECTED`, with the code.
- **Loki's success is 204 alone.** Loki answers 260 by default while an operator has blocked ingestion for a tenant, and drops what it was sent. So 260, and any 2xx other than 204, keeps the batch and sends it again with the waits below, with the state "Loki is blocking this tenant's logs." An installation set to answer 200 while it blocks can't be told apart from one that took the batch, and `docs/drains.md` says so.
- **Syslog is best effort,** and the plan and the drain's page say so: "Syslog has no receipt. Lines in flight when the connection drops can be lost."
- **Retries** wait 1 s, 2, 4 and so on up to 5 minutes, with jitter, or as long as `Retry-After` or `RetryInfo` asks, up to an hour. Nothing else is read meanwhile, so a down endpoint costs its reserved batch and a timer.
- **Authentication.** A 401 or 403, or gRPC's `UNAUTHENTICATED` or `PERMISSION_DENIED`, stops the drain on that server. It sends nothing until the connection's credentials change, or a check passes: a person's **Check**, or ADR 0099's scheduled check. It never tries on its own, so a revoked key can't lock an account. "Loki refuses the key. Nothing is sent until it's replaced." with **Replace key**. The position holds.
- **Provider limits,** which the encoders respect and the tests hold:

| Endpoint | Request | A record | Time |
| --- | --- | --- | --- |
| OTLP | the batch, 256 KiB before compression, under a collector's default 4 MiB for gRPC | the 16 KiB line | none of its own |
| Loki | the batch | `max_line_size`, 256 KB by default in Loki 3 | older than `reject_old_samples_max_age` (7 days by default) and outside the out-of-order window are refused, and counted |
| Datadog logs | 5 MB uncompressed, 1,000 records | 1 MB, past the 16 KiB cut anyway | up to 18 hours old: older lines are dropped as `TOO_OLD` and counted, before they're sent |
| Datadog metrics | 500 KB compressed, 5 MB uncompressed | | points up to 1 hour old and 10 minutes ahead: older minutes are dropped as `TOO_OLD` |
| Syslog | | 8,192 octets, the size RFC 5425 says a receiver should take | |
| JSON lines | the batch | the 16 KiB line | none |

- **A drain down for hours.** Positions hold, and Docker's files, the journal and the access log's file are the spool. When the endpoint comes back, the drain catches up at its pace, oldest first.
- **No disk spool.** A spool of Dockwell's own would duplicate what Docker already keeps on the same disk, and on a small server would compete with the apps for it. The cost is that a log that rotates faster than the endpoint's outage is lost, and that's counted as a gap and said.
- **Counts,** per drain, server and source, cumulative since the drain started there and kept in the position file:
  - `sent`;
  - `filtered`;
  - `cut`;
  - `REJECTED`, `TOO_OLD`, `AMBIGUOUS`;
  - `GAP_UNKNOWN`, with its times;
  - `METRICS_LOST`, in minutes.

### 6. Privacy, permissions and destinations

**Permissions.** A drain is an export: whoever reads the endpoint reads what it sends, after the person who made it has gone. So every drain asks all of these, of a session and a token alike:

- **Write scope:** a token that can propose and apply changes ([ADR 0016](0016-scoped-api-tokens.md));
- **An effective role of developer or above** in each project the drain reads ([ADR 0049](0049-roles-and-invites-by-project.md)). A viewer never exports;
- **Reach:** each project the drain reads is in the caller's projects ([ADR 0071](0071-api-tokens-narrowed-to-projects-and-a-role.md)), and the connection reaches it;
- **The logs grant** for log sources: a token needs `TOKEN_GRANT_LOGS`, and a session holds it by its role.

And, by what the drain reads:

| Reads | Needs, beyond the above | Applying |
| --- | --- | --- |
| One project's open environments | | The proposer, or anyone who could propose it |
| Any protected environment | | An admin or the owner, in a session, **with a passkey, even for their own change**. This is an exception to ADR 0049, where an admin applies their own change in a protected environment without one: an export outlives the change, and the passkey says a person meant it. A developer's plan waits. |
| More than one project, or a server selector | Install authority: an install admin | An install admin |
| Host metrics, containers Dockwell didn't make, ingress access logs, Activity | Install authority | An install admin |
| Dockwell's own logs and the system log | Install authority, **in a session, never a token**, as ADR 0067 holds for the journal they come from | The same, with a passkey |
| The audit log | The owner, in a session, never a token | The same, with a passkey |

- **When they're checked:** at proposal, at apply and at undo, by the strictest row the drain reads before or after. A protected environment is read as ADR 0049 reads it, by the stricter of before and after. They're checked again on every change to a connection a drain uses, as making each drain it affects.
- **A person who loses the role** doesn't take their drains with them. A drain is the project's or the install's, and its page says who made it.

**Masking.** Values Dockwell knows are secret are masked in what a drain sends, on the agent, before batching. This amends ADR 0025's "Nothing is redacted" for drains alone. A drain sends lines past Dockwell's permissions, to whoever reads the store, for as long as it keeps them. The panel's own reading is unchanged.

- **Each source is matched against its own values only.** A container's lines are matched against the secret values its service's spec used at **the revision that made the container**, as its binding records it (section 4), with the connections linked to it at that revision. That's never a set for the whole server, so one service's secret can't be found, or hinted at, in another's lines. The revision before it is matched too, as an app can still print a value it held before a rotation, from a volume or a cache.
- **A sealed history of values by revision.** The desired record keeps only the values the service runs with now (ADR 0054), so the agent keeps a history of its own for drains.
  - **Where:** `<data>/agent/masking/<service>`, sealed whole with AES-256-GCM under the desired cache's key, as desired records are, `0600` in the `0700` data folder.
  - **What:** for each revision a step applied on this server, the secret values its spec used and its linked connections' values, written in the same step, before the container starts.
  - **How long:**
    - a revision is kept while a container it made, or a kept log of one, still has lines a drain hasn't passed;
    - at most 8 revisions a service, and none older than 30 days;
    - at most 256 KiB a service and 4 MiB a server on disk.

    Past any bound, the oldest goes first, and the containers it made stop being sent.
  - **Only while a drain could use it:** a service that no drain on this server allows keeps no history, and the history goes with the drain's last forget.
  - **First authorization after a rotation.** The agent seeds the history from the authenticated desired revision. If that revision has a predecessor and its values are unavailable, the agent refuses that container. A redeploy can then use both the new revision and its seed. Containers with a missing predecessor stay blocked.
  - **Matchers** are built in memory from it, for the revisions of the containers being read now, and never written down.
- **No complete matcher, no export.** A container isn't sent when:
  - its binding has no revision, as for a container adopted or made before drains;
  - its revision's values have left the history;
  - the history can't be read.

  The drain says so, with the fix: "shop/api's containers on web-2 can't be masked, so they aren't sent. Redeploy it." with **Redeploy**.
- **Matched forms:** a value as it is, JSON-escaped, and URL-encoded.
- **The marker is anonymous:** `[masked]`. It names no variable, so the name of a secret doesn't leave with the line.
- **Matchers are bounded:** at most 512 KiB in memory for all on a server, from the drain budget. A service whose values don't fit isn't sent at all, and the drain says so: "shop/api isn't sent from web-2. Its secrets are too many to mask." Masking is never partial.
- **What isn't masked,** and the drain's page and `docs/drains.md` say it:
  - a value under 8 bytes, as it would mask common words;
  - a value split across two lines, as a multi-line print can;
  - any other encoding, such as base64, hex, or a value printed in part;
  - a secret Dockwell doesn't hold, such as one an app makes itself;
  - anything an app prints that isn't a known value.

  The sheet's line: "Values Dockwell knows are secret are masked. Anything else an app prints is sent as printed."
- **Personal data** is what apps print, and Dockwell can't tell it apart. For the ingress, where it can:
  - client addresses go masked to /24 and /48 unless `client_addresses` is `full`;
  - query strings are left off unless `query_strings` is on;
  - Caddy's own redaction of `Authorization`, `Cookie` and `Set-Cookie` stays, and Dockwell's filter of `key`, `code` and `state` applies whatever the option says.
- **Project drains carry no install-only facts.** Below an admin, a server is its name and state (ADR 0049), so a project drain's records name the server by `host.name` alone. `host.id`, `host.arch`, `os.type` and server labels go only in drains with install authority.

**On record.**

- Each drain change is on Activity with its plan.
- Each server starting or stopping a drain's log source writes `logs.read` once, with the drain as the actor's surface and the service or the server's system log as the subject. That's what ADR 0025 and ADR 0067 record for a reader, without the hourly repeat, as a drain is one standing reading. The agent reports services read from kept logs separately from its 1,024 live container counters. The control plane checks both against the grant and records one start per drain, server and service across restarts.
- Revealing a drain connection's values is ADR 0099's, an admin's with a passkey. A token never reveals one.

**Destinations.** The rules are ADR 0099's, held by one policy that the live check and the delivery both dial through.

- **One policy builder,** `netguard.DrainPolicy`, gives the `DialFunc` that every drain probe and every drain connection on an agent uses. It checks each address a name resolves to at connect time, so a name that resolves elsewhere between the check and a send gets nothing.
- **What it always refuses, and where each list comes from:**

| Refused | Read from |
| --- | --- |
| Loopback, link-local, multicast and unspecified addresses | Fixed |
| Metadata addresses (`169.254.169.254`, `fd00:ec2::254`, `100.100.100.200`) | Fixed |
| The server's own addresses, on every interface | The kernel, through netlink (`internal/netif`) |
| Docker's bridges and every Docker network's subnets | The agent's Docker, `/networks` |
| The link range, `10.233.0.0/16` | Fixed |
| The private network's ranges and every mesh peer's addresses ([ADR 0117](0117-a-private-network-between-servers.md)) | The agent's `MeshDesired` |
| The control server's addresses: what its name resolves to, and what it says of itself in the welcome | The agent's connection settings and the welcome |

  From the host, these reach Caddy's admin API, every project's ports and the fleet's own services, and a telemetry POST is aimed by a person.
- **Refreshed when its sources change:** on netlink's address and link events, on a Docker network event, on a new `MeshDesired`, and on each welcome. Before each connection opens, the dial checks the policy is current, and rebuilds it if a source changed since.
- **Fails closed.** If any source can't be read, as Docker not answering or netlink refusing, no drain connection opens on that server, and the drain says so: "web-2 can't tell which addresses are its own, so it sends nothing." with **Check again**.
- **A private address elsewhere,** such as a collector on the server's LAN, needs an install admin's approval: a drain that names one is applied by an admin, whoever proposed it. Until an admin approves the plan, its live check sends no credentials. It connects and completes TLS only, and says "Reachable. Credentials are checked once an admin approves."
- **Elsewhere:**
  - TLS with the certificate verified, or the connection's own CA for syslog;
  - no proxy from the environment, no user and password in a URL, no redirect followed.
- **A collector run as a Dockwell service on the same server** is named as a target, a service and a port, in place of a URL:
  - the proposer must be able to change that service's project, and an admin approves it where it's another project's;
  - the agent dials only the containers of that service ID, on that port, as Docker says at dial time, pinned to the identity the plan resolved;
  - TLS may be off for it alone.
- **Kept credentials follow their whole destination.** A connection's sealed values are kept on an edit only while every part they were saved for stays: the URL with its host, port and path, the protocol, the tenant, the site, the CA, and the header names. Changing any of them asks for every secret again, as ADR 0044 holds for alert channels.

### 7. Metrics: names, types, labels, resolution and cardinality

- **One minute,** for every metric, every endpoint. The minute is built from the shared loop's samples:
  - **Gap weighting:** each sample counts for the seconds since the previous one, and not past 2.5 times its interval, as ADR 0065 does. A minute with less than half its time covered isn't sent, which is a missing point, never a zero.
  - **Counter resets:** a counter that goes down was reset, by a reboot or a container's restart. The agent starts it again from that sample, with a new start time, and never sends a negative rate.
  - **Clock:** minutes are cut by the agent's wall clock and measured by its monotonic clock.
    - A wall clock that steps back skips the minutes it would repeat. One that steps forward leaves a gap.
    - The control plane compares the agent's clock with its own on connect. A difference over 30 s is a state, "web-2's clock is 3 minutes ahead", as times it sends would mislead.
  - **Missing cgroups:** container metrics need cgroup v2, as ADR 0065 reads them. On a server without it, or where a container's cgroup can't be read, container metrics aren't sent, and the drain says so.
  - **Lost minutes are counted once, on start.** The position file keeps the last minute each drain sent from this server. As the agent starts, every whole minute from the one after it to the one before the first minute it will build is `METRICS_LOST`, counted once. That covers both the minutes that were in memory and those it didn't sample while it was down. Minutes the 15-minute buffer let go while an endpoint was down were counted as they went, so they aren't counted twice.
- **Types by backend:**

| Kind of figure | OTLP | Datadog | JSON lines |
| --- | --- | --- | --- |
| A level, such as memory used | Gauge, with the minute's average; the minute's highest as `<name>.max`, a gauge | `gauge` (type 3), and `<name>.max` | `gauge`, with `avg` and `max` |
| A total, such as bytes read | Sum, cumulative and monotonic, with its start time | `count` (type 1), the minute's increase, with `interval` 60 | `counter`, cumulative, with its start |

- **Names follow OpenTelemetry's semantic conventions** where one fits, under `dockwell.` where none does. The same names go to every endpoint. Each row's attributes are bounded as stated:

| Metric | Type | Unit | Attributes, and their bound |
| --- | --- | --- | --- |
| `system.cpu.utilization` | gauge | 1 | |
| `system.cpu.load_average.1m` | gauge | 1 | |
| `system.memory.usage` | gauge | By | `system.memory.state`: `used`, `free` |
| `system.memory.utilization` | gauge | 1 | |
| `system.paging.usage` | gauge | By | `system.paging.state`: `used`, `free` |
| `system.filesystem.usage` | gauge | By | `system.device`, `system.filesystem.mountpoint`: at most 16 filesystems on whole disks (no tmpfs, overlay or bind mounts); `system.filesystem.state`: `used`, `free` |
| `system.filesystem.utilization` | gauge | 1 | the same filesystems |
| `system.disk.io`, `system.disk.operations` | sum | By, {operation} | `system.device`: at most 16 whole disks; `disk.io.direction`: `read`, `write` |
| `system.network.io` | sum | By | `network.interface.name`: at most 16 physical interfaces; `network.io.direction`: `receive`, `transmit` |
| `system.uptime` | gauge | s | |
| `container.cpu.usage` | gauge | {cpu} | the replica's identity |
| `container.memory.usage` | gauge | By | the replica's identity |
| `dockwell.container.memory.limit` | gauge | By | the replica's identity |
| `dockwell.service.replicas` | gauge | {replica} | `dockwell.health`: `healthy`, `unhealthy`, `starting`, `stopped`, all four sent |
| `dockwell.drain.sent` | sum | {record} | `dockwell.source`: at most 9 |
| `dockwell.drain.dropped` | sum | {record} | `dockwell.source`: at most 9; `dockwell.reason`: `filtered`, `cut`, `REJECTED`, `TOO_OLD`, `AMBIGUOUS`, `GAP_UNKNOWN`, `METRICS_LOST` |

- **Metric attributes are not log attributes.**
  - **A metric's resource:** `host.name`; with install authority also `host.id`; and for a service's metrics `service.name`, `service.namespace` (the project), `deployment.environment.name` and the replica's identity.
  - **A replica's identity is opaque and stable.** `service.instance.id` is the first 16 hex digits of an HMAC-SHA256, under a key of the drain's own, of the service's ID, the server's ID and the replica's number.
    - A deploy keeps it, and a move to another server makes a new one.
    - It names no server, so a project drain doesn't carry the server's ID.
    - Each drain's key is its own, made with it and sealed in its spec, so two drains' IDs can't be joined.
  - **Never on a metric:** container ID, container name, image and revision, which change with every deploy.
  - **A log record's resource** has the metric's, plus `container.id`, `container.name`, `container.image.name`, `dockwell.revision` and `log.record.uid`.
- **Cardinality.** At the bounds above, counted from the table once:

| Series | Most a server sends | With `.max` for each gauge |
| --- | ---: | ---: |
| Host: 56 gauges and 96 sums | 152 | 208 |
| Containers: 3 gauges a replica, up to 128 replicas | 384 | 768 |
| Replica health: 4 gauges a service, up to 64 services | 256 | 512 |
| The drain's own: 9 for `sent`, 63 for `dropped` | 72 | 72 |

  Every endpoint gets the `.max` series, as the types above say, so the right-hand column is what a server sends at most: 1,560, nearly all of it in a server that runs 64 services. The plan's estimate is what matters, from the inventory.
- **The plan states the series** a drain adds for its backend, computed before apply from each server's observed inventory: the disks, interfaces, filesystems, services and replicas it reports now. "About 740 series from 3 servers: 420 for hosts, 320 for apps." For Datadog, the plan counts as Datadog does, each name and tag set, `.max` included, and adds that Datadog bills metrics sent this way as custom metrics. Container metrics are off by default for a `datadog` connection.
- **Loki gets 5 labels** and nothing else as a label: `service_name`, `service_namespace`, `deployment_environment`, `host_name`, and `dockwell_source` (`container`, `journal`, `dockwell`, `access`).
  - The level, stream, replica, revision, container ID and `log_record_uid` go as structured metadata.
  - A Loki that refuses structured metadata (older than 3.0, or turned off) is found by the live check. Its drain sends the level as a sixth label and leaves the rest out, with the state "Loki doesn't keep structured metadata. Replica and revision are left out."
- **Datadog** logs carry `ddsource: dockwell`, `service`, `hostname`, `status` from the level, and `ddtags` with the project, environment, replica and source.
- **Syslog** uses RFC 5424:
  - APP-NAME is the service, cut to 48;
  - HOSTNAME is the server;
  - MSGID is the source;
  - structured data `[dockwell@32473 project="shop" environment="production" replica="1" uid="…"]`, with the record's `log.record.uid`. 32473 is the enterprise number RFC 5612 keeps for examples. Slice 3 keeps it, as none is assigned yet; this stays an open question.
  - Severity comes from the level.

### 8. Health, and surfaces

- **Agents report each drain's state** on the main stream as `DrainStatus`: every 30 s while it changes, and on connect. It carries:
  - the last batch accepted and its time;
  - the backlog, by time and by bytes, and whether it grew over the last 10 minutes;
  - the error now, if any, as a code;
  - the counts by source and reason.

  The control plane keeps the newest from each server in memory, and an agent sends it again as it reconnects, so nothing needs a table.
- **Each state has an action,** never a log to read, on the drain's row and page:

| State | Words | Action |
| --- | --- | --- |
| Sending | "Sending · 2 s behind" | |
| Growing backlog | "Behind by 14 minutes on web-2, and growing. Docker keeps about 40 minutes of api's logs at this rate." | **Raise pace** |
| Lost, size unknown | "Some of web-2's logs from 09:12 to 09:40 are gone. Docker rotated them before they were sent." | **Raise pace** |
| Refused key | "Loki refuses the key. Nothing is sent until it's replaced." | **Replace key** |
| Can't reach | "web-2 can't reach otel.example.com:443" | **Check again**, and **Copy 203.0.113.40/32** where an allowlist is the likely cause |
| Records rejected | "Loki rejected 120 lines from web-2 as too old." | **Show reasons** |
| Can't save its place | "web-2 can't save where it's up to, so it stopped sending. Its disk is full." | **Show disk use** |
| Unreadable driver | "Docker on web-2 logs api with journald, which drains can't read." | **Use json-file** |
| Not all read | "Drains read 8 of web-2's 12 containers on the local driver." | **Use json-file** |
| Not admitted | "web-2 has room for 2 drains." | **Show drains** |
| Not bound, or can't be masked | "shop/api's containers on web-2 were made before drains. Redeploy it to send its logs." | **Redeploy** |
| Ambiguous container | "web-2 runs 2 containers that claim to be shop/api, replica 1. Neither is sent." | **Show containers** |
| Without a guarantee | "Drains read 3 of web-2's containers through Docker's API, without a guarantee." | **Use json-file** |
| Loki blocking | "Loki is blocking this tenant's logs." | **Check again** |
| No address policy | "web-2 can't tell which addresses are its own, so it sends nothing." | **Check again** |
| Grant ended | "web-4 stopped sending from 12 Dec 09:00 to 14 Dec 10:00. Its grant ended while it was away." | |
| On hold | "Waiting for a plan: shop/production became protected." | **Review plan** |
| Best effort | "Syslog has no receipt. Lines in flight when the connection drops can be lost." | |
| Paused | "Paused" | **Resume** |

- **An alert.** A new default rule, `drain-failing` (warning, daily, ADR 0044's `alerts.defaults`), fires when one of these lasts 10 minutes on a connected server:
  - nothing has been accepted while there is something to send;
  - the backlog keeps growing;
  - there's a refused key, a lost place or a gap.

  It names the drain and the server, and the panel links the fix above.
- **The live check,** from each server in scope, at plan, at apply and on **Check**:
  - it sends one record tagged `dockwell.check` with a random ID, and reads the acknowledgement as section 5 does;
  - for Loki it also asks `/loki/api/v1/labels`, which tells whether the key can read; a key that can says so as a state: "This key can read logs too. A key that can only send is safer.";
  - for Datadog, `/api/v1/validate`.
- **The panel:**
  - **Settings → Integrations gains "Log and metric drains"**, beside Object storage, with a row for each drain: its endpoint's host, what it sends, its scope and its state. **Add drain** opens a sheet.
  - **The sheet:**
    - a connection picker, with **New connection** and its kind's form inline;
    - the sources as checkboxes, with container logs on;
    - the scope, defaulting to the project the sheet was opened from, or every project from Settings;
    - the minimum level.

    Pace and access log options sit under **More**. The check runs as the connection is chosen. The plan lists the services and servers the allowlist resolved to, the series, the keys' places and the passkey it will ask for.
  - **An app's Logs tab** says where its logs go in one line in its head: "Sent to Loki (loki.example.com)". Anyone who reads the logs sees it, so nobody is surprised that a line leaves. **Drains** opens the drain for whoever may see it.
  - **A server's Overview** gets a row under its facts: "2 drains · Sending", with the worst state first.
  - **The mock comes first.** No design mock draws drains. Slice 1 adds the section and sheet to `Settings-Integrations.dc.html` and a phone variant, from the design system's components, before building them.
- **The API:**
  - `DrainService.ListDrains` and `GetDrain`, with each server's status, are reads by the rules of the row a drain falls in, as above;
  - `CheckDrain` runs the live check on a saved drain or a form;
  - changes go through `ChangeService`.
- **The CLI,** generated from the API:
  - `dockwell drains list|get|check`
  - `dockwell drains create NAME --connection loki-main --send container-logs --project shop --environment production`
  - `dockwell drains update|pause|resume|delete NAME`
  - `dockwell connections create loki-main --kind loki --url https://loki.example.com/loki/api/v1/push --password-file -`
- **Docs:** `docs/drains.md` covers:
  - each kind and its acknowledgement;
  - the record formats, and `https_json`'s schema and signature (as `docs/webhooks.md`);
  - the labels and metric names;
  - the guarantee, and what isn't masked.

  `docs/security/logs.md` gains what a drain sends and what it masks.

### 9. Numbers, migration and capabilities

- **Proto block 770 to 779.** The highest used block on shared messages is 760 to 769 (ADR 0140). Nothing on main or any open branch uses 770 to 779 (checked on 2026-12-16 at `57c288d62`). New messages number from 1.
  - `resource/v1alpha1/specs.proto`:
    - `ConnectionSpec.otlp` 770, `loki` 771, `datadog` 772, `syslog` 773 and `https_json` 774, each a message of its kind's parts;
    - `LinkKind` `LINK_KIND_OTLP` 770, `LINK_KIND_LOKI` 771, `LINK_KIND_DATADOG` 772, `LINK_KIND_SYSLOG` 773, `LINK_KIND_HTTPS_JSON` 774;
    - `DrainSpec`, a new message, with its allowlist as `DrainAllow`;
    - `AlertRule.Condition` `CONDITION_DRAIN_FAILING` 770.
  - `v1/connection.proto`: `CheckConnectionRequest` 770 to 774 by kind, and `ConnectionInfo.drains` 775, the drains that use it.
  - `v1/drain.proto`: `DrainService` and its messages, numbered from 1.
  - `v1/change.proto`: `ChangeSummaryKind` 770 ("Send shop's logs to Loki").
  - `v1/event.proto`: `EventKind` `EVENT_KIND_DRAIN` 770, and `Event.drain` 770 for a drain's state changing (failing, recovered, losing).
  - `agent/v1/agent.proto`:
    - `Hello.drains` 770, with the kinds and sources the agent can send and its drain budget;
    - the agent's `DrainStatus` stream message at 771;
    - `DrainCheckCall` 772 and its answer 773;
    - `DrainGrant` 774, the control plane's renewal of each drain's grant on this server, with its expiry.
  - The drain itself travels in `DesiredResource` as any resource does, with no new field. Its replica-identity key is a sealed field of `DrainSpec`, made by the plan that creates the drain and never shown.
  - The binding records and the history of secret values are the agent's own files, with no wire message.
- **Migration.** Slices 1 to 3 add none: drains and connections are resources, health is in memory, and positions, bindings and the masking history are agents' files. Slice 4b uses migration 0089 for the control plane's export outbox. Activity isn't one table: its events come from `audit_events` and from `changes`, and `UpdateEvent` rewrites an audit row after it was written. A sequence on inserts alone would miss both, so:
  - **`drain_exports`** holds one entry for every mutation of something a control-plane drain exports:
    - an audit event inserted;
    - an audit event rewritten by `UpdateEvent`;
    - each change of state Activity shows, such as a change being proposed, applied, failing or undone, and updates to its CI deploy origin and status.

    Each transition is written in the same transaction as the mutation. Step progress marks the change in `drain_progress` in that transaction. The next sender turn samples its latest progress, unless a transition already included it.
  - **Content is immutable.** An entry holds the record as it will be sent: the `Event`, or the audit event, as it stood after that mutation, with the ID of what it's about and whether it's new or a rewrite. A later rewrite is a later entry, never an edit of an earlier one, so what was sent and what's owed never disagree.
  - **Ordered.** Each entry's `seq` is given under the store's one writer (SQLite's, and Postgres's advisory write lock, as ADR 0065's writes use), so `seq` is commit order, with no gap a later commit fills.
  - **Written only while it's needed.** Entries are written only while at least one control-plane drain exists. A new drain starts at the sequence's end, written before its first send.
  - **`drain_positions`** holds each drain’s place per source, including its run, epoch, last settled `seq`, time and health. The sender saves it before sending and after each receipt.
  - **Pruning.** An entry goes once every drain has passed it. One older than 30 days goes regardless. A drain still behind it then counts the exact number of entries it lost, from the source ordinals.
  - **One sender, fenced.** A lease row names the sending control plane and an epoch, which goes up each time another takes the lease. Every write to `drain_positions` carries the epoch, and is refused if the epoch moved. So a control plane that lost the lease, and doesn't know yet, can send a batch twice, but can't move a position or skip entries.
  - **Restarts.** A restart, or a new sender, reads on from `drain_positions`, so a batch in flight at the stop is sent again: at least once, with the same stored `log.record.uid`. New entries use independent ULIDs because a restore can reuse sequence numbers.
- **The agent build** gains `internal/drain` (sources, positions, batching, pace, the budget and masking) and `internal/drain/otlp`, `loki`, `datadog`, `syslog` and `jsonl` (encoders):
  - **No OpenTelemetry SDK and no generated OTLP types.** `internal/drain/otlp` writes OTLP's protobuf with `protowire` from Go structs of its own, so the agent registers no OTLP descriptors. The agent's own protocol's descriptors already hold about 2.1 MB live (ADR 0060). Tests check its bytes against `go.opentelemetry.io/proto/otlp`, which only tests import.
  - **OTLP over gRPC is gRPC's framing over the standard library's HTTP/2,** in `internal/drain`: the batch's reserved bytes behind the 5-byte prefix, compressed by the shared Huffman-only writer, with the status read from the trailers and `partial_success` from the one response message, inflated within a 64 KiB reservation when a server answers in gzip. connect's gRPC client was the plan, but it marshals each message into buffers of its own pool and compresses with default-level gzip writers of its own, neither within section 5's budget. The agent links no new package or module for it.
  - **gzip is the standard library's.**
  - `cmd/dockwell/build_test.go` lists the new packages, and no new module.
  - **The sampling loop** moves from the stream into a package of its own in `internal/agent`, read by both.

### 10. Tests and budgets

- **Each slice's gate is measured on the agent build, as the scripts measure, against main's build beside it.**
  - **`make logs-load`** keeps its limits: 40 MB peak, one core for one reader of a flood and 150% for its 20 followers, with stats on time throughout.
  - **Requested is not admitted.** Main's run of 20 followers is 20 follows from one reader, and ADR 0025 admits 8 of them, as one reader holds 8 places at most. Drains have a pool of their own: at most 8 Docker API follows on a server, shared by its drains, apart from the 16 readers' places. Each run below says both.
  - **The fake engine writes `json-file` files** as Docker does, rotation and compression included, so drains read files there, as on a real server. One run makes them unreadable, so the drains fall back to the API pool.
  - **The runs,** each with the drains slice 1 admits (2), on a server of 128 containers flooding their logs:

| Run | Reader follows requested / admitted | Drain sources requested / admitted | Memory | CPU of one core |
| --- | --- | --- | --- | --- |
| Two drains on files, one reader | 1 / 1 | 256 containers on files (128 each), read in turn within 64 descriptors | at most 40 MB | at most 125% |
| Two drains on files, 20 followers from one reader | 20 / 8 | the same | at most 40 MB | at most 175% |
| Two drains through the API, 20 followers | 20 / 8 | 256 API follows / 8, shared by both drains | at most 40 MB | at most 175% |
| One drain's endpoint stalled for the whole run, one reader | 1 / 1 | 256 on files; the stalled drain reads nothing past its reserved batch | flat, within the 4 MiB budget | at most 125% |
| Input held above the pace for the whole run | 0 / 0 | 128 on files | at most 40 MB | at most 100% |
| The endpoint coming back | 0 / 0 | 128 on files, catching up at the pace | at most 40 MB | at most 100% |

  - **What each run must also show:**
    - the stalled drain's position holds, and the other drain keeps sending;
    - above the pace, the backlog grows and its state says so. Once Docker rotates past the position, one `GAP_UNKNOWN` is counted and no line is sent twice;
    - a third drain is refused admission, with its reason.
  - **`make budgets`** gates plain idle RSS at 40 MB for the agent and 250 MB for the control plane with its agent. When both builds support drains, a separate row compares agents sending to one idle log drain on a local TLS sink. The target for that comparison is under 1 MB over main's. Otherwise the summary explains why it was skipped.
  - **`make small-host`** runs with two drains on, one stalled, and keeps its gates.
  - Each slice's pull request states binary size, idle RSS and these peaks against main's.
- **Real services in CI.** `scripts/drain-tools.sh <dir>` fetches pinned releases of Loki and the OpenTelemetry Collector, as `scripts/ingress-tools.sh` fetches Caddy. Tests run against them when `DOCKWELL_TEST_LOKI` and `DOCKWELL_TEST_OTELCOL` name them. CI sets both and fails the job if any skips. The real Collector test exercises full acknowledgement. The [pinned v0.136.0 OTLP logs receiver](https://github.com/open-telemetry/opentelemetry-collector/blob/receiver/otlpreceiver/v0.136.0/receiver/otlpreceiver/internal/logs/otlp.go) returns an empty export response or a request-level error. Filtering records in a processor cannot produce a partial-success receipt. TestReceipts uses a synthetic protobuf response to check that rejected records are counted.
- **On real Docker** (CI's Docker job, `TestDrain...OnRealDocker`):
  - rotation with compression while a drain is behind;
  - a line over 16 KiB in fragments, masked across them;
  - a container removed mid-read and finished from the archive, its position found there by its logical identity;
  - a position found again after its file rotated and was compressed, and a `GAP_UNKNOWN` where it rotated away;
  - a file truncated under the reader;
  - an agent restart mid-batch, sending again at most the last batch;
  - a hand-made container with the same Compose labels and name as a service's replica, never opened;
  - the `local` driver's fallback, and `none` read as unreadable.

### 11. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: container logs to OTLP over HTTP and to Loki, from each agent.**
   - What it does:
     - the `otlp` (HTTP) and `loki` connection kinds, with templates, the live check, and the "serves no app" rule;
     - the `drain` resource with its allowlist for one project and for several, re-authorization, and placement with the allowed services;
     - section 6's permissions, passkeys and destination rules;
     - the server's drain budget, admission at 2, and the bounds on descriptors, watches, decompression and follows;
     - the agent's binding records, written by every step that creates, adopts, moves or removes a container, and kept with archives;
     - the file reader with logical record identities, fragments, rotation, truncation and the archive, and the API fallback in its own pool, outside the guarantee;
     - checkpoints after each accepted batch, and on filtered-only progress;
     - pace, batching, acknowledgement by protocol (Loki's 204 alone), retries and the authentication stop;
     - masking per source and revision, from the sealed history, with the archive and API readers masking before they cut;
     - the shared destination policy, failing closed;
     - grants that expire after 7 days, and the forget on removal;
     - the counts, `DrainStatus`, the states, and `drain-failing`;
     - `logs.read` on start and stop;
     - the Integrations section, sheet and mock, the app's Logs line, the server's row, the CLI, and `docs/drains.md`.
   - Proto: `ConnectionSpec` and `CheckConnectionRequest` 770 and 771, `LinkKind` 770 and 771, `DrainSpec`, `DrainService`, `AlertRule.Condition` 770, `ChangeSummaryKind` 770, `EventKind` and `Event.drain` 770, `ConnectionInfo.drains` 775, agent 770 to 774.
   - Packages: `internal/drain`, `internal/drain/otlp`, `internal/drain/loki`, `internal/agent` (the drain's runner, placement, bindings, the masking history and grants), `internal/agent/logs` (the shared line cut, level and follow pool, fragments put together before masking in every reader, and a file reader), `internal/netguard` (`DrainPolicy`), `internal/resource/drain`, `internal/resource/connection`, `internal/revision` (the allowlist, placement, re-authorization and the permission rows), `internal/control/drains`, `internal/alert`, panel, CLI.
   - Tests:
     - **Encoders and acknowledgement:** encoders against generated OTLP types and Loki's push format; OTLP's partial success counted; Loki's 400 reasons matched without keeping text; Loki's 260 and a 200 kept for retry.
     - **Positions:** a logical identity found again after rotation, compression and the archive handoff; a reused inode; truncation; a hole in the archive as `GAP_UNKNOWN`; a partial line at a restart; a replaced container; the first position written before the first send; filtered-only progress written after 10,000 records or 30 s; `/var/log/messages` across a rename and a copytruncate.
     - **Bindings:** a create, a replace, a rollout's two containers, a preview, an adoption bound only once its change applies, a move, and a reused name; a hand-made twin and two claimants refused unopened; a container from before drains refused with **Redeploy**.
     - **Pace and retries:** the pace's fairness, with a flood beside a service of 100 lines a second losing none of it; retries with `Retry-After`; a refusal's split; a 401 sending nothing until the key changes or a check passes.
     - **Masking:** as-is, JSON-escaped and URL-encoded values; a value across Docker's fragments and across the 16 KiB cut; another service's value never matched; the producing revision's and the one before it matched after two rotations in a day; a container whose revision left the history, or has none, not sent; the history's count, age and size bounds; the archive and API readers masking before they cut; short values skipped; a service whose values don't fit not sent.
     - **Authorization:**
       - the allowlist keeping an unlisted container unopened, its kept log included;
       - a new service added only by a plan whose proposer passes the checks;
       - an environment turned protected putting the drain on hold;
       - a developer's drain in production waiting, and an admin's own asking a passkey;
       - a token without the logs grant, or with read scope, refused;
       - a revoke reaching a connected agent at once, and an offline agent at its reconnect, before anything else;
       - an offline agent stopping at its grant's end, erasing the key, and reading on from its positions once renewed;
       - one service removed from a drain, with the drain's other sources and positions kept.
     - **Destinations:** the shared policy refusing loopback, the server's own addresses, bridges, the link range, metadata, the control server and mesh peers, at check and at send alike; the policy rebuilt on an address, network and mesh change; no connection while a source can't be read; a private address's check sending no credentials before an admin approves; a changed URL asking for the key again.
     - **Budgets:** `make logs-load`, `make budgets` and `make small-host` as section 10, and the real Loki, Collector and Docker tests.
   - e2e: `web/e2e/drains-flow.ts`, with a sink on the stand:
     - add a Loki connection and a drain for one project from the app's Logs tab;
     - see the check pass, and the plan's services, servers and lines;
     - apply, and see a line the app printed arrive at the sink with its secret masked as `[masked]`;
     - stop the sink and see the backlog, then the alert;
     - start it and see the state recover.

     Shots on desktop and phone.
2. **Slice 2: metrics, and OTLP over gRPC.**
   - What it does:
     - the shared sampling loop, independent of the control connection;
     - host and container metrics as section 7, with gap weighting, counter resets, the clock rules and missing cgroups;
     - minutes in memory within the budget, and the series estimate from the inventory in the plan;
     - OTLP's gRPC protocol with its trailers and partial success;
     - the drain's own `dockwell.drain.*` metrics.
   - Proto: `CheckConnectionRequest` 770 takes gRPC.
   - Tests:
     - names, types and attributes against the tables;
     - project drains carrying no install-only attributes;
     - a counter reset by a container's restart and by a reboot, never a negative rate;
     - a minute half covered and one not sent;
     - the wall clock stepped back and forward;
     - samples kept while the control stream is down;
     - the series bound at 128 containers, 16 disks, 16 filesystems and 16 interfaces;
     - a deploy keeping a replica's opaque ID, a move making a new one, and two drains giving the same replica different IDs;
     - `METRICS_LOST` counted once after a restart, for minutes in memory and minutes not sampled, and not again for minutes the buffer already let go;
     - the estimate against the series a sink then receives;
     - the Collector over gRPC, partial success included.
   - e2e: the slice 1 flow adds metrics and sees the series in the plan and a host metric at the sink.
3. **Slice 3: Datadog, syslog over TLS, and JSON lines.**
   - What it does:
     - the three kinds, their encoders, checks, templates and acknowledgement;
     - Datadog's `count` and `gauge` types, its time limits, and the custom-metric line in the plan;
     - syslog with RFC 5425 framing, a CA of its own, the 8,192-octet cut, and its best-effort words;
     - JSON lines signed as webhooks are.
   - Proto: `ConnectionSpec` and `CheckConnectionRequest` 772 to 774, `LinkKind` 772 to 774.
   - Tests: each encoder against recorded requests from the providers' documentation, Datadog's partial `errors` counted, a TLS syslog receiver in the test that drops the connection mid-batch, the signature checked as `docs/webhooks.md` says, and lines and minutes past Datadog's time limits dropped and counted.
   - e2e: the flow sends to a JSON lines sink and checks a signed body.
   - **As built.** Where this record left a choice open:
     - **One pipeline.** `Batch` writes each record in the connection's format (`drain.Format`): OTLP, Loki, Datadog, syslog or JSON lines, straight into its reserved bytes, with names and values put together on the stack, so an encoder holds nothing per record. `Sender` sends them, and `Ack` reads each kind's receipt by section 5's table. Datadog's logs take 202 alone, and any other 2xx is sent again. Datadog's series receipt is read in place within the batch's 16 KiB: each entry of `errors` is one series refused, at most the batch's count, and a receipt cut at 16 KiB counts what it holds.
     - **Datadog.** Logs go to the site's `/api/v2/logs` intake and metrics to `/api/v2/series`, gzipped. `status` maps `warn` to `warning`, `fatal` to `critical`, and `trace` to `debug`. A tag is cut to 200 characters on a character boundary, with a comma made an underscore. Series carry no unit, as Datadog takes only units of its own. A `count` is the minute's increase, which the folder keeps beside a sum's cumulative value (`otlp.Point.Max` for a sum), from its first sample in its first minute and from zero after a reset. The check asks `/api/v1/validate` first, and sends nothing with a refused key. For Datadog, container metrics are off until a person turns them on, and a drain of every project starts with host metrics alone.
     - **Time limits.** A line older than 18 hours, and a buffered minute whose point is more than an hour old or ten minutes ahead, are counted as `TOO_OLD` before anything is sent, checked again before every attempt, as a retry's wait can age them past it: `DrainCounts.too_old` (10) and `DrainMetrics.too_old` (7), and the drain's own `dockwell.drain.dropped`.
     - **Syslog.** Facility user-level, timestamps to the microsecond in UTC, no byte order mark, and printable ASCII alone in HOSTNAME, APP-NAME (48) and MSGID. A line past 8,192 octets is cut on a character boundary and counted as cut. `ConnectionSyslog` gains a token, its element and its parameter, sent as a structured data element of its own before Dockwell's, as Better Stack reads `[logtail@11993 source_token="…"]`; the Better Stack template fills both names. A CA of the connection's own is trusted in place of the public roots, never beside them. A write that fails closes the connection and sends the batch again on a new one. The batch written on it before, whose arrival nothing can tell, is one `GAP_UNKNOWN` with its first and last records' times, saved at once with the failed batch still unsent. The host is a DNS name or an IP address and nothing more. A token needs both its names, each an RFC 5424 SD-NAME, and the element is never `dockwell@…`; without them no token element is written.
     - **JSON lines.** The schema is in `docs/drains.md`: a line `{"type":"log", "time", "level", "body", "resource", "attributes"}` for a record, and `{"type":"metric", "time", "name", "unit", "kind", ...}` for a point, a gauge with `avg` and `max`, a counter with `value` and `start`. Metrics go to the same URL as logs. Bodies go uncompressed, so the signature is over the bytes a receiver parses. The signature is `internal/webhook`'s, which the alert webhook calls too.
     - **Checks.** A connection's check sends what its drain sends, from the form (`CheckConnectionRequest.drain_sources` 776) or, for a saved connection, from the drains on it, so a destination of metrics alone isn't checked with a log record. The metric check's point has fixed attributes, so a backend that keeps or bills a series for each name and attribute set, as Datadog does, holds one for a drain's checks; the check's ID goes with its log record. A panic inside a connection check fails that check, logging its stack and no record or secret, and the agent runs on: the one recover around drains.
     - **Headers.** Each format reserves the headers it sets itself: an OTLP connection to Datadog's OTLP intake sends `DD-API-KEY`, and a JSON lines connection never sets `Dockwell-Signature`.
     - **Change key** for JSON lines rotates whichever secret the connection has, the header's value, the signing secret or both, as `ConnectionInfo.drain_header` (776) and `drain_signs` (777) tell the panel.
     - **Compatibility.** An agent says `datadog`, `syslog` and `https_json` in `Hello.drains`. A grant for them is sealed under `spec3`, and kept in the grant file's `Third`, so an agent before slice 3 neither is sent one nor finds one on disk after a downgrade.
     - **Bounds,** in `internal/drain/budget.go` beside the byte model, the plan and the agent reserving by the same `ShapeOf`:
       - a syslog connection's CA: at most `MaxSyslogCA` (16 KiB) of PEM, reserved as `SyslogCABytes` (64 KiB) with its connection;
       - a JSON lines signature: `SignBytes` (1 KiB), as the HMAC reads the secret in place, whatever its length;
       - Datadog: a second TLS connection, `TLSBytes` (64 KiB), as its logs and its series go to two hosts; its receipt is read in place;
       - a record: each encoder's size bound is checked before it writes, so the batch never grows past its 256 KiB; a syslog frame is at most 8,197 octets;
       - a receipt: 16 KiB, read into the batch's own buffer;
       - a TLS handshake, syslog's included: `HandshakeTimeout`, 10 s;
       - Datadog's limits: a batch is within 5 MB and 1,000 records of logs, and within 500 KB gzipped of series, which `TestSliceThreeBounds` holds.
4. **Slice 4a: a server's own sources, from each agent.** Dockwell's own logs, the system log and ingress access logs. Containers Dockwell didn't make are slice 4c.
   - What it does:
     - journal sources with boot ID and cursor, and `/var/log/messages` where there's no journal;
     - Caddy's access log turned on to a rolled file while a drain wants it, with masked addresses and no query strings by default;
     - server selectors resolved to server IDs;
     - the permissions table's rows for these sources, with session-only sources refused to tokens.
   - Proto: `DrainSpec.query_strings` 12, `client_addresses` 13, `servers` 14 (`DrainServer`, a new message numbered from 1) and `server_selector` 15; `CheckDrainRequest.server_selector` 7. No migration.
   - Tests:
     - the journal's cursor across an agent restart, a reboot and a vacuum, the vacuum counted as `GAP_UNKNOWN` once across a restart, with a stand-in `journalctl`;
     - `/var/log/messages` across a rename, a copytruncate, a reused inode and a rotation gone before it was read;
     - Caddy's access log on and off with no restart of the ingress (real Caddy, `DOCKWELL_TEST_CADDY`);
     - masking of addresses and dropping of queries;
     - a token refused for the system log and Dockwell's own logs, and the session's apply asking a passkey;
     - a server leaving a selector holding the drain, and one coming to match it waiting for a plan.
   - e2e: an admin adds a server-selector drain of the system log with a passkey, and sees a journal line at the sink.
   - **As built.** Where this record left a choice open:
     - **Sources.** `dockwell-logs`, `system-log` and `access-logs` (`internal/drain/sources.go`). Each is read on a server the drain's `servers` names, keyed in the drain's positions, counts and `logs.read` as `server:<source>` where a service's ID would be. The drain's own series count every source, nine at most. Each source reads only what its own allowlist names: a service's containers only for container logs, whatever services the allowlist names for metrics.
     - **Servers.** `DrainSpec.servers` holds the server IDs the plan resolved, each with `source_approvals`: the revision that began each source's run on it, as a service's `approval_revision` does. A selector of no labels, as blanks are, is refused wherever a drain's servers are resolved, as it would read every server. A stored spec that names a source this build doesn't know, as the retired `unmanaged-logs`, is held and never granted. A source with no approval on the server isn't granted there: nothing of it is read, listed or positioned (gate B, `approvalOf` in `internal/agent/drain_gates.go`, the one place an agent reads approvals, for this server alone). A source turned off and on again, or a server added, starts a run of its own, so an agent that missed the change in between reads nothing from before; a source that stayed on keeps its run. `server_selector` is a label selector (ADR 0091). With no selector, the servers named; with neither, every server now. Each server pins `host_revision`, its labels' revision at the plan: a label edit refreshes the grants at once, and a server that left the selector at any revision since, or the fleet, holds the drain, even once it's back in it, until a new plan, which stamps a new approval. The planner's record of that decision is keyed by the selector, normalized, so one drain's selector never decides for another's. One that comes to match waits for a plan. A server's sources go to it in its grant, with the other servers left out.
     - **Positions at the grant** (gate C, `startOf`). A position is only where reading starts: every record read of a server source, at every read, is compared with its grant's time, to the nanosecond, as it's read (`collectFile` and `collectJournal`), whatever the position, however many records were passed before and across a restart. One before it is passed, as a filtered line is, never counted as a gap; one with no time of its own, a journal entry's as a file's, is passed and counted as cut. A syslog line's time is its second, in the server's local time zone as traditional syslog writes it, with no zone of its own, so one in the grant's own second is passed as before it. The grant and its sources' first positions are one write of the checkpoint, before anything is read. The journal's is the grant's time. A file's is where it ended before the grant's time was taken: the worker notes each file's end, takes the grant's time, saves the checkpoint, and only then turns the access log on, so a request that comes while it's being turned on is read, across a stop in between too. A file not there then or unreadable, or a grant an earlier run wrote, is read from its start, its rotations first.
     - **Grants.** A drain of a server's own sources is sealed under `spec4`, and kept in the grant file's `Fourth` part, whatever it's sent to: an agent before slice 4a neither is sent one, as `Hello.drains.sources` doesn't name the sources, nor finds one on disk after a downgrade.
     - **The journal.** `journalctl -o json --all --output-fields=MESSAGE,PRIORITY,_SYSTEMD_UNIT,SYSLOG_IDENTIFIER` (without `--all`, a field past 4,096 bytes is `null`; an entry whose message is `null` is passed and counted as cut, never sent empty), of `--unit=<Dockwell's own unit>` (its cgroup's, `dockwell.service` by default) or `--system`. A position is the entry's seqnum ID, seqnum and time, and its boot, so a batched record holds no string of its own. It resumes with `--cursor=s=<id>;i=<seqnum>;t=<time>`, which journalctl seeks by seqnum (checked on a real systemd journal to resume exactly at its entry), or by time where that seqnum ID is gone, and reads the entry itself first: when the first entry isn't it, it was vacuumed, and one `GAP_UNKNOWN` runs from its time to that entry's, saved at once and counted once across a restart. A cursor journalctl can't seek to at all is a gap to now, read on from now. `--cursor` in place of `--after-cursor` is what tells a vacuum apart. A quiet journal is read every 5 s, as it has no event to wait on. An entry is decoded without allocating (`drain.JournalParser`) into slices of the line or one scratch as long as it, as ADR 0109's parser decodes into fields.
     - **Files.** `/var/log/messages` and the access log are read by one reader of whole lines: a position is the file's device, inode, a hash of its first 256 bytes and the offset after the last line passed. A file renamed away is found among the rotated files beside it (`messages.1`, `messages-20261218`, Caddy's `dockwell-access-<time>.log`) by its device, inode and first bytes and read to its end, then each file rotated after it, oldest first, from its start, then the file now: two rotations or more between reads lose nothing. Their order is the rotation's name, never a time that can tie: a numbered one's number (`messages.2` before `messages.1`), a dated one's date, Caddy's time in its name. Rotations named both ways, or a directory past `MaxRotationEntries` (1,024) entries, read in chunks, have no order to trust. At most `MaxRotated` (8) rotations are read, and a compressed one never is. A rotation that isn't read, past the cap, compressed (the access log's `.log.gz` too), unreadable or in an order that can't be known, is a gap when it was written since the grant, as it may hold records after it; one written before holds none. A scan stopped at its bound, which may have missed newer rotations, is one gap. A saved file that's gone is a gap from its time, read on from the file now's start. The scan is charged `RotationBytes`. A partial last line waits until it's whole.
     - **Access logs.** Caddy's logger `dockwell_access` writes to `<data>/dockwell-access.log`, rolled at 10 MiB, two kept, uncompressed, with request and response headers and TLS details deleted by its filter encoder, and a setup link's `key` and a sign-in's `code` and `state` deleted from the address, as the default logger does. The default logger leaves its lines out. With none in Caddy's config, Caddy logs to stderr through an implicit one, so one like it (stderr, Caddy's default encoder and level) is written that leaves them out, and taken away when the access log goes off; a default logger of anyone else's making stays. Each of Dockwell's servers logs to it (`logs.default_logger_name`). It's turned on, and off again once no drain on the server sends it, when a grant expires or an install fails, through the admin API with no restart, the agent marking on its disk that it turned it on. At boot the agent compares the mark with its live grants, so a grant that expired while it was down turns it off; a cleanup that fails, or can't be charged, is tried again every minute until it's done. Each enable sets each part on its own (the logger, the default logger's exclusion, each server's `logs`), so an enable cut short is finished by the next. The admin API is asked for the parts it sets alone: the logger, and each of Dockwell's servers' `logs`, each read within `AccessConfigRead`, never the routes, and set at their own paths, so a toggle leaves every route and the config's generation as they are. A check, on or off, reserves `AccessCheckBytes`, on at most once a minute. Caddy's access log doesn't name the upstream, so a route Dockwell writes has a `log_append` step of `{http.reverse_proxy.upstream.hostport}` before its proxy, taken out before a route is read back, so a route written before it is no hand edit. As Caddy counts a request under a route's first handler, a preview's traffic is read under either. A record's body is a JSON object of the host, method, path, query when sent, status, size, duration in milliseconds, upstream and client address; its level is error for a 5xx, warn for a 4xx and info otherwise. Client addresses are masked to /24 and /48 on the agent, by each drain's option.
     - **Permissions.** These sources need a drain of the organization. Dockwell's own logs and the system log are refused to a token at proposal and apply, and read as a protected export, so applying asks a passkey of an admin's own change too. A token doesn't see such a drain listed.
     - **States.** `journal_gap` ("Some lines were lost to a journal vacuum", with **Raise pace**), `no_journal` ("No system log to read"), and `no_ingress` ("No ingress to log"), each but the first with **Show server**. A vacuum fails `drain-failing` as a gap does.
     - **Bounds,** in `internal/drain/budget.go` beside the byte model:
       - a journal line: `MaxJournalLine` (32 KiB) of JSON, read into journalctl's buffer, `JournalBuffer`, the same size; a longer one is passed and counted as cut with the next entry, as it has no position of its own;
       - an access log line: `MaxAccessLine` (16 KiB), and a line of `/var/log/messages`: `MaxMessagesLine` (16 KiB);
       - a message or a body: `MaxMessage` (16 KiB), cut on a character boundary;
       - a read: `ServerReadBytes` (72 KiB), taken while the reading lock is held, as masking's is, so it never adds to the peak (`TestServerReadsFit`);
       - a rotation scan: `RotationBytes` (32 KiB), at most `MaxRotationEntries` (1,024) entries and `MaxRotated` (8) rotations;
       - a check of the access log: `AccessConfigRead` (8 KiB) a part of Caddy's config, `AccessCheckBytes` (64 KiB) the check.
5. **Slice 4b as built. Activity and the audit log from the control plane.**
   - Migration 0089 adds the tables in section 9. The store’s `exportMutation` records inserts, rewrites and changes in the writer transaction. The full build uses the timeline and audit projections to freeze each subscribed source’s protobuf JSON. An undo also updates the original change’s Activity record. A store write error aborts the transaction. A projection error produces a cut record with only the subject ID, kind and a fixed message. The sender samples up to 16 pending changes per turn, oldest first. A new Activity run first settles outstanding samples for the previous subscribers, so the new run receives no earlier progress.
   - `drain_sender` holds the commit-ordered tail and a 45-second lease. `drain_runs` captures that tail when a source starts. The sender renews about every 15 seconds. Editing pace keeps the run. Editing a connection fences sends and preserves the backlog until reapproval. Pausing the drain, removing it or the source, or selecting another connection ends the run. `drain_streams` keeps each source’s last sequence, ordinal and cumulative bytes so pruning leaves exact counts even when sources interleave or the entire outbox is empty.
   - One worker visits each ready source in turn. It reads up to 128 rows by indexed sequence and builds one batch. In addition to the shared batch, worker, protocol and compression reservations it charges two 256 KiB fields for the SQL payload and its copy before reading. SQL withholds larger bodies, counted as cut. Backoff and idle time hold no batch. Each source gets an equal share of the pace. The log time is when the outbox entry was written. The UID is generated and stored with it.
   - Every attempt checks the lease and run. Every checkpoint checks them under the store writer. Pruning takes prefixes of up to 512 entries per source. A gap counts the missing source ordinals. A dated warning lasts a day. **Raise pace** opens the sheet only while behind. The warning alone never triggers an alert. The existing status list uses an empty server ID for each control source. Failures feed the drain alert, and state transitions write `drain.failing`, `drain.losing` and `drain.recovered` with the checkpoint. A loss episode ends when that source catches up. Health and alert events for a drain with the audit source carry an immutable owner-only marker in `drain_owner_events`. They stay out of Activity exports and shared alert channels.
   - The sheet splits a mixed selection into two edits on one connection. It reopens unambiguous pairs by scoped name and connection, keeping both base revisions. Only the agent drain grants that connection to its reviewed servers. The control server checks and sends through the same netguard policy and protocol code. An install admin can export Activity. Only an owner session can export the audit log, with a passkey on approval. This also covers removing the source or changing its connection.
   - SQLite and Postgres tests exercise the upgrade from 0088, mutation rollback, concurrent writers, restart, in-flight takeover and exact pruning loss. A writer guard checks production SQL paths. RPC tests cover role changes, tokens and passkey approval. The panel flow applies both drains together and checks the journal, Activity and audit records at the receiver.
6. **Slice 4c: containers Dockwell didn't make, from each agent.** Moved out of 4a after three review rounds found new cases in the same mechanism (a container's eligibility over time); this is the simpler design. Its 4a code is on the branch `t3/0141-drains-4c-wip`.
   - What it does:
     - the source `unmanaged-logs`, read as a service's containers are, with no matcher, at most 32 on a server, by name; the plan and the sheet say their lines go unmasked.
   - The design:
     - **Never managed.** Docker's immutable `dev.dockwell.*` labels and `env_*` or `srv_*` project names exclude Dockwell's own containers. A rollout uses no space in the list. Before taking a container on, the agent records its full ID in a sealed list of up to 256 IDs. At startup the agent imports existing adoptions and bindings that lack those labels. It cannot discover a container taken on and released entirely during a downgrade to v0.27 if neither record remains.
     - **Holds affect only this source.** A full, unreadable or unwritable list holds unmasked logs. Deploys and adoptions continue. The agent saves an overflow mark atomically with the IDs and holds in memory if the write fails. On release it retries the ID and, if necessary, keeps just that ID in the adoption record. Such an entry excludes the container from unmasked logs without granting Dockwell control. A failed save alone does not set the overflow mark. An older adoption record can be readable yet lack released IDs. The overflow mark therefore requires a fresh inventory on startup, even if the adoption record is present.
     - **Automatic rebuild.** When the sealed list is missing, damaged or marked for overflow at startup, the first complete Docker inventory under the shared reader lock records all adoptions, released IDs and containers without Dockwell labels. IDs beyond 256 stay in the adoption record as released entries unless currently adopted. An incomplete inventory, a concurrent adoption change or a failed write keeps the source on hold for a retry. The drain reports that existing unmanaged containers remain excluded until recreated. Only the IDs excluded by the inventory keep that notice visible, including any that spilled into the adoption record.
     - **Pruning while reading.** Docker never reuses IDs. A complete inventory of running and stopped containers can remove absent IDs from the snapshot taken before that inventory, even with active grants. Only a complete inventory that accounts for every adoption and released entry, each recorded or gone, can clear the mark. A concurrent change leaves the mark for the next inventory.
     - **One reader reservation.** Docker's list shares the log reader's reservation with masking. A summary over 32 KiB is skipped and counted. Other containers can still supply logs, but an incomplete inventory cannot remove IDs or positions. Each read and delivery attempt checks the in-memory list, releasing its lock before network I/O. A hold abandons the remaining batch without advancing past an unsent range.
     - Every record is compared with the grant's time. A record without a time is passed and counted as cut. The approval key `unmanaged-logs/4c` requires a new plan for the retired source.
   - Tests drive the worker through adoption during a retry, a blocked destination, full and damaged lists, release, restart and automatic recovery.

### Open questions

1. **Resolved in slice 4b.** The owner can export the audit log without an edition restriction, as in [ADR 0047](0047-the-audit-log-for-a-person.md). The packaging decision’s own record will settle the edition.
2. **A disk spool.** This record keeps none. If people lose logs to rotation during long outages, a bounded spool (say 256 MiB a server, beside ADR 0025's archive) can come later, behind the same positions.
3. **Resolution finer than a minute.** The loop samples every 10 s. Recommendation: offer 10 s for host metrics only, once asked, as it sextuples series points and Datadog's bill.
4. **Masking by pattern** (card numbers, emails, tokens of known shapes). Recommendation: keep it out. A pattern is a promise Dockwell can't keep, and a cost on every line. A collector a person runs can do it.
5. **Sending a drain's first hour of history.** Recommendation: an option for container logs only, later, sent oldest first and paced, if people ask.
6. **More than 2 drains a server.** Recommendation: raise the cap only by a measurement, as section 5 says. Two cover a log store and a metrics backend, which is the common case.

## Alternatives considered

- **Sending through the control plane.**
  - It would keep endpoint keys off servers.
  - But it would put a fleet's log traffic through one process with a 250 MB budget, and stop every drain while the control server is away. Every line would also cross the network twice.
  - Keys on servers are bounded instead: only allowed servers get them, ingest-only keys are asked for, the plan says where each key goes, and removal reaches each agent as it connects.
- **Running an OpenTelemetry Collector, Vector or Fluent Bit beside each agent.**
  - It would take every protocol on day one.
  - But it's a second process of 50 to 150 MB on every server, outside the agent's budget, plans and permissions, with a config language people would end up editing by hand. Pointing a drain at a collector a person runs, as a service or an address, keeps that path open.
- **The OpenTelemetry Go SDK in the agent.** It's the obvious library, but it brings its own exporters, batching and retry, plus descriptors and dependencies the agent build would carry on every server, whether or not anyone drains. ADR 0109 shows each MB is hard won. OTLP's wire format is small enough to write with `protowire`.
- **Following every container through Docker's log API.** It would reuse ADR 0025's reader whole. But it holds a Docker connection and buffers for each container, gives an ambiguous position to resume from, and puts every line through Docker's decoder twice. Reading `json-file` directly is what shippers do, and ADR 0025 chose that driver for it.
- **A scope as a rule,** such as "every service in production". It's shorter to store, but it would export a service nobody decided to export, made by someone who couldn't have. An allowlist resolved in a plan makes each addition a decision with an author.
- **Reservations per drain with a count cap.** Simple to state, but it didn't bound what drains share (matchers, follows, decompression) or what many containers cost. One budget with admission bounds the whole.
- **A spool of Dockwell's own on disk.** It would duplicate Docker's files on the same disk, and on a small server compete with apps for it. Positions in the sources the server already keeps give the same catch-up, up to what those keep.
- **Masking every secret on the server in every line.** It would catch more, but one service's matcher would reveal, by what it masks, that another's value appears in a line, and it would grow with the server rather than the service. Matching each source against its own values is bounded and leaks nothing between projects.
- **Naming the variable in the marker.** It helps a reader, but a secret's name says what leaked and where to look. `[masked]` says only that something was.
- **Masking nothing, as ADR 0025.** In the panel, Dockwell's permissions guard what's read. In a drain, the store's permissions do, and keep it for as long as they keep it. Masking what Dockwell knows costs a bounded matcher and catches the commonest leak, an app that prints its own database URL.
- **Container ID as a metric label.** It's exact, but every deploy would make new series, which Datadog bills and Prometheus-style stores keep for their retention. An opaque ID of service, server and replica is stable across deploys and names no server.
- **Telling a service's containers by their Compose labels.** It needs no new record, but anyone with Docker on the server can copy labels and names, and a twin would be exported under a service's name. A binding the agent writes from the container ID its own create call returned can't be copied.
- **Matching a container against the values its service runs with now.** It needs no history, but a container made by an older revision printed older values, and after a rotation those are the ones that leak. A sealed history by revision, bounded, matches what the container actually had.
- **Offsets as positions.** They're cheap, but a live file, its compressed rotations and the archive hold the same line at different offsets. A logical identity of container, stream, timestamp and sequence names one record wherever it sits.
- **A grant that never expires on an agent.** It keeps a drain sending through any outage, but a server offline when its drain was removed would send for as long as it stayed away. Seven days covers a long outage and bounds the rest.

## Consequences

- An install can send its apps' logs and its servers' metrics to the store a team already uses, from every server directly, with one plan that lists exactly what it sends.
- An agent reads continuously while a drain is on, where ADR 0040 and ADR 0025 had it read only while someone looked. All of it fits one 4 MiB budget a server, with admission at 2 drains in slice 1, and each slice measures it against main.
- Delivery from Docker's files and the journal is at least once while the source keeps its history, the agent can save its place and the grant lasts. Duplicates are bounded to the batch in flight, or a second of batches at a power loss. Metrics lose what was in memory at a restart, counted once. A gap whose size can't be known is said as one. Containers read through Docker's API are sent without a guarantee, and say so.
- Syslog has no receipt, and its plan and page say so. Loki's success is 204 alone, and a Loki set to answer 200 while blocking can't be told apart.
- Every server a drain reaches holds its connection's key, sealed in its desired record. A stolen server gives up a key that, as asked, can only send. A server offline when a drain is removed may send until it's back or its grant ends, at most 7 days, and the plan offers rotation at the provider as the fix. A drain keeps sending through a control server outage for up to those 7 days.
- Only containers the agent itself made or adopted are sent, by a binding it writes. Containers made before drains are sent from their service's next deploy.
- Values Dockwell knows are secret are masked in what drains send, matched per container against its own revision's values from a sealed, bounded history. A container that can't be masked completely isn't sent. What the panel shows is unchanged.
- Exporting a project's logs needs write scope, a developer's role, reach and the logs grant. A protected environment's export needs a passkey, an admin's own included. Anything beyond a project is an install admin's, and journal sources are a session's only.
- Metrics are sampled by the agent whether or not the control plane is connected.
- The ingress gains an access log, written only while a drain wants it.
- Each exported transition writes an outbox entry in its transaction. Step updates coalesce until the next progress sample or state transition.
- Drain probes and deliveries dial through one address policy, which refuses the server's own, Docker's, the mesh's and the control server's addresses, and sends nothing when it can't be built.
- The PRD's Observe row is met with OpenTelemetry and Loki in slice 1 and Datadog in slice 3. Traces stay with the apps.
