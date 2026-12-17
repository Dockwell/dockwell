# 0141. Log and metric drains

- Status: Proposed
- Date: 2026-12-16
- Revised: 2026-12-16, after review round 1: one memory budget with admission, explicit allowlists, export permissions, masking per source, positions and an honest guarantee, acknowledgement per protocol, destination rules, and one sampling loop.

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
| Dockwell's own logs | Each agent, from the `dockwell` unit's journal, so the control server's covers the control plane too | A line of `slog` output | Install, in a session | 4 |
| System log | Each agent, from the journal or `/var/log/messages` (ADR 0067) | A journal entry, with its unit and priority | Install, in a session | 4 |
| Containers Dockwell didn't make | Each agent | A line, as container logs | Install | 4 |
| Ingress access logs | Each agent that runs an ingress | A request: host, method, path, status, size, duration, the upstream, the client's address | Install | 4 |
| Activity | The control plane | An event as the timeline has it (`Event`) | Install | 4 |
| Audit log | The control plane | An audit event as `ListAuditEvents` returns it | The owner, in a session | 4, see open question 1 |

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
  - **It keeps working while the control server is away,** which is when people need logs most, as PRD principle 5 asks.
  - **It costs the control plane nothing per line.** The 250 MB budget for control plane and agent would otherwise carry a whole fleet's log traffic.
  - **A fleet's egress is spread** over its servers, not funnelled through one.
  - **The price is a key on every server a drain is placed on,** and egress from each to the endpoint. The plan says both: "Every server in scope holds this key. Use one that can only send." and "Each server sends to otel.example.com:443."
- **The control plane sends what only it has:** Activity and the audit log, from the store, through an outbox (section 9, slice 4).
- **Placement.** A drain is a desired resource of each server it may read from, and its connection's values are sealed to those servers alone (ADR 0022, ADR 0054):
  - a drain with server sources goes to the servers in its allowlist;
  - a drain with service sources goes to the servers that run an allowed service. The change that first places an allowed service on a server adds the drain there, under the rule above. The change that takes the last one off removes it. So a server that runs nothing the drain allows never holds its key.
  - The agent keeps the drain in its desired record, values included, so it sends after a restart without the control plane.
