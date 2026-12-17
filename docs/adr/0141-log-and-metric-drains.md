# 0141. Log and metric drains

- Status: Proposed
- Date: 2026-12-16

## Context

The PRD's Observe row "Log and metric drains (OpenTelemetry, Loki, Datadog)" (P1) is missing. Dockwell shows logs and metrics in the panel and sends alerts, but nothing leaves an install for a log store or a metrics backend. A team that keeps its logs in Loki, or its dashboards in Datadog, runs a sidecar or an agent of its own on every server, outside Dockwell's plans, permissions and memory budget.

What exists already:

- **Container logs are read on demand and kept nowhere** ([ADR 0025](0025-logs-per-deploy.md)).
  - The agent reads Docker's log API only while someone reads. Every container Dockwell makes logs to `json-file`, 5 files of 10 MiB, the older ones compressed, wherever the engine's default is `json-file`.
  - Before a step removes a container, the agent keeps its newest 32 MiB of lines in `<data>/agent/kept-logs/`, within 256 MiB a server.
  - Budgets bound every stage: a line at 16 KiB, a stream at 2 MiB/s, a server at 4 MiB/s, and reading at 64 MiB/s in all. Only the agent drops, and it counts what it drops exactly. `make logs-load` holds the agent to 40 MB and one core under a flood.
  - ADR 0025 redacts nothing, because Dockwell can't tell what in a line is a secret. Everyone with a role in a project reads its logs, production's included ([ADR 0049](0049-roles-and-invites-by-project.md)). A token needs `TOKEN_GRANT_LOGS`.
- **The system log is an admin's** ([ADR 0067](0067-a-servers-system-services-and-its-system-log.md)). It's read through `journalctl -o json` with a cursor, needs a session, and is never read with a token. Dockwell's own process logs through `log/slog` to standard error, which systemd puts in the journal.
- **Metrics are sampled by every agent** every 10 s, or 5 s while someone watches ([ADR 0040](0040-a-servers-live-use.md)). They cover CPU, memory, swap, load, each disk's use and I/O, each interface's traffic, and per-container CPU and memory for at most 128 containers. The control plane keeps them in three tiers ([ADR 0065](0065-a-servers-history-kept-by-the-control-plane.md)).
- **The ingress writes no access log.** Dockwell's Caddy config (`internal/ingress/caddy/caddy.go`) sets a default logger, which filters `key`, `code` and `state` out of a URL. It also sets one for TLS events. It turns on no server's `logs`, so requests aren't logged anywhere. Custom Caddy config may turn them on, to standard error only.
- **Activity and the audit log live in the store** (`audit_events`, [ADR 0020](0020-the-event-timeline.md), [ADR 0047](0047-the-audit-log-for-a-person.md)). No API token reads the audit log. Its export is a CSV or JSON lines file from the panel.
- **Connections hold credentials for things outside Dockwell** ([ADR 0099](0099-every-kind-of-thing-an-app-needs-met-the-same-three-ways.md)).
  - They're sealed (ADR 0022), checked live from where they're used, and reach `none`, named `projects` or `every` project.
  - A connection Dockwell itself uses, as a backup destination or alert email does, serves no app. The engine refuses one that a link uses or that is `shared`.
- **Agents keep their desired state, with its values sealed, and act while the control plane is away** ([ADR 0054](0054-the-agent-keeps-its-desired-state.md)).
- **Alerts already send to outside services from the control plane,** through an outbox with retries and netguard's rules ([ADR 0044](0044-alerts.md)).
- **The agent's memory is tight.** An idle agent reads about 32 MB against its 40 MB budget, and the binary's pages follow its size ([ADR 0109](0109-the-agents-memory-headroom.md)). The OpenTelemetry Go SDK, an HTTP client stack per exporter, or protobuf descriptors for OTLP would each cost real resident memory.
- **"Drain" already names a server action:** cordon and drain move replicas off a node ([ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)), and fleet ingress drains a server's upstreams ([ADR 0120](0120-fleet-ingress.md)).

## Decision

### 1. What a drain sends

A drain sends one or more **sources**, each a kind of record from one place:

| Source | From | What a record is | Slice |
| --- | --- | --- | --- |
| Container logs | Each agent, from the containers of Dockwell's services | A line, with its stream, its time and its inferred level (ADR 0025) | 1 |
| Host metrics | Each agent | A minute's gauges and counters for the server | 2 |
| Container metrics | Each agent | A minute's CPU and memory for each replica of each service | 2 |
| Dockwell's own logs | Each agent, from the `dockwell` unit's journal, so the control server's covers the control plane too | A line of `slog` output | 4 |
| System log | Each agent, from the journal or `/var/log/messages` (ADR 0067) | A journal entry, with its unit and priority | 4 |
| Containers Dockwell didn't make | Each agent | A line, as container logs | 4 |
| Ingress access logs | Each agent that runs an ingress | A request: host, method, path, status, size, duration, the upstream, the client's address | 4 |
| Activity | The control plane | An event as the timeline has it (`Event`) | 4 |
| Audit log | The control plane | An audit event as `ListAuditEvents` returns it | 4, see open question 1 |

