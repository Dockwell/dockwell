# Send container logs to Loki or OpenTelemetry

Open an app's **Logs** tab and choose **Add drain**, or go to **Settings → Integrations → Log and metric drains**. Select a saved connection or create a dedicated one. Use an HTTPS ingest URL and a key that can only send. A drain cannot use a connection shared with an app.

Choose a project and the services to include. Review the service names, servers, destination and rate in the plan. Only those service IDs are included. An empty selection sends nothing. Review a new plan to include new services, change the destination, or authorize a change of placement or protection.

Anyone who reads the app's logs can see where they go. The receiver controls who can read stored copies and how long they are retained.

## Receivers

| Protocol | Endpoint and authentication | What counts as acceptance |
| --- | --- | --- |
| Loki | The full push URL, typically ending in `/loki/api/v1/push`. Supply a tenant if needed. A user and password use Basic authentication. A token alone uses Bearer authentication. | HTTP 204 only. A 200 or 260 may mean ingestion is blocked. Dockwell retries. |
| OTLP over HTTP | The full logs URL, typically ending in `/v1/logs`. Supply the header name and its complete value, including any required prefix. | A successful HTTP response with a valid protobuf receipt. Rejected records in a partial success are counted and the accepted part is not retried. |

The check sends a synthetic `dockwell.check` record from each selected server. For Loki it also checks whether the key can list labels. A private destination needs an install admin's approval. Until then the check verifies TLS without sending credentials. Loopback, metadata, the server itself, Docker networks, mesh ranges and control plane addresses are excluded.

OTLP uses protobuf and gzip by default. Resource attributes include `service.name`, `service.namespace` (project), `deployment.environment.name`, `host.name`, `service.instance.id`, `container.id`, `container.name`, `container.image.name` and `dockwell.revision`. Each record has a timestamp, body, severity, `log.iostream` and `log.record.uid`.

Loki receives gzipped JSON with the labels `service_name`, `service_namespace`, `deployment_environment`, `host_name` and `dockwell_source`. The timestamp is in nanoseconds. Level, stream, replica, revision, container ID and record ID are structured metadata. With older Loki versions, level becomes a label and structured metadata is omitted. This release sends container logs only.

## Plan from the CLI

Use a separate ingest credential and pass it through standard input or a file. The following connection reaches every project. For a narrower connection use `--reach projects --projects PROJECT_ID`.

```sh
dockwell connections create loki-main --kind loki --loki-url https://loki.example.com/loki/api/v1/push --password-file - --reach every
dockwell drains create shop-logs --connection loki-main --send container-logs --project shop --environment staging
dockwell drains list
dockwell drains get shop-logs
dockwell drains check shop-logs
dockwell drains update shop-logs --min-level warn
dockwell drains pause shop-logs
dockwell drains resume shop-logs
dockwell drains delete shop-logs
```

A developer can propose an export in their project. Tokens need write access, project reach and the logs grant. A protected environment requires an admin or owner to approve with a passkey, including their own plan. An export spanning projects requires an install admin.

## Delivery and recovery

Sending starts at the time the agent receives the grant. The default minimum level is info, which includes lines with no recognized level. Each server sends up to 1 MiB of text per second by default, configurable up to 16 MiB/s. It can send to two drains. Batches close at 1,000 records, 256 KiB or two seconds.

The agent keeps a position on disk for each container. It retries temporary failures from the same position. Authentication failures stop the sender until the key changes or a check with the saved key passes. For a stalled destination, check the endpoint, then raise the pace if needed to catch up. After a restart the last batch can arrive twice. A power loss can replay about a second of batches. Deduplicate by record ID when available.

Delivery from Docker JSON files is at least once while the source retains the records, the position can be saved and the grant is valid. Docker rotation can erase unsent lines. The agent reports a gap when the number lost is unknown. Docker API fallback has no delivery guarantee. Prefer the json-file driver.

Every server that sends holds a sealed copy of the ingest key. During a control plane outage it can keep sending for up to seven days. A removed server that is offline may continue until it reconnects or its grant expires. Revoke the key at the provider to stop it immediately.

## Masking

Before cutting lines to 16 KiB the agent replaces known secret values of at least eight bytes with `[masked]`. It matches the producing revision and the one before it, including JSON escapes and URL encoding. It skips a line it cannot reassemble within 64 KiB. If a container has no trusted binding or its values are no longer available, redeploy the service.

A service keeps masking history only while an approved drain covers it. If its secrets rotated before the first approval, the agent may have only the current revision. It holds back that container’s logs. Redeploy the service so the agent can mask both the new values and their predecessors. Older containers with missing history stay blocked.

Short values, partial values, other encodings such as base64, values split across lines and secrets the app generates itself may go through unchanged. Personal data can appear in logs. Keep it out of application output. See the [log threat model](security/logs.md).