- **Removal.** Removing a drain, or a server or service from its allowlist, sends a forget to each affected agent (ADR 0054's tombstone).
  - **A connected agent** stops sending at once and deletes the key and the drain's positions.
  - **An agent that's away** can't hear it, and keeps the key, and can keep sending what it reads, until it reconnects. Then the forget is the first thing it hears. The plan says so, by server: "web-4 is offline, so it keeps this key until it's back. Rotate the key at Loki to cut it off now."
- **Older agents.** `Hello.drains` says an agent can run drains, and which sources and kinds it can send. A server whose agent can't isn't placed, and the drain's plan says so: "web-4's agent can't send logs to a drain. Upgrade it first." with **Upgrade agent**.
- **One sampling loop.** Metrics are sampled by one loop the agent owns, whether or not it's connected. The control stream and the drains each read from it.
  - Its interval is the pace the control plane last set (ADR 0040), or 10 s while there's no control plane. A drain's minutes don't depend on anyone watching or on the control connection.
  - The stream's heartbeat is still the sample, and still sent only while the stream is up.

### 4. Reading the sources, with a position and no spool of Dockwell's own

Every source already lives somewhere it can be read again from. A drain keeps a **position** in it, not a copy of it, so the agent's disk stays flat however long an endpoint is down.

- **The allowlist comes first.** The agent decides what a drain may read before it opens anything:
  - **Containers** by the service ID and environment ID that the agent's desired record gives their Compose project and service (`com.docker.compose.project` and `com.docker.compose.service`, named by ADR 0035), checked against the allowlist's IDs. A container no desired record claims isn't a service's, whatever it's named.
  - **Kept logs** of a removed container (ADR 0025's archive) by the same record.
  - **The journal, the ingress's log and unmanaged containers** only for a drain whose allowlist names this server.

  A container outside the list is never opened, so nothing of it is read, counted or held.
- **Container logs from Docker's files.** Where a container logs to `json-file` and the engine's data root is readable (`/info`'s `DockerRootDir`, the agent's own Docker), the agent reads `<root>/containers/<id>/<id>-json.log` directly, as log shippers do.
  - One goroutine for all of a server's drains reads allowed containers' files in turn, through buffers from the drain budget.
  - **inotify** watches each allowed container's folder, through one watcher on the server, at most 256 watches.
  - Each line is decoded without allocating, as ADR 0109's journal parser is.
  - **Docker splits a line over 16 KiB** into fragments, and marks every one but the last as partial. The agent puts the fragments back together, up to 64 KiB, before masking (section 6). It masks before it cuts the line to ADR 0025's 16 KiB. What's past 64 KiB isn't sent, and is counted as cut.
  - **Rotation:** the agent holds a file's descriptor through Docker's rename, so it reads a rotated file to its end. If it fell further behind, it reads the compressed older files (`.1.gz`, `.2.gz`) while Docker keeps them, one at a time on the server.
  - **Descriptors:** at most 64 open log files for all drains on a server, each rotated file it still holds included. A drain that needs more reads its containers in turn.
- **Elsewhere through Docker's API.** A container on another driver with dual logging, or on an engine whose data root the agent can't read (rootless Docker), is followed through Docker's log API.
  - **ADR 0025's follow pool** gains a part for drains: at most 8 follows of all drains on a server, apart from the 16 readers' places, so neither takes the other's.
  - Each follow's buffer comes from the drain budget: 16 KiB for a frame, or 64 KiB for a terminal (TTY) container.
  - Containers past 8 aren't read, and the drain says which: "Docker logs 12 containers on web-2 with the local driver. Drains read 8 of them." with **Use json-file** (Docker settings, [ADR 0107](0107-docker-inventory-and-changes-on-a-server.md)).
  - A driver that dual logging can't read back (`none`, or dual logging off) is "unreadable" (section 8).
- **The journal** for Dockwell's own logs and the system log, through `journalctl -o json` with `--after-cursor`, under ADR 0067's rules and output fields.
- **The ingress's access log** to a file Caddy rolls, at 10 MiB and 2 kept (slice 4). It's turned on only while a drain on that server sends access logs, and off again after.
- **Metrics** fold the shared loop's samples into minutes (section 7), kept in memory only, at most 15 minutes for each drain on a server.

**Positions.** A position names a generation of a source, not only a place in it:

| Source | Identity | Place |
| --- | --- | --- |
| A container's live log | The container's ID, the file's device and inode, its rotation generation (how many renames the agent has seen of it), and its first line's time, which tells a reused inode | The byte offset of the end of the last whole line |
| A rotated or compressed file | The same identity, with the file's number and whether it's compressed | The offset in the decompressed stream |
| A removed container's kept log | The container's ID and the archive's file | The offset, decompressed |
| Through Docker's API | The container's ID | A time and how many lines share it (ADR 0025) |
| The journal | The boot ID and the journal's cursor | The cursor |
| The ingress's log | The file's device and inode | The byte offset |

- **Handing over to the archive.** When a container is removed, its position moves to its kept log, at the same line. Docker's file and the archive hold the same lines, as ADR 0025 copies them. A position past what the archive kept is a gap of unknown size.
- **A partial line** isn't passed: the position stays before it until the line is whole. A restart reads it again.
- **Truncation.** A file smaller than its position was cut by someone else. The drain reads it from its start and counts a gap of unknown size.
- **Replacement.** A new container under the same name is a new source, with its own position, read from its start.
- **Docker's API position is ambiguous.** Lines that share a time are counted, and a count kept across a restart can land a line early or late if Docker gave that time to more lines meanwhile. So a source read this way may send a line twice or miss one at that time. Each restart of such a follow is counted as `AMBIGUOUS`.
- **The first position is written before the first send.** A restart then resumes there, and doesn't jump to a new end and skip what came between.
- **Filtered and refused records move the position.** A line below `min_level`, one cut, and one an endpoint refused for good are counted and passed. The position follows them, so they aren't read again.
- **Positions are written to `<data>/agent/drains/<drain>.pos`** after each batch the endpoint accepted, at most every 5 s, synced and renamed into place as desired records are. The file is `0600` in the agent's `0700` data folder and holds no log text. A write that fails stops reading for that drain on that server, and says why (section 8).

**The guarantee, said plainly.**

- **Logs are sent at least once, on conditions:** the position file can be written, and the source still holds the lines when the drain reaches them.
- **Duplicates are possible** for what was sent after the last position written, at most 5 s and one batch for each source. Each log record carries `log.record.uid`, a hash of its source's identity and place, so a store that deduplicates can, and Loki drops exact repeats itself.
- **Order holds** within one source, not across sources.
- **Metrics lose what was in memory** when the agent restarts, up to 15 minutes. That's counted, as minutes, on the next start.
- **Where the source's history is gone,** whether rotated, vacuumed, truncated or past the archive, the size of the gap often can't be known. It's counted as one `GAP_UNKNOWN` with its start and end times, never as a number of lines Dockwell can't know. Where a count is known, as a refused batch, it's counted exactly.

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
  - one gzip writer at the fastest level and one gzip reader for rotated files, used in turn;
  - a 64 KiB read buffer;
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
| Loki | 204 or another 2xx | none: Loki refuses a push whole | 429, 5xx, a timeout | 400 (too old, out of order, a line or labels too long) |
| Datadog logs | 202 | none | 408, 429, 5xx | 400, 413 after the split |
| Datadog metrics | 202 with no `errors` | 202 with `errors`: each named series as `REJECTED` | 408, 429, 5xx | 400, 413 after the split |
| JSON lines | 2xx | none | 408, 429, 5xx | any other 4xx |
| Syslog over TLS | **No receipt.** A message written to the connection counts as sent. | | the batch whose write failed | |

- **A response body is read up to 16 KiB** and parsed for what the table needs: OTLP's `partial_success` counts and Loki's or Datadog's reason, matched to a code such as `too_old`. Its text is never kept, logged or shown, as it may repeat what was sent.
- **A refusal for good** of a batch over one record splits it in two and tries each half once. A half refused again is dropped and counted as `REJECTED`, with the code.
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

- **Each source is matched against its own values only.**
  - A container's lines are matched against the secret values its service's spec used **at the revision that made the container** (its `dev.dockwell.revision` label), with the connections linked to it at that revision. That's never a set for the whole server, so one service's secret can't be found, or hinted at, in another's lines.
  - **After a rotation,** the previous revision's values stay in that service's matcher for 24 hours, or until its last container's lines are all read, whichever is later. That's at most two revisions a service.
  - The values come from the agent's desired record (ADR 0054). The matchers are built in memory and never written down.
- **Matched forms:** a value as it is, JSON-escaped, and URL-encoded.
- **The marker is anonymous:** `[masked]`. It names no variable, so the name of a secret doesn't leave with the line.
- **Matchers are bounded:** at most 512 KiB for all on a server, from the drain budget. A service whose values don't fit isn't sent at all, and the drain says so: "shop/api isn't sent from web-2. Its secrets are too many to mask." Masking is never partial.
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
- Each server starting or stopping a drain's log source writes `logs.read` once, with the drain as the actor's surface and the service or the server's system log as the subject. That's what ADR 0025 and ADR 0067 record for a reader, without the hourly repeat, as a drain is one standing reading.
- Revealing a drain connection's values is ADR 0099's, an admin's with a passkey. A token never reveals one.

**Destinations.** The rules are ADR 0099's, and the check and the delivery use the same one, netguard's dial-time `DialFunc`, so a name that resolves elsewhere between the two gets nothing.

- **Always refused:**
  - link-local and metadata addresses;
  - the server's own loopback and addresses, Docker's bridges, and the link range (`10.233.0.0/16`);
  - **the fleet's protected addresses:** the control server's, and every mesh peer's on the private network ([ADR 0117](0117-a-private-network-between-servers.md)). A telemetry POST from the host is aimed by a person, and from the host those reach Caddy's admin API, every project's ports and the fleet's own services.
- **A private address elsewhere,** such as a collector on the server's LAN, needs an install admin's approval: a drain that names one is applied by an admin, whoever proposed it.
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
| `dockwell.drain.sent`, `dockwell.drain.dropped` | sum | {record} | `dockwell.source`: at most 9; `dockwell.reason`: the 6 counted reasons |

- **Metric attributes are not log attributes.**
  - **A metric's resource:** `host.name`; with install authority also `host.id`; and for a service's metrics `service.name`, `service.namespace` (the project), `deployment.environment.name` and the replica's identity.
  - **A replica's identity is stable:** `service.instance.id` is the service's ID and the server's ID, with the replica's number where a server runs more than one. A deploy keeps it, and a move to another server makes a new one.
  - **Never on a metric:** container ID, container name, image and revision, which change with every deploy.
  - **A log record's resource** has the metric's, plus `container.id`, `container.name`, `container.image.name`, `dockwell.revision` and `log.record.uid`.
- **Cardinality.** At the bounds above, one server sends at most:
  - host series: 153;
  - container series: 3 for each replica, up to 128 replicas, 384 in all;
  - replica health: 4 for each service;
  - the drain's own: about 60.

  Each gauge's `.max` doubles its series on backends that need it.
- **The plan states the series** a drain adds for its backend, computed before apply from each server's observed inventory: the disks, interfaces, filesystems, services and replicas it reports now. "About 740 series from 3 servers: 420 for hosts, 320 for apps." For Datadog, the plan counts as Datadog does, each name and tag set, `.max` included, and adds that Datadog bills metrics sent this way as custom metrics. Container metrics are off by default for a `datadog` connection.
- **Loki gets 5 labels** and nothing else as a label: `service_name`, `service_namespace`, `deployment_environment`, `host_name`, and `dockwell_source` (`container`, `journal`, `dockwell`, `access`).
  - The level, stream, replica, revision, container ID and `log_record_uid` go as structured metadata.
  - A Loki that refuses structured metadata (older than 3.0, or turned off) is found by the live check. Its drain sends the level as a sixth label and leaves the rest out, with the state "Loki doesn't keep structured metadata. Replica and revision are left out."
- **Datadog** logs carry `ddsource: dockwell`, `service`, `hostname`, `status` from the level, and `ddtags` with the project, environment, replica and source.
- **Syslog** uses RFC 5424:
  - APP-NAME is the service, cut to 48;
  - HOSTNAME is the server;
  - MSGID is the source;
  - structured data `[dockwell@32473 project="shop" environment="production" replica="1"]`. 32473 is the enterprise number RFC 5612 keeps for examples. Slice 3 replaces it with Dockwell's own, or drops structured data if none is assigned by then.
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
    - `DrainCheckCall` 772 and its answer 773.
  - The drain itself travels in `DesiredResource` as any resource does, with no new field.
- **Migration.** Slices 1 to 3 add none: drains and connections are resources, health is in memory, and positions are agents' files. Slice 4 takes the next number after main's (0089 today) for the control plane's export outbox:
  - **An ordered sequence.** `audit_events` gains `export_seq`, given in the same transaction that inserts the event, under the store's one writer (SQLite's, and Postgres's advisory write lock, as ADR 0065's writes use). So its order is the order events committed, with no gap a later commit fills.
  - **`drain_positions`** (drain, the last `export_seq` accepted, time) holds each control-plane drain's place, written after each accepted batch.
  - **One sender.** With more than one control plane on Postgres, a lease decides which sends, as ADR 0044 foresees for alerts.
  - **Restarts.** A restart reads on from `drain_positions`, so a batch in flight at the stop is sent again. A new drain starts at the sequence's end, written before its first send. An event's row can't leave before every drain has passed it, as the audit log keeps every event (ADR 0047).
- **The agent build** gains `internal/drain` (sources, positions, batching, pace, the budget and masking) and `internal/drain/otlp`, `loki`, `datadog`, `syslog` and `jsonl` (encoders):
  - **No OpenTelemetry SDK and no generated OTLP types.** `internal/drain/otlp` writes OTLP's protobuf with `protowire` from Go structs of its own, so the agent registers no OTLP descriptors. The agent's own protocol's descriptors already hold about 2.1 MB live (ADR 0060). Tests check its bytes against `go.opentelemetry.io/proto/otlp`, which only tests import.
  - **OTLP over gRPC goes through `connectrpc.com/connect`'s gRPC protocol,** with a codec that passes those bytes through, and reads `partial_success` from the response. The agent already links connect.
  - **gzip is the standard library's.**
  - `cmd/dockwell/build_test.go` lists the new packages, and no new module.
  - **The sampling loop** moves from the stream into a package of its own in `internal/agent`, read by both.

### 10. Tests and budgets

- **Each slice's gate is measured on the agent build, as the scripts measure, against main's build beside it.**
  - **`make logs-load`** keeps its limits: 40 MB peak, one core for one reader of a flood and 150% for 20, with stats on time throughout. It adds these runs, each with the drains slice 1 admits (2) on a server of 128 containers:
    - two drains sending a flood, with one reader following: at most 40 MB, and 125% of a core;
    - the same with 20 readers: at most 40 MB, and 175%;
    - one drain's endpoint stalled, accepting nothing, for the whole run. The agent's memory must stay flat within the 4 MiB budget, the position must hold, and the other drain keeps sending;
    - input held above the drain's pace for the whole run: the backlog grows, its state says so, and, once Docker rotates past the position, one `GAP_UNKNOWN` is counted and no line is sent twice;
    - the endpoint coming back: the drain catches up at its pace;
    - a third drain refused admission, with its reason.
  - **`make budgets`** runs an idle agent with one drain on to a local sink. The target is under 1 MB over main's.
  - **`make small-host`** runs with two drains on, one stalled, and keeps its gates.
  - Each slice's pull request states binary size, idle RSS and these peaks against main's.
- **Real services in CI.** `scripts/drain-tools.sh <dir>` fetches pinned releases of Loki and the OpenTelemetry Collector, as `scripts/ingress-tools.sh` fetches Caddy. Tests run against them when `DOCKWELL_TEST_LOKI` and `DOCKWELL_TEST_OTELCOL` name them. CI sets both and fails the job if any skips. The Collector is set to reject some records, so a partial success is tested on the real thing.
- **On real Docker** (CI's Docker job, `TestDrain...OnRealDocker`):
  - rotation with compression while a drain is behind;
  - a line over 16 KiB in fragments, masked across them;
  - a container removed mid-read and finished from the archive;
  - a file truncated under the reader;
  - an agent restart mid-batch, sending again at most the last batch;
  - the `local` driver's fallback, and `none` read as unreadable.

### 11. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: container logs to OTLP over HTTP and to Loki, from each agent.**
   - What it does:
     - the `otlp` (HTTP) and `loki` connection kinds, with templates, the live check, and the "serves no app" rule;
     - the `drain` resource with its allowlist for one project and for several, re-authorization, and placement with the allowed services;
     - section 6's permissions, passkeys and destination rules;
     - the server's drain budget, admission at 2, and the bounds on descriptors, watches, decompression and follows;
     - the file reader with generation-aware positions, fragments, rotation, truncation and the archive, and the API fallback in ADR 0025's pool;
     - pace, batching, acknowledgement by protocol, retries and the authentication stop;
     - masking per source and revision;
     - the counts, `DrainStatus`, the states, and `drain-failing`;
     - `logs.read` on start and stop;
     - the forget on removal;
     - the Integrations section, sheet and mock, the app's Logs line, the server's row, the CLI, and `docs/drains.md`.
   - Proto: `ConnectionSpec` and `CheckConnectionRequest` 770 and 771, `LinkKind` 770 and 771, `DrainSpec`, `DrainService`, `AlertRule.Condition` 770, `ChangeSummaryKind` 770, `EventKind` and `Event.drain` 770, `ConnectionInfo.drains` 775, agent 770 to 773.
   - Packages: `internal/drain`, `internal/drain/otlp`, `internal/drain/loki`, `internal/agent` (the drain's runner and placement), `internal/agent/logs` (the shared line cut, level and follow pool, and a file reader), `internal/resource/drain`, `internal/resource/connection`, `internal/revision` (the allowlist, placement, re-authorization and the permission rows), `internal/control/drains`, `internal/alert`, panel, CLI.
   - Tests:
     - **Encoders and acknowledgement:** encoders against generated OTLP types and Loki's push format; OTLP's partial success counted; Loki's 400 reasons matched without keeping text.
     - **Positions:** rotation, a reused inode, truncation, a partial line at a restart, the archive handoff, a replaced container, and the first position written before the first send.
     - **Pace and retries:** the pace's fairness, with a flood beside a service of 100 lines a second losing none of it; retries with `Retry-After`; a refusal's split; a 401 sending nothing until the key changes or a check passes.
     - **Masking:** as-is, JSON-escaped and URL-encoded values; a value across Docker's fragments and across the 16 KiB cut; another service's value never matched; the previous revision's value matched within its window and not after; short values skipped; a service whose values don't fit not sent.
     - **Authorization:**
       - the allowlist keeping an unlisted container unopened, its kept log included;
       - a new service added only by a plan whose proposer passes the checks;
       - an environment turned protected putting the drain on hold;
       - a developer's drain in production waiting, and an admin's own asking a passkey;
       - a token without the logs grant, or with read scope, refused;
       - a revoke reaching a connected agent at once, and an offline agent at its reconnect, before anything else.
     - **Destinations:** netguard refusing loopback, the server's own addresses, bridges, metadata, the control server and mesh peers; a private address waiting for an admin; a changed URL asking for the key again.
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
     - a deploy keeping a replica's series, and a move making a new one;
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
4. **Slice 4: Dockwell's own logs, the system log, containers Dockwell didn't make, ingress access logs, Activity and the audit log.**
   - What it does:
     - journal sources with boot ID and cursor;
     - Caddy's access log turned on to a rolled file while a drain wants it, with masked addresses and no query strings by default;
     - server selectors resolved to server IDs;
     - the control plane's export outbox and its single sender;
     - the permissions table's last rows, with session-only sources refused to tokens.
   - Migration: `audit_events.export_seq` and `drain_positions`, main's next number (0089 today).
   - Tests:
     - the journal's cursor across an agent restart, a reboot and a vacuum, the vacuum counted as `GAP_UNKNOWN`;
     - Caddy's access log on and off with no restart of the ingress (real Caddy, `DOCKWELL_TEST_CADDY`);
     - masking of addresses and queries;
     - the outbox's order under concurrent writes, its restart and its lease, on SQLite and Postgres;
     - an Activity-only drain placed on no server;
     - the owner-only audit source refused to an admin and to every token.
   - e2e: an admin adds a server-selector drain of the system log with a passkey, and sees a journal line at the sink.

### Open questions

1. **The audit log as a source, and the edition.** The PRD gives Organization "unlimited audit retention and export", while [ADR 0047](0047-the-audit-log-for-a-person.md) exports everything in Community until packaging is decided. A drain of the audit log is an export. Recommendation: build it in slice 4 as the owner's, unrestricted, and let the packaging decision's own record settle the edition, as ADR 0047 does.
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
- **Container ID as a metric label.** It's exact, but every deploy would make new series, which Datadog bills and Prometheus-style stores keep for their retention. A replica's identity of service and server is stable across deploys.

## Consequences

- An install can send its apps' logs and its servers' metrics to the store a team already uses, from every server directly, with one plan that lists exactly what it sends.
- An agent reads continuously while a drain is on, where ADR 0040 and ADR 0025 had it read only while someone looked. All of it fits one 4 MiB budget a server, with admission at 2 drains in slice 1, and each slice measures it against main.
- Delivery is at least once while the source keeps its history and the agent can save its place. Duplicates are bounded to the last few seconds, metrics lose what was in memory at a restart, and a gap whose size can't be known is said as one.
- Syslog has no receipt, and its plan and page say so.
- Every server a drain reaches holds its connection's key, sealed in its desired record. A stolen server gives up a key that, as asked, can only send. A server offline when a drain is removed keeps its key until it's back, and the plan offers rotation at the provider as the fix.
- Values Dockwell knows are secret are masked in what drains send, matched per service and revision. What the panel shows is unchanged.
- Exporting a project's logs needs write scope, a developer's role, reach and the logs grant. A protected environment's export needs a passkey, an admin's own included. Anything beyond a project is an install admin's, and journal sources are a session's only.
- Metrics are sampled by the agent whether or not the control plane is connected.
- The ingress gains an access log, written only while a drain wants it.
- The audit log gains an export sequence, which any later export can use.
- The PRD's Observe row is met with OpenTelemetry and Loki in slice 1 and Datadog in slice 3. Traces stay with the apps.