- **Container logs come first.** They're what people go to a log store for, every PRD persona has them, and they hold the hardest problems: volume, secrets and permissions.
- **No traces.** Dockwell makes none, and an app that does sends them itself. A drain's connection can be linked to nothing, so a collector a person runs for their traces is a separate connection or an app's own setting.
- **A drain starts from now.** Each source is read from its end when the drain starts on a server. A container that starts later is read from its start. Sending history on creation is left out: it would arrive out of order at stores that reject old records, and burst a fleet's whole retained logs at a new endpoint.

### 2. A drain is a resource, and its endpoint is a connection

- **Connections gain five kinds,** each a protocol as ADR 0099 says, with templates for common providers. Every part that signs in is `(sensitive)`.

| Kind | Parts | Sends | Slice |
| --- | --- | --- | --- |
| `otlp` | endpoint URL, protocol (`http/protobuf` or `grpc`), headers (each value sensitive), compression | Logs and metrics | 1 (HTTP), 2 (gRPC) |
| `loki` | push URL, tenant (`X-Scope-OrgID`), user, password or token | Logs | 1 |
| `datadog` | site (`datadoghq.com`, `us3`, `us5`, `datadoghq.eu`, `ap1`, `ap2`, `ddog-gov.com`), API key | Logs and metrics | 3 |
| `syslog` | host, port, a CA to trust when it isn't a public one | Logs, RFC 5424 over TLS (RFC 5425) | 3 |
| `https_json` | URL, a header name and its value, a signing secret | Logs and metrics as JSON lines | 3 |

  - **Templates** fill the parts for providers that speak these protocols, such as Grafana Cloud (OTLP and Loki), Honeycomb, New Relic and Axiom (OTLP), and Better Stack and Papertrail (syslog). A template is a form with defaults and names only. Dockwell keeps no account with any of them.
  - **No provider account** (`provider.account`) for drains. Nothing is made at a provider. A person pastes an ingest key, and the form says which kind of key it wants: "Paste a key that can only send."
- **A drain** is a resource of kind `drain`, run by agents and by the control plane:
  - **`connection`,** the connection it sends to;
  - **`sources`,** the source kinds above;
  - **`scope`,** one of:
    - one project's environments (`project` and `environments`, all of them when empty). Such a drain lives in that project.
    - every project, or a set of servers by label selector ([ADR 0091](0091-server-labels.md)). Such a drain lives in the organization.
  - **`min_level`** for log sources, `info` by default. An inferred level is a guess (ADR 0025), so a line with no level found counts as `info`.
  - **`exclude_services`,** at most 64.
  - **`pace`,** the most a server sends to this drain, 1 MiB/s of log text by default, at most 16 MiB/s.
  - **Access log options:** `query_strings` off by default, and `client_addresses` `masked` by default, or `full`.
  - **`paused`.**
- **Every change to a drain is a revision with a plan** (PRD principle 2): create, edit, pause, resume and delete, through `ChangeService` as alert rules and channels are. Undo puts the previous spec back. Resumed sources start from now: a pause doesn't hold a position.
- **A connection a drain uses serves no app,** as ADR 0099 holds for backups and alert email. An app that held a drain's key could send forged lines under any service's name. The engine refuses a drain naming a connection that a `link` uses, that is `shared`, or whose secrets an app received, through the shared predicate ADR 0099's as-built sections use. It refuses linking an app to a connection a drain uses.
- **The connection's reach covers the drain:** a project drain needs a connection that reaches its project, and an organization drain an install-level one. Deleting a connection a drain uses is refused, naming the drain.
- **At most 8 drains reach a server,** counted as placed (section 3). A ninth is refused in its plan, naming the server.
- **Words.** The API, the CLI and the resource say `drain`, the PRD's word and the one log stores use. The panel never uses "drain" alone as a state or a verb, so it can't read as a server's drain (ADR 0118). It says "Log and metric drains" for the section and "Sent to Loki" on an app.

### 3. Each agent sends its own, directly

- **Agents send what they read, straight to the endpoint.** The control plane is never on the path of a server's logs or metrics.
  - **It keeps working while the control server is away,** which is when people need logs most, as PRD principle 5 asks.
  - **It costs the control plane nothing per line.** The 250 MB budget for control plane and agent would otherwise carry a whole fleet's log traffic.
  - **A fleet's egress is spread** over its servers, not funnelled through one.
  - **The price is a key on every server in scope,** and egress from each to the endpoint. The plan says both: "Every server in scope holds this key. Use one that can only send." and "Each server sends to otel.example.com:443."
- **The control plane sends what only it has:** Activity and the audit log, from the store, with its position in the store (slice 4).
- **Placement.** A drain is a desired resource of each server it may read from, and its connection's values are sealed to those servers alone (ADR 0022, ADR 0054):
  - An organization drain goes to every server its selector names, or to all servers.
  - A project drain goes to the servers that run any service in its scope. The engine adds it to a server in the same change that first places one of the scope's services there, and removes it in the change that takes the last one off. So a server that runs nothing of the project never holds its key. That's how a link's secrets reach only the servers that run its app.
  - The agent keeps the drain in its desired record, values included, so it sends after a restart without the control plane. A deletion's tombstone stops it.
