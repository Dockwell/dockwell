# Send logs and metrics to Loki, OpenTelemetry, Datadog, syslog or JSON lines

Open an app's **Logs** tab and choose **Add drain**, or go to **Settings → Integrations → Log and metric drains**. Choose what to send: logs, metrics, or both. Metrics are on by default for OTLP and JSON lines. For Datadog, which bills each series, server metrics alone are on for a drain of every project, and container metrics only when you turn them on. Loki and syslog take logs only. Select a saved connection or create a dedicated one. The provider picker fills the parts for Grafana Cloud, Honeycomb, New Relic, Axiom, Datadog, Better Stack and Papertrail. Use a key that can only send. A drain cannot use a connection shared with an app.

Choose a project and the services to include. Review the service names, servers, destination and rate in the plan. Only those service IDs are included. An empty selection sends nothing. Review a new plan to include new services, change the destination, or authorize a change of placement or protection.

Anyone who reads the app's logs can see where they go. The receiver controls who can read stored copies and how long they are retained.

## Receivers

| Protocol | Endpoint and authentication | What counts as acceptance |
| --- | --- | --- |
| Loki | The full push URL, typically ending in `/loki/api/v1/push`. Supply a tenant if needed. A user and password use Basic authentication. A token alone uses Bearer authentication. | HTTP 204 only. A 200 or 260 may mean ingestion is blocked. Dockwell retries. |
| OTLP over HTTP | The full logs URL, typically ending in `/v1/logs`. Metrics go to the same URL with `/v1/metrics` in place of `/v1/logs`, so a drain that sends metrics needs a URL that ends in `/v1/logs`. Supply the header name and its complete value, including any required prefix. | A successful HTTP response with a valid protobuf receipt. Rejected records in a partial success are counted and the accepted part is not retried. |
| Datadog | The site, such as `datadoghq.com` or `datadoghq.eu`, and an API key, sent as `DD-API-KEY` and never logged. Logs go to `https://http-intake.logs.<site>/api/v2/logs`, metrics to `https://api.<site>/api/v2/series`. | Logs: HTTP 202 only. Metrics: HTTP 202, with each series named in its `errors` counted as rejected. 408, 429 and 5xx are retried. 400 and 413 refuse the batch, after it's split once. |
| Syslog over TLS | A host and its TLS port, such as 6514. The receiver's certificate is checked against public roots, or against a CA of your own that you paste or load under **Your own CA**, and nothing else. Better Stack's source token goes in structured data, with its element and parameter names, which the Better Stack template fills. | **No receipt.** A record written to the connection counts as sent. A batch whose write fails is sent again on a new connection. Lines in flight when the connection drops can be lost: the batch written before the drop is counted as a gap with its times, as nothing says whether it arrived. |
| JSON lines | An HTTPS URL, one header that signs in, such as `Authorization`, and a signing secret. | Any 2xx. 408, 429 and 5xx are retried. Any other 4xx refuses the batch. |
| OTLP over gRPC | The collector's address, such as `https://otel.example.com:4317`, over TLS with HTTP/2. A receiver that doesn't offer HTTP/2 in its TLS handshake gets no request, and so neither the key nor the payload. Headers are sent as gRPC metadata. | `OK` in the trailers. Rejected records or data points in a partial success are counted. `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `ABORTED`, `OUT_OF_RANGE`, `DATA_LOSS` and `CANCELLED` are retried, and `RESOURCE_EXHAUSTED` only with `RetryInfo`, for as long as it asks. `UNAUTHENTICATED` and `PERMISSION_DENIED` stop the sender as a refused key does. Any other code refuses the batch. |

The check sends a synthetic `dockwell.check` record from each selected server, and a `dockwell.check` metric point when the drain sends metrics. For Loki it also checks whether the key can list labels. For Datadog it first checks the key at `/api/v1/validate`. For syslog it completes TLS and writes the record, as there's no receipt to read. A check sends what the drain sends: a drain of metrics alone is checked with a metric point alone. The metric point is the same series every time, so repeated checks don't add series that Datadog bills. A private destination needs an install admin's approval. Until then the check verifies TLS without sending credentials. Loopback, metadata, the server itself, Docker networks, mesh ranges and control plane addresses are excluded.

OTLP uses protobuf and gzip by default. Resource attributes include `service.name`, `service.namespace` (project), `deployment.environment.name`, `host.name`, `service.instance.id`, `container.id`, `container.name`, `container.image.name` and `dockwell.revision`. Each record has a timestamp, body, severity, `log.iostream` and `log.record.uid`.

Loki receives gzipped JSON with the labels `service_name`, `service_namespace`, `deployment_environment`, `host_name` and `dockwell_source`. The timestamp is in nanoseconds. Level, stream, replica, revision, container ID and record ID are structured metadata. With older Loki versions, level becomes a label and structured metadata is omitted.

Datadog receives gzipped JSON. Each line carries `ddsource: dockwell`, `service`, `hostname`, `status` from the level (`warn` is `warning` and `fatal` is `critical`), the time in milliseconds, and `ddtags` with `project`, `environment`, `replica` and `source:container`. The container's ID, name and image, the revision, the stream and the record ID go as attributes under the names OTLP uses. Datadog takes lines up to 18 hours old: an older line is counted as `TOO_OLD` and not sent. A batch, at most 1,000 records and 256 KiB, is within its intake's 5 MB and 1,000 records.

Syslog receives RFC 5424 records framed by octet counting, as RFC 5425 sends them over TLS. The facility is user-level, and the severity follows the level. HOSTNAME is the server, APP-NAME the service cut to 48 characters, and MSGID `container`. Structured data is `[dockwell@32473 project="shop" environment="production" replica="…" uid="…"]`, where 32473 is the enterprise number RFC 5612 keeps for examples. A record is at most 8,192 octets, the size every receiver must take: a longer line is cut to fit, and counted as cut.

JSON lines receive a POST of `application/x-ndjson`, not compressed, one JSON object a line:

```json
{"type":"log","time":"2026-12-17T09:12:03.123456789Z","level":"info","body":"GET /health 200","resource":{"service.name":"api","service.namespace":"shop","deployment.environment.name":"production","host.name":"web-2","service.instance.id":"…","container.id":"…","container.name":"…","container.image.name":"…","dockwell.revision":"7"},"attributes":{"log.record.uid":"…","log.iostream":"stdout"}}
{"type":"metric","time":"2026-12-17T09:13:00Z","name":"container.memory.usage","unit":"By","kind":"gauge","avg":104857600,"max":125829120,"resource":{"host.name":"web-2","service.name":"api"},"attributes":{}}
{"type":"metric","time":"2026-12-17T09:13:00Z","name":"system.network.io","unit":"By","kind":"counter","value":7340032,"start":"2026-12-17T08:00:00Z","resource":{"host.name":"web-2"},"attributes":{"network.interface.name":"eth0","network.io.direction":"receive"}}
```

A metric's `time` is the end of its minute. A gauge has the minute's average and its high. A counter is cumulative, with its start. With a signing secret, each body has a `Dockwell-Signature` header, signed exactly as a webhook's is: check it as [Receiving alerts by webhook](webhooks.md#checking-the-signature) says, over the body as it arrives.

## Activity and the audit log

In the drain sheet choose **Every project**. Turn on **Activity** for the install's timeline or **Audit log** for the audit trail. Turn off app logs, metrics and server logs to send only these events. The control server checks the destination and sends the events itself. No agent gets a grant or key for this drain. If you also select sources on agents, the plan creates two drains on the same connection. Those agents get the key for their own drain.

| Source | Who can approve | Body | Loki’s `dockwell_source` |
| --- | --- | --- | --- |
| Activity | An install admin. A token also needs the logs grant. | The timeline’s `Event` in JSON, including changes as they progress | `activity` |
| Audit log | Only the owner in a session, with a passkey. No API token can export it. | The `AuditEvent` returned by `ListAuditEvents`, in JSON | `audit-log` |

Each source starts when you turn it on and sends no history. Changing the pace keeps its place. Editing the connection, including rotating its key, holds delivery for review. Dockwell keeps recording events while the drain is on hold. Approve the drain again to resume from the saved position. **Pausing** the drain, removing it or its source, or choosing a different connection ends the run. Starting again covers new events only.

A later update goes out as a new record with the same event ID. Activity includes each change of state and samples the latest step progress once per sender turn. The log timestamp is when the record was written. The original event time is in the body.

The control server sends at least once while the destination accepts the records and the outbox still holds them. A restart, a restore or a change of sender can repeat a batch. Where the protocol carries `log.record.uid`, use it to deduplicate records. Retries keep that ID. Events written after a restore get fresh IDs. Syslog is best effort. Records use level `info` and share the drain's pace equally between selected sources. A record larger than 256 KiB or too large to encode in a batch by itself is passed over and counted as cut. If Dockwell can't render a record, it sends the ID, kind and a short message and counts it as cut. The receiver limits above still apply.

Dockwell removes an entry once every drain of its source has passed it, or after 30 days even if a drain is behind or on hold. A warning shows how many records expired and when Dockwell last detected a loss. **Raise pace** can help a drain catch up while it is behind. It cannot recover expired records. A past loss alone does not fire **Drain failing**.

Only the owner sees health events and alerts for a drain that includes the audit log. These events go to the audit log and stay out of Activity exports and shared alert channels.

## A server's own logs

A drain for every project can send what each server writes itself, beside or instead of its apps' logs. Turn on any of these in the sheet, then choose the servers: every server, or those a label selector such as `pool:web` matches. The plan names the servers each source reads. It resolves the selector to those servers when you apply it. A server that comes to match later isn't read until a new plan adds it. A server that leaves the selector stops the drain at once, and it stays stopped, even if the server matches again, until you review a new plan. Each source on each server starts from when it was turned on: turning one off and on again never sends what came while it was off.

| Source | What a record is | Loki's `dockwell_source` | Who can send it |
| --- | --- | --- | --- |
| Dockwell's own logs | A line of the `dockwell` unit's journal, which on the control server covers the control plane too | `dockwell` | An install admin, signed in to the panel, approving with a passkey. Never a token. |
| System log | A journal entry, with its unit and priority, or a line of `/var/log/messages` on a server that keeps no journal | `journal` | The same |
| Containers Dockwell didn't make | An unmasked line from a container Dockwell has never managed | `container` | An install admin |
| Access logs | A request to the ingress | `access` | An install admin |

- **The system log** is read through `journalctl -o json`, from a position of the entry's seqnum and boot, so a restart of the agent or a reboot of the server reads on from the last entry sent. When the journal no longer has that entry, as after a vacuum, what came between is gone: the drain counts one gap from its time to the oldest entry left, and says "Some lines were lost to a journal vacuum". On a server that keeps no journal, `/var/log/messages` is read from a position of its device, inode, offset and first 256 bytes. A rotation by rename is read to its end, then each file rotated after it, oldest first by its name's number or date, then the new file. At most 8 rotated files are read, and compressed ones aren't. A rotated file that isn't read counts a gap when it was written after the drain began, as do rotated files that can't be put in order, as with numbered and dated names side by side. A copytruncate, a file that shrank, or a file whose first line changed counts a gap and reads on from the new start. A server with neither says "No system log to read". The system log and Dockwell's own logs are a session's alone, as in the panel, because they hold what any process on the server prints.
- **Containers Dockwell didn't make** sends unmasked logs from the first 32 eligible containers by name on each server. Docker labels exclude containers Dockwell creates. The agent remembers containers it takes on by ID, even after release. A full or unavailable list holds only these unmasked logs. You can still deploy and take on containers.

  Choose **Show server** in the drain, then **Terminal**.
  - If all 256 entries are in use, remove only containers you no longer need. Stopped containers still count. The agent frees entries automatically once Docker confirms the containers are gone.
  - If the agent can't save the list, check free space and restore write access to the agent's `managed` directory. The agent retries automatically.
  - If the list is damaged or missing, the agent rebuilds it automatically from Docker's next complete list, including stopped containers. It does the same on startup if more than 256 IDs needed protection, even if the adoption record that held the extra IDs is missing. Until then, unmasked logs stay on hold.
  - After the agent rebuilds the list, unmanaged containers that were already present send no logs. Recreate them to include them. New containers qualify as usual.
  - If the agent can't read or write its adoption record, unmasked logs stay on hold. Check the agent's storage and access to `adopted-containers.json`.
- **Access logs** turn on the ingress's access log while a drain on that server sends them, to a file Caddy rolls at 10 MiB, two kept, and off again after, or when the drain's grant on that server ends, with no restart of the ingress. An agent that was stopped when the grant ended turns it off as it starts, and tries again each minute until the ingress takes it. Each record's body is a JSON object of the request:

  ```json
  {"host":"shop.example.com","method":"GET","path":"/cart","status":200,"size":5120,"duration_ms":12.5,"upstream":"10.233.0.4:8080","client":"203.0.113.0"}
  ```

  Under **More**, **Client addresses** are masked to their /24 or /48 by default, or sent whole, and **Query strings** are left off by default. A setup link's `key` and a sign-in's `code` and `state` are left out whatever you choose. Request and response headers aren't written to the file.

Each source starts from when it was turned on, and every record's own time is compared with that, at every read: a record from before is skipped, and one with no time of its own is counted as cut. A syslog line's time is to the second, in the server's own time zone, so a line in that first second is skipped. A line of the journal or a file longer than its bound is passed and counted as cut: 32 KiB of journal JSON, 16 KiB of `/var/log/messages` and 16 KiB of an access log line. A message is cut to 16 KiB. An agent from before these sources is never sent a drain of them: upgrade it first.

## Metrics

Each server sends one point a minute for each series, built from the samples the agent already takes for the panel, every 10 seconds while nobody watches. It samples whether or not the control server is reachable. A minute less than half covered by samples is left out, never sent as zero.

| Metric | Type | Unit | Attributes |
| --- | --- | --- | --- |
| `system.cpu.utilization` | gauge | 1 | |
| `system.cpu.load_average.1m` | gauge | 1 | |
| `system.memory.usage` | gauge | By | `system.memory.state`: `used`, `free` |
| `system.memory.utilization` | gauge | 1 | |
| `system.paging.usage` | gauge | By | `system.paging.state`: `used`, `free` |
| `system.filesystem.usage` | gauge | By | `system.device`, `system.filesystem.mountpoint`, `system.filesystem.state`: `used`, `free` |
| `system.filesystem.utilization` | gauge | 1 | `system.device`, `system.filesystem.mountpoint` |
| `system.disk.io`, `system.disk.operations` | sum | By, {operation} | `system.device`, `disk.io.direction`: `read`, `write` |
| `system.network.io` | sum | By | `network.interface.name`, `network.io.direction`: `receive`, `transmit` |
| `system.uptime` | gauge | s | |
| `container.cpu.usage` | gauge | {cpu} | |
| `container.memory.usage` | gauge | By | |
| `dockwell.container.memory.limit` | gauge | By | sent when the container has a limit |
| `dockwell.service.replicas` | gauge | {replica} | `dockwell.health`: `healthy`, `unhealthy`, `starting`, `stopped` |
| `dockwell.drain.sent` | sum | {record} | `dockwell.source` |
| `dockwell.drain.dropped` | sum | {record} | `dockwell.source`, `dockwell.reason`: `filtered`, `cut`, `REJECTED`, `TOO_OLD`, `AMBIGUOUS`, `GAP_UNKNOWN`, `METRICS_LOST` |

- A gauge is the minute's average, weighted by the time each sample covers, and its highest as a second gauge named `<name>.max`. Datadog takes both as `gauge`, type 3.
- A sum is cumulative and monotonic, with its start time. A counter that goes down, after a reboot or a restart, starts again with a new start time, so a rate is never negative. Datadog takes it as `count`, type 1, of the minute's increase, with `interval` 60.
- Datadog takes points up to an hour old and ten minutes ahead. A minute past either, as one that waited through a long retry, is counted as `TOO_OLD` and not sent.
- Host metrics, the `system.*` series, need a drain for every project, which an install admin approves. A project's drain sends its apps' metrics.
- A server sends at most 16 filesystems on whole disks, 16 disks, 16 physical interfaces and 128 replicas.

Every metric carries `host.name`. An app's metrics carry `service.name`, `service.namespace` (the project) and `deployment.environment.name`, and a replica's carry `service.instance.id`. That ID is opaque: an HMAC under the drain's own key of the service, the server and the replica's number. A deploy keeps it, a move to another server makes a new one, and two drains give the same replica different IDs. A metric never carries a container's ID, name or image, or a revision. Only a drain for every project adds `host.id`, `host.arch` and `os.type`.

The plan states the series a drain adds, from what each server reports now: "About 740 series from 3 servers: 420 for hosts, 320 for apps." For Datadog it adds what they cost: "Datadog bills these as about 740 custom metrics." Datadog counts a series as each name and tag set, `.max` included, as the estimate does.

Each server's drains share 4 MiB. What the log reader needs is set aside first, and the metrics drains on a server share the rest evenly, about 270 KiB beside two log drains. A drain's live series, its buffered minutes and its working memory come out of its share. The plan checks each server's share against the series its inventory needs, and refuses a drain that doesn't fit, saying how many series a drain there has room for. A drain sends metrics for at most 64 services on a server. Turn off container metrics, or choose fewer services. Should a server's inventory grow past the plan, the drain leaves out the series it has no room for and says so. A server keeps up to 15 minutes in memory while the endpoint is down, as its share has room, and counts what it lets go as `METRICS_LOST`. Minutes in memory when the agent stops, and minutes it didn't sample while it was down, are counted once as it starts again. Container metrics need cgroup v2. On a server without it the drain says so and sends host metrics alone. A server whose clock is more than 30 seconds off the control server's says so too, as its times would mislead.

## Plan from the CLI

Use a separate ingest credential and pass it through standard input or a file. The following connection reaches every project. For a narrower connection use `--reach projects --projects PROJECT_ID`.

```sh
dockwell connections create loki-main --kind loki --loki-url https://loki.example.com/loki/api/v1/push --password-file - --reach every
dockwell drains create shop-logs --connection loki-main --send container-logs --project shop --environment staging
dockwell connections create otel --kind otlp --otlp-url https://otel.example.com:4317 --otlp-protocol grpc --otlp-headers @otel-headers.json --reach every
dockwell drains create shop-metrics --connection otel --send container-logs --send container-metrics --project shop --environment staging
dockwell connections create datadog --kind datadog --datadog-site datadoghq.eu --datadog-api-key-file - --reach every
dockwell connections create papertrail --kind syslog --syslog-host logs5.papertrailapp.com --syslog-port 12345 --reach every
dockwell connections create sink --kind https-json --https-json-url https://sink.example.com/in --https-json-header Authorization --https-json-value-file - --https-json-secret-file secret.txt --reach every
dockwell drains list
dockwell drains get shop-logs
dockwell drains check shop-logs
dockwell drains update shop-logs --min-level warn
dockwell drains pause shop-logs
dockwell drains resume shop-logs
dockwell drains delete shop-logs
```

A developer can propose an export in their project. Tokens need write access, project reach and the grant for what the drain sends: the logs grant for logs, the metrics grant for metrics. Either grant lets a token read drains. A protected environment requires an admin or owner to approve with a passkey, including their own plan. An export spanning projects requires an install admin.

## Delivery and recovery

Sending starts at the time the agent receives the grant. The default minimum level is info, which includes lines with no recognized level. Each server sends up to 1 MiB of text per second by default, configurable up to 16 MiB/s. It can send to two drains. Batches close at 1,000 records, 256 KiB or two seconds.

The agent keeps a position on disk for each container. It retries temporary failures from the same position. Authentication failures stop the sender until the key changes or a check with the saved key passes. For a stalled destination, check the endpoint, then raise the pace if needed to catch up. After a restart the last batch can arrive twice. A power loss can replay about a second of batches. Deduplicate by record ID when available.

Delivery from Docker JSON files is at least once while the source retains the records, the position can be saved and the grant is valid. Docker rotation can erase unsent lines. The agent reports a gap when the number lost is unknown. Docker API fallback has no delivery guarantee. Prefer the json-file driver.

Syslog is best effort, as it has no receipt. A plan for it says so, and so does its drain's row.

Every server that sends holds a sealed copy of the ingest key. During a control plane outage it can keep sending for up to seven days. A removed server that is offline may continue until it reconnects or its grant expires. Revoke the key at the provider to stop it immediately.

## Masking

Masking is for apps' logs. A server's own sources aren't masked: the system log and Dockwell's own logs hold what the server prints.

Before cutting lines to 16 KiB the agent replaces known secret values of at least eight bytes with `[masked]`. It matches the producing revision and the one before it, including JSON escapes and URL encoding. It skips a line it cannot reassemble within 64 KiB. If a container has no trusted binding or its values are no longer available, redeploy the service.

A service keeps masking history only while an approved drain covers it. If its secrets rotated before the first approval, the agent may have only the current revision. It holds back that container’s logs. Redeploy the service so the agent can mask both the new values and their predecessors. Older containers with missing history stay blocked.

Short values, partial values, other encodings such as base64, values split across lines and secrets the app generates itself may go through unchanged. Personal data can appear in logs. Keep it out of application output. See the [log threat model](security/logs.md).
