# Send logs and metrics to Loki or OpenTelemetry

Open an app's **Logs** tab and choose **Add drain**, or go to **Settings → Integrations → Log and metric drains**. Choose what to send: logs, metrics, or both. Metrics are on by default for an OTLP connection. Loki takes logs only. Select a saved connection or create a dedicated one. Use an HTTPS ingest URL and a key that can only send. A drain cannot use a connection shared with an app.

Choose a project and the services to include. Review the service names, servers, destination and rate in the plan. Only those service IDs are included. An empty selection sends nothing. Review a new plan to include new services, change the destination, or authorize a change of placement or protection.

Anyone who reads the app's logs can see where they go. The receiver controls who can read stored copies and how long they are retained.

## Receivers

| Protocol | Endpoint and authentication | What counts as acceptance |
| --- | --- | --- |
| Loki | The full push URL, typically ending in `/loki/api/v1/push`. Supply a tenant if needed. A user and password use Basic authentication. A token alone uses Bearer authentication. | HTTP 204 only. A 200 or 260 may mean ingestion is blocked. Dockwell retries. |
| OTLP over HTTP | The full logs URL, typically ending in `/v1/logs`. Metrics go to the same URL with `/v1/metrics` in place of `/v1/logs`, so a drain that sends metrics needs a URL that ends in `/v1/logs`. Supply the header name and its complete value, including any required prefix. | A successful HTTP response with a valid protobuf receipt. Rejected records in a partial success are counted and the accepted part is not retried. |
| OTLP over gRPC | The collector's address, such as `https://otel.example.com:4317`, over TLS with HTTP/2. A receiver that doesn't offer HTTP/2 in its TLS handshake gets no request, and so neither the key nor the payload. Headers are sent as gRPC metadata. | `OK` in the trailers. Rejected records or data points in a partial success are counted. `UNAVAILABLE`, `DEADLINE_EXCEEDED`, `ABORTED`, `OUT_OF_RANGE`, `DATA_LOSS` and `CANCELLED` are retried, and `RESOURCE_EXHAUSTED` only with `RetryInfo`, for as long as it asks. `UNAUTHENTICATED` and `PERMISSION_DENIED` stop the sender as a refused key does. Any other code refuses the batch. |

The check sends a synthetic `dockwell.check` record from each selected server, and a `dockwell.check` metric point when the drain sends metrics. For Loki it also checks whether the key can list labels. A private destination needs an install admin's approval. Until then the check verifies TLS without sending credentials. Loopback, metadata, the server itself, Docker networks, mesh ranges and control plane addresses are excluded.

OTLP uses protobuf and gzip by default. Resource attributes include `service.name`, `service.namespace` (project), `deployment.environment.name`, `host.name`, `service.instance.id`, `container.id`, `container.name`, `container.image.name` and `dockwell.revision`. Each record has a timestamp, body, severity, `log.iostream` and `log.record.uid`.

Loki receives gzipped JSON with the labels `service_name`, `service_namespace`, `deployment_environment`, `host_name` and `dockwell_source`. The timestamp is in nanoseconds. Level, stream, replica, revision, container ID and record ID are structured metadata. With older Loki versions, level becomes a label and structured metadata is omitted.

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

- A gauge is the minute's average, weighted by the time each sample covers, and its highest as a second gauge named `<name>.max`.
- A sum is cumulative and monotonic, with its start time. A counter that goes down, after a reboot or a restart, starts again with a new start time, so a rate is never negative.
- Host metrics, the `system.*` series, need a drain for every project, which an install admin approves. A project's drain sends its apps' metrics.
- A server sends at most 16 filesystems on whole disks, 16 disks, 16 physical interfaces and 128 replicas.

Every metric carries `host.name`. An app's metrics carry `service.name`, `service.namespace` (the project) and `deployment.environment.name`, and a replica's carry `service.instance.id`. That ID is opaque: an HMAC under the drain's own key of the service, the server and the replica's number. A deploy keeps it, a move to another server makes a new one, and two drains give the same replica different IDs. A metric never carries a container's ID, name or image, or a revision. Only a drain for every project adds `host.id`, `host.arch` and `os.type`.

The plan states the series a drain adds, from what each server reports now: "About 740 series from 3 servers: 420 for hosts, 320 for apps."

Each server's drains share 4 MiB. What the log reader needs is set aside first, and the metrics drains on a server share the rest evenly, about 270 KiB beside two log drains. A drain's live series, its buffered minutes and its working memory come out of its share. The plan checks each server's share against the series its inventory needs, and refuses a drain that doesn't fit, saying how many series a drain there has room for. A drain sends metrics for at most 64 services on a server. Turn off container metrics, or choose fewer services. Should a server's inventory grow past the plan, the drain leaves out the series it has no room for and says so. A server keeps up to 15 minutes in memory while the endpoint is down, as its share has room, and counts what it lets go as `METRICS_LOST`. Minutes in memory when the agent stops, and minutes it didn't sample while it was down, are counted once as it starts again. Container metrics need cgroup v2. On a server without it the drain says so and sends host metrics alone. A server whose clock is more than 30 seconds off the control server's says so too, as its times would mislead.

## Plan from the CLI

Use a separate ingest credential and pass it through standard input or a file. The following connection reaches every project. For a narrower connection use `--reach projects --projects PROJECT_ID`.

```sh
dockwell connections create loki-main --kind loki --loki-url https://loki.example.com/loki/api/v1/push --password-file - --reach every
dockwell drains create shop-logs --connection loki-main --send container-logs --project shop --environment staging
dockwell connections create otel --kind otlp --otlp-url https://otel.example.com:4317 --otlp-protocol grpc --otlp-headers @otel-headers.json --reach every
dockwell drains create shop-metrics --connection otel --send container-logs --send container-metrics --project shop --environment staging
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

Every server that sends holds a sealed copy of the ingest key. During a control plane outage it can keep sending for up to seven days. A removed server that is offline may continue until it reconnects or its grant expires. Revoke the key at the provider to stop it immediately.

## Masking

Before cutting lines to 16 KiB the agent replaces known secret values of at least eight bytes with `[masked]`. It matches the producing revision and the one before it, including JSON escapes and URL encoding. It skips a line it cannot reassemble within 64 KiB. If a container has no trusted binding or its values are no longer available, redeploy the service.

A service keeps masking history only while an approved drain covers it. If its secrets rotated before the first approval, the agent may have only the current revision. It holds back that container’s logs. Redeploy the service so the agent can mask both the new values and their predecessors. Older containers with missing history stay blocked.

Short values, partial values, other encodings such as base64, values split across lines and secrets the app generates itself may go through unchanged. Personal data can appear in logs. Keep it out of application output. See the [log threat model](security/logs.md).