- **Older agents.** `Hello.drains` says an agent can run drains, and which sources and kinds it can send. A server whose agent can't isn't placed, and the drain's plan says so: "web-4's agent can't send logs to a drain. Upgrade it first." with **Upgrade agent**.

### 4. Reading the sources, with a position and no spool of Dockwell's own

Every source already lives somewhere it can be read again from. A drain keeps a **position** in it, not a copy of it, so the agent's memory and disk stay flat however long an endpoint is down.

- **Container logs from Docker's files.** Where a container logs to `json-file` and the engine's data root is readable (`/info`'s `DockerRootDir`, the agent's own Docker), the agent reads `<root>/containers/<id>/<id>-json.log` directly, as log shippers do.
  - One goroutine per drain on a server reads every container's file in turn, through one 64 KiB buffer, woken by inotify. That costs no Docker connection per container.
  - Each line is decoded without allocating, as 0109's journal parser does. The 16 KiB line cut and level inference are ADR 0025's, shared code.
  - **Rotation:** the agent holds a file's descriptor through Docker's rename, so it reads a rotated file to its end. If it fell further behind, it reads the compressed older files (`.1.gz`, `.2.gz`) while Docker keeps them.
  - **A removed container** is read to its end from what the agent kept of it (ADR 0025's archive).
- **Elsewhere through Docker's API.** A container on another driver with dual logging, or on an engine whose data root the agent can't read (rootless Docker), is followed through Docker's log API, with ADR 0025's place: a time and how many lines share it.
  - At most 32 such follows per drain on a server. Past that, the drain's status names the containers it doesn't read, with the fix: "Docker logs 50 containers on web-2 with the local driver. Drains read 32 of them." with **Use json-file** (Docker settings, [ADR 0107](0107-docker-inventory-and-changes-on-a-server.md)).
- **The journal** for Dockwell's own logs and the system log, through `journalctl -o json` with `--after-cursor`, under ADR 0067's rules and output fields.
- **The ingress's access log** to a file Caddy rolls, at 10 MiB and 2 kept (slice 4). It's turned on only while a drain on that server sends access logs, and off again after.
- **Metrics** from the samples the agent already takes (ADR 0040), folded into minutes. They're kept in memory only: at most 15 minutes and 256 KiB for each drain on a server. Past that, the oldest minute goes and is counted.
- **Positions are written to `<data>/agent/drains/<drain>.pos`** after each batch the endpoint accepted, at most every 5 s, synced and renamed into place as desired records are. A position is a file's device, inode and offset, with its first line's time to tell a reused inode; or a place by time; or a journal cursor.
  - So an agent restart sends again at most the last 5 s, and loses nothing Docker still has.
  - The file is `0600` in the agent's `0700` data folder and holds no log text.
- **Delivery is at least once.** Each log record carries `log.record.uid`, a hash of its container and offset (or its cursor), so a store that deduplicates can, and Loki drops exact repeats itself. Order holds within a container and within the journal, not across them.

### 5. Bounded memory, batching, retries and what's dropped

- **Batches** close at 1,000 records, 512 KiB of uncompressed payload, or 2 s, whichever comes first. They're compressed with gzip at the fastest level, through one pooled writer per agent.
  - That fits every provider's request limits: Datadog's 1,000 entries and 5 MB, Loki's and an OTLP collector's defaults.
  - A record longer than a provider takes is cut, and says so (Datadog's 1 MB a log is past the 16 KiB line cut anyway).
- **One batch in flight and one filling,** for each drain on a server. So a drain holds at most about 1.2 MiB, and 8 drains about 10 MiB at the worst moment. Slice 1 measures the real figure, and holds the whole within the budgets (section 10).
- **The pace is shared fairly,** as ADR 0025's reading is. A server's `pace` for a drain is divided evenly between the services it reads, and a quiet service's unused share goes to the rest. One flooding service can't stop the drain carrying another's lines. A drain's reading also counts against ADR 0025's 64 MiB/s ceiling for the server, as a reader would.
- **A drain that is slow falls behind; it doesn't drop.** Reading stops while a batch waits, and the position stays.
  - **What's lost is only what its source loses meanwhile:** what Docker rotated away past its 50 MiB, a container removed past what was kept, a journal vacuumed, or the oldest metric minute past 15.
  - Each loss is counted exactly where it can be: bytes and lines between the position and the oldest data left. "At least" is used where Docker's compressed files hide a line count.
- **Retries.**
  - A batch that fails on the network, a timeout (10 s to connect, 30 s for the request), a 408, a 429 or a 5xx is sent again. The waits are 1 s, 2, 4 and so on up to 5 minutes, with jitter, or as long as `Retry-After` asks, up to an hour.
  - Nothing else is read meanwhile, so a down endpoint costs one batch of memory and a timer.
- **Refusals.**
  - **A 400 or 413** splits the batch in two and tries each half, once. A half refused again is dropped and counted as `REFUSED`, with the endpoint's status and its own error code, never a body.
  - **A 401 or 403** stops the drain on that server: "Loki refuses the key. Nothing is sent until it's replaced." with **Replace key**. The position holds, and the agent tries again every 15 minutes. It doesn't retry faster, so a revoked key can't lock an account.
- **A drain down for hours.** Positions hold. Docker's files, the journal and the access log's file are the spool.
  - When the endpoint comes back, the drain catches up at its pace, oldest first.
  - Datadog takes logs up to 18 hours old. Older ones are dropped as `TOO_OLD` and counted, rather than sent to be refused.
  - **No disk spool.** A spool of Dockwell's own would duplicate what Docker already keeps on the same disk, and on a small server would compete with the apps for it. The cost is that a log that rotates faster than the endpoint's outage is lost, which is counted and said.
- **Drop reasons** are an enum, reported per drain, server and source: `ROTATED` (the source moved on first), `REFUSED`, `TOO_OLD`, `METRICS_FULL`, `UNREADABLE` (a file or a journal that broke). They're cumulative since the drain started on that server, kept in the position file, so a restart doesn't zero them.

### 6. Privacy and safety

- **Values Dockwell knows are secret are masked** in every log record a drain sends, on the agent, before batching. This amends ADR 0025's "Nothing is redacted" for drains alone: a drain sends lines past Dockwell's permissions, to whoever reads the store, for as long as it keeps them. The panel's own reading is unchanged.
  - **What's known:** the values of the secrets each service's spec uses, and of the connections linked to it, from its desired record (ADR 0054), at the pinned revisions. Matched in the forms they're printed in: as they are, JSON-escaped, and URL-encoded.
  - **How:** one matcher for the server, built when a revision changes what's known. A matching value becomes `[secret NAME]`, naming the variable, which isn't secret. A value under 8 bytes isn't matched, as it would mask common words, and the drain's page says how many were skipped and whose.
  - **It's a backstop, not a promise.** The drain's form says what it sends in one line: "Values Dockwell knows are secret are masked. Anything else an app prints is sent as printed." ADR 0025's reason holds: Dockwell can't find a secret it doesn't know.
- **Personal data** is what apps print, and Dockwell can't tell it apart. For the ingress, where it can:
  - client addresses go masked to /24 and /48 unless `client_addresses` is `full`;
  - query strings are left off unless `query_strings` is on;
  - Caddy's own redaction of `Authorization`, `Cookie` and `Set-Cookie` stays, and Dockwell's filter of `key`, `code` and `state` applies whatever the option says.
- **Who may add a drain.** A drain is a way to read, for whoever reads the endpoint, after the person who made it has gone. So it needs at least the right to read what it sends, and more where the data is sensitive:

| Sends | Who may propose | Who may apply |
| --- | --- | --- |
| Container logs and metrics, scoped to a project's open environments | A developer or above in that project; a token with `TOKEN_GRANT_LOGS` narrowed to it ([ADR 0071](0071-api-tokens-narrowed-to-projects-and-a-role.md)) | The same |
| The same, in a protected environment | As above | An admin or the owner, with a passkey, as any change there ([ADR 0049](0049-roles-and-invites-by-project.md)): a developer's plan waits |
| Anything across every project, or by server selector | An install admin | An install admin |
| Host metrics, Dockwell's own logs, containers Dockwell didn't make, ingress access logs, Activity across the install | An install admin | An install admin |
| The system log | An install admin, signed in, never a token (ADR 0067) | The same, with a passkey |
| The audit log | The owner, signed in, never a token | The same, with a passkey |

  - A drain's scope and sources decide which row applies, by the strictest. Widening a drain is planned as the stricter row. The protection of an environment is read as ADR 0049 reads it, at propose and at apply, by the stricter of before and after.
  - **A viewer can't add one,** as a viewer only reads in Dockwell.
  - **Changing a drain's connection, or the connection's endpoint,** is planned as making a new drain. A key that stays may only follow the endpoint it was saved for, as ADR 0044 holds for alert channels. So nobody can point a drain at a host of their own without the right to make one.
- **On record.**
  - Each drain change is on Activity with its plan.
  - Each server starting or stopping a drain's log source writes `logs.read` once, with the drain as the actor's surface and the service or the server's system log as the subject. That's what ADR 0025 and ADR 0067 record for a reader, without the hourly repeat, as a drain is one standing reading.
  - Revealing a drain connection's values is ADR 0099's, an admin's with a passkey. A token never reveals one.
- **Where a drain may send.** Agents dial through netguard's `DialFunc` from the host:
  - TLS with the certificate verified, or the connection's own CA for syslog;
  - no link-local or metadata address, no proxy from the environment, no user and password in a URL, no redirect followed;
  - the answer read up to 64 KiB, its status and error code kept, never its body.
  - **The host never dials its own loopback,** its own addresses, Docker's bridges or the link range (`10.233.0.0/16`), as ADR 0099 holds for the host. Telemetry is a POST a person aims, and from the host those reach Caddy's admin API and every project's ports.
  - **A private address on the server's network is allowed,** as alerts allow one, for a collector elsewhere on the server's LAN.
  - **A collector run as a Dockwell service** on the same server is named as a target, `service` and `port` in place of a URL. The agent dials only that service's container addresses, on that port, and TLS may be off for it alone.

### 7. Metrics: names, labels, resolution and cardinality

- **One minute,** for every metric, every endpoint. Gauges send the minute's average, with its highest as a second point where the endpoint has a type for it (OTLP's summary, Datadog's `max`), and as `<name>.max` elsewhere. Counters are cumulative, with their start time, as OTLP's sums are. Finer resolution is open question 3.
- **Names follow OpenTelemetry's semantic conventions** where one fits, under `dockwell.` where none does. The same names go to every endpoint, Datadog's included.

| Metric | Unit | Attributes |
| --- | --- | --- |
| `system.cpu.utilization` | 1 | |
| `system.cpu.load_average.1m` | 1 | |
| `system.memory.usage`, `system.memory.utilization` | By, 1 | `system.memory.state` (`used`, `free`) |
| `system.paging.usage` | By | `system.paging.state` |
| `system.filesystem.usage`, `system.filesystem.utilization` | By, 1 | `system.device`, `system.filesystem.mountpoint`, `system.filesystem.state` |
| `system.disk.io`, `system.disk.operations` | By, {operation} | `system.device`, `disk.io.direction` |
| `system.network.io` | By | `network.interface.name`, `network.io.direction` |
| `system.uptime` | s | |
| `container.cpu.usage` | {cpu} | the replica's attributes below |
| `container.memory.usage` | By | |
| `dockwell.container.memory.limit` | By | |
| `dockwell.service.replicas` | {replica} | `dockwell.health` (`healthy`, `unhealthy`, `starting`, `stopped`) |
| `dockwell.drain.sent`, `dockwell.drain.dropped` | {record} | `dockwell.drain`, `dockwell.source`, `dockwell.reason` |

- **Resource attributes:**
  - for every record: `host.name` (the server's name), `host.id` (its ID), `host.arch`, `os.type`, and `dockwell.server.labels` as one sorted string;
  - for a service's records: `service.name`, `service.namespace` (the project), `deployment.environment.name`, `service.instance.id` (the replica, as `web-1`), `dockwell.revision`, `container.id`, `container.name`, `container.image.name`.
- **Cardinality.**
  - **Container metrics are keyed by service and replica, never by container ID** (the ID is an attribute on logs only). A deploy makes a new container and keeps its replica's series, so series don't grow with every deploy.
  - **Every metric's attribute values come from Dockwell's own bounded sets:** ADR 0065's 128 containers, 16 disks and 16 interfaces a server, and nothing an app prints. A server sends at most about 560 series.
  - **The plan states the series a drain adds:** "About 740 series from 3 servers." For Datadog, the plan adds that Datadog bills metrics sent this way as custom metrics. Container metrics are a source of their own, off by default for a `datadog` connection.
- **Loki gets 5 labels** and nothing else as a label: `service_name`, `service_namespace`, `deployment_environment`, `host_name`, and `dockwell_source` (`container`, `journal`, `dockwell`, `access`).
  - The level, stream, replica, revision, container ID and `log_record_uid` go as structured metadata.
  - A Loki that refuses structured metadata (older than 3.0, or turned off) is found by the live check. Its drain sends the level as a sixth label and leaves the rest out, with the state "Loki doesn't keep structured metadata. Replica and revision are left out."
- **Datadog** logs carry `ddsource: dockwell`, `service`, `hostname`, `status` from the level, and `ddtags` with the project, environment, replica, revision and source.
- **Syslog** uses RFC 5424:
  - APP-NAME is the service, cut to 48;
  - HOSTNAME is the server;
  - MSGID is the source;
  - structured data `[dockwell@32473 project="shop" environment="production" replica="1"]`. 32473 is the enterprise number RFC 5612 keeps for examples. Slice 3 replaces it with Dockwell's own, or drops structured data if none is assigned by then.
  - Severity comes from the level.

### 8. Health, and surfaces

- **Agents report each drain's state** on the main stream as `DrainStatus`: every 30 s while it changes, and on connect. It carries:
  - the last batch accepted and its time;
  - how far behind the drain is, by time and by bytes;
  - the error now, if any, as a code;
  - sent and dropped counts by source and reason.

  The control plane keeps the newest from each server in memory, and an agent sends it again as it reconnects, so nothing needs a table.
- **A state with an action,** never a log to read, on the drain's row and page:
  - "Sending · 2 s behind".
  - "Behind by 14 minutes on 3 servers" with **Show servers**.
  - "Loki refuses the key. Nothing is sent until it's replaced." with **Replace key**.
  - "web-2 can't reach otel.example.com:443" with **Check again**, and **Copy 203.0.113.40/32** where an allowlist is the likely cause, as ADR 0099's check does.
  - "Lost 12,400 lines on web-2 since 09:12. Docker rotated them first." with **Raise pace**.
  - "Paused" with **Resume**.
- **An alert.** A new default rule, `drain-failing` (warning, daily, ADR 0044's `alerts.defaults`), fires when a drain hasn't delivered from a connected server for 10 minutes while it has something to send, or has dropped anything for a reason other than `TOO_OLD` in the last 10 minutes. It names the drain and server, and the panel links the fix above.
- **The live check,** from each server in scope, at plan, at apply and on **Check**:
  - it sends one record tagged `dockwell.check` with a random ID, and reads the status;
  - for Loki it also asks `/loki/api/v1/labels`, which tells whether the key can read; a key that can says so as a state: "This key can read logs too. A key that can only send is safer.";
  - for Datadog, `/api/v1/validate`.

  The check never reads a body, as ADR 0099 says.
- **The panel:**
  - **Settings → Integrations gains "Log and metric drains"**, beside Object storage, with a row for each drain: its endpoint's host, what it sends, its scope and its state. **Add drain** opens a sheet.
  - **The sheet:** a connection picker (with **New connection**, its kind's form inline), the sources as checkboxes with container logs on, the scope defaulting to the project the sheet was opened from, or every project from Settings, and the minimum level. Pace and access log options sit under **More**. The check runs as the connection is chosen, and the plan follows.
  - **An app's Logs tab** says where its logs go in one line in its head: "Sent to Loki (loki.example.com)". Anyone who reads the logs sees it, so nobody is surprised that a line leaves. **Drains** opens the drain for an admin.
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
- **Docs:** `docs/drains.md` covers each kind, the record formats, `https_json`'s schema and signature (as `docs/webhooks.md`), the labels and metric names, and what's lost when. `docs/security/logs.md` gains what a drain sends and what it masks.

### 9. Numbers, migration and capabilities

- **Proto block 770 to 779.** The highest used block on shared messages is 760 to 769 (ADR 0140). Nothing on main or any open branch uses 770 to 779 (checked on 2026-12-16 at `57c288d62`). New messages number from 1.
  - `resource/v1alpha1/specs.proto`:
    - `ConnectionSpec.otlp` 770, `loki` 771, `datadog` 772, `syslog` 773 and `https_json` 774, each a message of its kind's parts;
    - `LinkKind` `LINK_KIND_OTLP` 770, `LINK_KIND_LOKI` 771, `LINK_KIND_DATADOG` 772, `LINK_KIND_SYSLOG` 773, `LINK_KIND_HTTPS_JSON` 774;
    - `DrainSpec`, a new message;
    - `AlertRule.Condition` `CONDITION_DRAIN_FAILING` 770.
  - `v1/connection.proto`: `CheckConnectionRequest` 770 to 774 by kind, and `ConnectionInfo.drains` 775, the drains that use it.
  - `v1/drain.proto`: `DrainService` and its messages, numbered from 1.
  - `v1/change.proto`: `ChangeSummaryKind` 770 ("Send shop's logs to Loki").
  - `v1/event.proto`: `EventKind` `EVENT_KIND_DRAIN` 770, and `Event.drain` 770 for a drain's state changing (failing, recovered, losing).
  - `agent/v1/agent.proto`:
    - `Hello.drains` 770, with the kinds and sources the agent can send;
    - the agent's `DrainStatus` stream message at 771;
    - `DrainCheckCall` 772 and its answer 773.
  - The drain itself travels in `DesiredResource` as any resource does, with no new field.
- **Migration.** Slices 1 to 3 add none: drains and connections are resources, health is in memory, and positions are agents' files. Slice 4 adds `drain_positions` (drain, source, position, time) for the control plane's own sources. It takes the next number after main's, 0089 today.
- **The agent build** gains `internal/drain` (sources, positions, batching, pace and masking) and `internal/drain/otlp`, `loki`, `datadog`, `syslog` and `jsonl` (encoders):
  - **No OpenTelemetry SDK and no generated OTLP types.** `internal/drain/otlp` writes OTLP's protobuf with `protowire` from Go structs of its own, so the agent registers no OTLP descriptors. The agent's own protocol's descriptors already hold about 2.1 MB live (ADR 0060). Tests check its bytes against `go.opentelemetry.io/proto/otlp`, which only tests import.
  - **OTLP over gRPC goes through `connectrpc.com/connect`'s gRPC protocol,** with a codec that passes those bytes through. The agent already links connect.
  - **gzip is the standard library's.**
  - `cmd/dockwell/build_test.go` lists the new packages, and no new module.

### 10. Tests and budgets

- **`make logs-load` gains a drain,** to a sink in the harness that accepts OTLP/HTTP and Loki pushes, can stall, and can refuse. The existing limits hold the agent: 40 MB and one core, with stats on time throughout. It runs with:
  - the flood with one drain sending and 20 readers following;
  - the same with the drain's endpoint down for the whole run, where the agent's memory must stay flat and the position must hold;
  - the endpoint coming back, where the drain catches up at its pace and `dropped` matches what Docker rotated away, checked against the writer's own count;
  - two drains, one up and one down, where the up one keeps sending;
  - 8 drains, as the cap.
- **`make budgets`** runs an idle agent with one drain on to a local sink, and states the cost beside main's. The target is under 1 MB.
- **`make small-host`** runs with a drain on, as it changes the agent's log memory path.
- **Real services in CI.** `scripts/drain-tools.sh <dir>` fetches pinned releases of Loki and the OpenTelemetry Collector, as `scripts/ingress-tools.sh` fetches Caddy. Tests run against them when `DOCKWELL_TEST_LOKI` and `DOCKWELL_TEST_OTELCOL` name them. CI sets both and fails the job if any skips.
- **On real Docker** (CI's Docker job, `TestDrain...OnRealDocker`): rotation with compression while a drain is behind, a container removed mid-read and finished from the archive, an agent restart mid-batch sending again at most the last batch, and the `local` driver's fallback.

### 11. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: container logs to OTLP over HTTP and to Loki, from each agent.**
   - What it does:
     - the `otlp` (HTTP) and `loki` connection kinds, with templates, the live check, and the "serves no app" rule;
     - the `drain` resource with project and every-project scopes, placement by where the scope's services run, and the permissions table's first three rows;
     - the file reader with positions, rotation and the archive, and the API fallback;
     - pace, batching, retries, refusals and drop counts;
     - masking of known secrets;
     - `DrainStatus`, the states, and `drain-failing`;
     - `logs.read` on start and stop;
     - the Integrations section, sheet and mock, the app's Logs line, the server's row, the CLI, and `docs/drains.md`.
   - Proto: `ConnectionSpec` and `CheckConnectionRequest` 770 and 771, `LinkKind` 770 and 771, `DrainSpec`, `DrainService`, `AlertRule.Condition` 770, `ChangeSummaryKind` 770, `EventKind` and `Event.drain` 770, `ConnectionInfo.drains` 775, agent 770 to 773.
   - Packages: `internal/drain`, `internal/drain/otlp`, `internal/drain/loki`, `internal/agent` (the drain's runner and placement), `internal/agent/logs` (the shared line cut and level, and a file reader), `internal/resource/drain`, `internal/resource/connection`, `internal/revision` (placement with the scope's services, the permission rows), `internal/control/drains`, `internal/alert`, panel, CLI.
   - Tests:
     - encoders against generated OTLP types and Loki's push format;
     - positions across rotation, a reused inode, a truncated file and an agent restart;
     - the pace's fairness, with a flood beside a service of 100 lines a second losing none of it;
     - retries, `Retry-After`, a 413's split, and a 401 holding without retrying faster than 15 minutes;
     - masking: as-is, JSON-escaped and URL-encoded values, a value split across a 16 KiB cut, short values skipped and counted;
     - the engine refusing a linked or shared connection, a ninth drain on a server, and a developer's drain in production waiting;
     - placement following a service onto a new server and off the last one;
     - netguard refusing loopback, the server's own addresses, bridges and metadata;
     - `make logs-load`, `make budgets` and `make small-host` as section 10, and the real Loki, Collector and Docker tests.
   - e2e: `web/e2e/drains-flow.ts`, with a sink on the stand:
     - add a Loki connection and a drain for one project from the app's Logs tab;
     - see the check pass and the plan's lines;
     - apply, and see a line the app printed arrive at the sink with its secret masked;
     - stop the sink and see "Behind", then the alert;
     - start it and see the state recover.

     Shots on desktop and phone.
2. **Slice 2: metrics, and OTLP over gRPC.**
   - What it does: host and container metrics as section 7, minutes in memory with their bound, the series count in the plan, OTLP's gRPC protocol, and the drain's own `dockwell.drain.*` metrics.
   - Proto: `DrainSpec` gains nothing beyond its sources. `CheckConnectionRequest` 770 takes gRPC.
   - Tests: names and attributes against the conventions table, cumulative counters across an agent restart (start time moves, no negative rate), the series bound at 128 containers, 16 disks and 16 interfaces, a deploy keeping series, and the Collector over gRPC.
   - e2e: the slice 1 flow adds metrics and sees the series count in the plan and a host metric at the sink.
3. **Slice 3: Datadog, syslog over TLS, and JSON lines.**
   - What it does: the three kinds, their encoders, checks and templates, Datadog's `TOO_OLD` rule and the custom-metric line in the plan, syslog with RFC 5425 framing and a CA of its own, and JSON lines signed as webhooks are.
   - Proto: `ConnectionSpec` and `CheckConnectionRequest` 772 to 774, `LinkKind` 772 to 774.
   - Tests: each encoder against recorded requests from the providers' documentation, a TLS syslog receiver in the test, the signature checked as `docs/webhooks.md` says, and 18-hour-old lines dropped and counted.
   - e2e: the flow sends to a JSON lines sink and checks a signed body.
4. **Slice 4: Dockwell's own logs, the system log, containers Dockwell didn't make, ingress access logs, Activity and the audit log.**
   - What it does:
     - journal sources with cursors;
     - Caddy's access log turned on to a rolled file while a drain wants it, with masked addresses and no query strings by default;
     - server-selector scope;
     - the control plane's sender for Activity and the audit log, with positions in the store;
     - the permissions table's last rows.
   - Migration: `drain_positions`, main's next number (0089 today).
   - Tests: the journal's cursor across an agent restart and a vacuum, Caddy's access log on and off with no restart of the ingress (real Caddy, `DOCKWELL_TEST_CADDY`), masking of addresses and queries, Activity's position across a control plane restart on SQLite and Postgres, and the owner-only audit source refused to an admin and to every token.
   - e2e: an admin adds a server-selector drain of the system log with a passkey, and sees a journal line at the sink.

### Open questions

1. **The audit log as a source, and the edition.** The PRD gives Organization "unlimited audit retention and export", while [ADR 0047](0047-the-audit-log-for-a-person.md) exports everything in Community until packaging is decided. A drain of the audit log is an export. Recommendation: build it in slice 4 as the owner's, unrestricted, and let the packaging decision's own record settle the edition, as ADR 0047 does.
2. **A disk spool.** This record keeps none. If people lose logs to rotation during long outages, a bounded spool (say 256 MiB a server, beside ADR 0025's archive) can come later, behind the same positions.
3. **Resolution finer than a minute.** Agents sample every 10 s. Recommendation: offer 10 s for host metrics only, once asked, as it sextuples series points and Datadog's bill.
4. **Masking by pattern** (card numbers, emails, tokens of known shapes). Recommendation: keep it out. A pattern is a promise Dockwell can't keep, and a cost on every line. A collector a person runs can do it.
5. **Sending a drain's first hour of history.** Recommendation: an option for container logs only, later, sent oldest first and paced, if people ask.

## Alternatives considered

- **Sending through the control plane.**
  - It would keep endpoint keys off servers.
  - But it would put a fleet's log traffic through one process with a 250 MB budget, and stop every drain while the control server is away. Every line would also cross the network twice.
  - Keys on servers are bounded instead: only the servers in scope get them, ingest-only keys are asked for, and the plan says where each key goes.
- **Running an OpenTelemetry Collector, Vector or Fluent Bit beside each agent.**
  - It would take every protocol on day one.
  - But it's a second process of 50 to 150 MB on every server, outside the agent's budget, plans and permissions, with a config language people would end up editing by hand. Pointing a drain at a collector a person runs, as a service or an address, keeps that path open.
- **The OpenTelemetry Go SDK in the agent.** It's the obvious library, but it brings its own exporters, batching and retry, plus descriptors and dependencies the agent build would carry on every server, whether or not anyone drains. ADR 0109 shows each MB is hard won. OTLP's wire format is small enough to write with `protowire`.
- **Following every container through Docker's log API.** It would reuse ADR 0025's reader whole. But it holds a Docker connection and buffers for each container, gives no file position to resume from, and puts every line through Docker's decoder twice. Reading `json-file` directly is what shippers do, and ADR 0025 chose that driver for it.
- **A spool of Dockwell's own on disk.** It would duplicate Docker's files on the same disk, and on a small server compete with apps for it. Positions in the sources the server already keeps give the same catch-up, up to what those keep.
- **Drain settings per app, in the app's spec.** Each app would carry an endpoint and a key, against "a connection Dockwell uses serves no app", and a fleet-wide change would be an edit of every app. A drain scoped to a project, or to every project, is one resource.
- **Masking nothing, as ADR 0025.** In the panel, Dockwell's permissions guard what's read. In a drain, the store's permissions do, and keep it for as long as they keep it. Masking what Dockwell knows costs one matcher and catches the commonest leak, an app that prints its own database URL.
- **Container ID as a metric label.** It's exact, but every deploy would make new series, which Datadog bills and Prometheus-style stores keep for their retention. The replica is stable across deploys.

## Consequences

- An install can send its apps' logs and its servers' metrics to the store a team already uses, from every server directly, with one plan.
- An agent reads continuously while a drain is on, where ADR 0040 and ADR 0025 had it read only while someone looked. The cost is bounded by each drain's pace and the 8-drain cap, and measured by `make logs-load`, `make budgets` and `make small-host` in each slice.
- An endpoint that's down costs no memory beyond one batch, and nothing is lost until Docker's own rotation passes it. Then the loss is counted and said, by server and source.
- Every server a drain reaches holds its connection's key, sealed in its desired record. A stolen server gives up a key that, as asked, can only send.
- Values Dockwell knows are secret are masked in what drains send. What the panel shows is unchanged.
- A developer can send their project's open environments' logs on their own. Production waits for an admin, and anything beyond a project is an admin's.
- The ingress gains an access log, written only while a drain wants it.
- The PRD's Observe row is met with OpenTelemetry and Loki in slice 1 and Datadog in slice 3. Traces stay with the apps.
