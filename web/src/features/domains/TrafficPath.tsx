// SPDX-License-Identifier: AGPL-3.0-only
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DomainService,
  HealthState,
  type TrafficPath as Path,
  TrafficBalancing,
  type TrafficIngress,
  TrafficProblem,
  type TrafficReplica,
} from "@dockwell/api";
import { Button, Callout, CopyButton, Loading, Sheet, type Status, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { FleetEntrySheet, useHetznerOptions } from "../servers/ProvisionServer";
import "./TrafficPath.css";

/** How often the path is read again while it's open: shares and health move. */
const REFRESH_MS = 5_000;

/** A share of requests, as people read it. */
function percent(share: number): string {
  return `${Math.round(share * 100)}%`;
}

function replicaStatus(h: HealthState): Status {
  switch (h) {
    case HealthState.HEALTHY:
    case HealthState.NO_CHECK:
      return "healthy";
    case HealthState.STARTING:
      return "deploying";
    case HealthState.UNHEALTHY:
      return "down";
    case HealthState.NOT_RUNNING:
      return "stopped";
    default:
      return "unknown";
  }
}

/** A bar as wide as a share, which the number beside it says for screen readers. */
function Share({ share }: { share: number }) {
  return (
    <span className="traffic-share" aria-hidden="true">
      <span className="traffic-share-fill" style={{ width: percent(share) }} />
    </span>
  );
}

/**
 * The traffic path of a domain served from every server (ADR 0120): the records
 * clients find it by, each ingress server with its health and share of requests,
 * the routes, and the replicas behind them. It's shown only for a fleet domain, so
 * a single server shows nothing new.
 */
export function TrafficPathSheet({ domain, onClose }: { domain: string; onClose: () => void }) {
  const { t } = useLingui();
  const read = useQuery(DomainService.method.getTrafficPath, { domain }, { refetchInterval: REFRESH_MS });
  const path = read.data?.path;
  const may = useMay()(ChangeService.method.planFleetEntry, { install: true });
  const options = useHetznerOptions();
  const client = createClient(ChangeService, useTransport());
  const changeSheet = useChangeSheet();
  const [choosing, setChoosing] = useState(false);
  const refresh = () => void read.refetch();
  if (choosing)
    return (
      <FleetEntrySheet
        domain={domain}
        ingressIds={path?.ingress.map((server) => server.serverId) ?? []}
        close={() => setChoosing(false)}
        refresh={refresh}
      />
    );
  const entryAction =
    path && may.allowed && options.data?.connected ? (
      path.cloudEntry || path.pendingCloudEntry ? (
        <Button
          size="sm"
          onClick={() =>
            changeSheet.open({
              kind: "plan",
              make: () => client.planFleetEntry({ domain, remove: true }),
              onClose: refresh,
            })
          }
        >
          {path.pendingCloudEntry ? <Trans>Review entry removal</Trans> : <Trans>Remove Hetzner entry</Trans>}
        </Button>
      ) : (
        <Button size="sm" onClick={() => setChoosing(true)}>
          <Trans>Choose Hetzner entry</Trans>
        </Button>
      )
    ) : undefined;
  return (
    <Sheet
      open
      onClose={onClose}
      title={t`Traffic path`}
      subtitle={domain}
      width={920}
      className="traffic-sheet"
      footer={entryAction}
    >
      {path ? (
        <TrafficPathView path={path} />
      ) : read.error ? (
        <Callout
          tone="critical"
          title={t`Can't read the traffic path`}
          actions={
            <Button onClick={() => void read.refetch()} loading={read.isFetching}>
              <Trans>Try again</Trans>
            </Button>
          }
        >
          {sentence(read.error)}
        </Callout>
      ) : (
        <Loading label={t`Reading the traffic path`} />
      )}
    </Sheet>
  );
}

export function TrafficPathView({ path }: { path: Path }) {
  const { t } = useLingui();
  const entry = path.entry;
  const serving = path.ingress.filter((i) => i.healthy).length;
  return (
    <div className="traffic">
      <ol className="traffic-steps">
        <li className="traffic-step" aria-labelledby="traffic-dns">
          <h3 id="traffic-dns" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              1
            </span>
            <Trans>DNS</Trans>
          </h3>
          {path.pendingCloudEntry && (
            <Callout
              tone={path.pendingCloudEntry.cleanupNeeded ? "warning" : "info"}
              title={
                path.pendingCloudEntry.cleanupNeeded
                  ? t`Hetzner entry needs cleanup`
                  : t`Hetzner entry is being removed`
              }
            >
              <Trans>Direct DNS carries traffic while the Hetzner entry is removed.</Trans>
            </Callout>
          )}
          <Entry path={path} />
        </li>
        <li className="traffic-step" aria-labelledby="traffic-ingress">
          <h3 id="traffic-ingress" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              2
            </span>
            <Trans>Ingress</Trans>
          </h3>
          <p className="traffic-step-sub">
            <Trans>
              {serving} of {path.ingress.length} serving
            </Trans>
          </p>
          <ul className="traffic-list">
            {path.ingress.map((i) => (
              <IngressRow key={i.serverId} ingress={i} />
            ))}
          </ul>
        </li>
        <li className="traffic-step" aria-labelledby="traffic-route">
          <h3 id="traffic-route" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              3
            </span>
            <Trans>Route</Trans>
          </h3>
          <ul className="traffic-list">
            {path.routes.map((r) => (
              <li key={r.path || "/"} className="traffic-item">
                <span className="traffic-mono">
                  {path.domain}
                  {r.path || "/"}
                </span>
                <span className="traffic-meta">
                  {r.serviceId ? (
                    <RouterButtonLink
                      to="/apps/$serviceId"
                      params={{ serviceId: r.serviceId }}
                      variant="ghost"
                      size="sm"
                    >
                      {r.service}
                    </RouterButtonLink>
                  ) : (
                    r.service
                  )}{" "}
                  {r.project ? t`in ${r.project} / ${r.environment}` : null}
                </span>
              </li>
            ))}
          </ul>
        </li>
        <li className="traffic-step" aria-labelledby="traffic-replicas">
          <h3 id="traffic-replicas" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              4
            </span>
            <Trans>Replicas</Trans>
          </h3>
          <ul className="traffic-list">
            {path.replicas.map((r) => (
              <ReplicaRow key={`${r.service}@${r.serverId}`} replica={r} mesh={path.mesh} />
            ))}
          </ul>
        </li>
      </ol>
      {!path.mesh ? (
        <Callout tone="info" title={t`Each server sends to its own replicas`}>
          <Trans>The private network is off, so no server reaches another's replicas.</Trans>
        </Callout>
      ) : null}
      <dl className="traffic-facts" aria-label={t`Balancing`}>
        <div>
          <dt>
            <Trans>Method</Trans>
          </dt>
          <dd>
            {path.balancing === TrafficBalancing.STICKY ? (
              <Trans>Back to the replica that served a visitor, else the fewest connections</Trans>
            ) : (
              <Trans>The fewest connections, in the same region first</Trans>
            )}
          </dd>
        </div>
        <div>
          <dt>
            <Trans>Health check</Trans>
          </dt>
          <dd>
            <Trans>Connects every {path.probeSeconds} s</Trans>
          </dd>
        </div>
        <div>
          <dt>
            <Trans>Draining</Trans>
          </dt>
          <dd>
            <Trans>{path.drainSeconds} s before a replica stops</Trans>
          </dd>
        </div>
        {entry && !entry.tunnel && entry.records.length > 0 ? (
          <div>
            <dt>
              <Trans>TTL</Trans>
            </dt>
            <dd>{entry.proxied ? t`Cloudflare's` : t`${entry.ttl} s`}</dd>
          </div>
        ) : null}
      </dl>
    </div>
  );
}

function Entry({ path }: { path: Path }) {
  const { t } = useLingui();
  const entry = path.entry;
  const cloud = path.cloudEntry;
  if (cloud)
    return (
      <>
        <p className="traffic-step-sub">{cloud.floatingIp ? t`Hetzner floating IP` : t`Hetzner load balancer`}</p>
        <p className="traffic-step-sub">
          {cloud.location} · {cloud.pool}
        </p>
        <ul className="traffic-list">
          {[
            ...cloud.addresses,
            ...(cloud.floatingIp ? (entry?.records ?? []).filter((r) => r.type === "AAAA").map((r) => r.address) : []),
          ].map((address) => (
            <li key={address} className="traffic-item traffic-mono">
              {address}
            </li>
          ))}
        </ul>
      </>
    );
  if (!entry) return null;
  if (entry.tunnel) {
    return (
      <p className="traffic-step-sub">
        <Trans>Through a tunnel</Trans>
      </p>
    );
  }
  if (entry.records.length === 0) {
    // Dockwell doesn't keep its records: the addresses to point it at, to copy, or the zone to connect.
    const all = entry.pointAt.join("\n");
    return (
      <>
        <p className="traffic-step-sub">
          <Trans>Point {path.domain} at</Trans>
        </p>
        <ul className="traffic-list">
          {entry.pointAt.map((a) => (
            <li key={a} className="traffic-item traffic-mono">
              {a}
            </li>
          ))}
        </ul>
        <div className="traffic-actions">
          <CopyButton text={all} label={t`Copy addresses`} copiedLabel={t`Addresses copied`} size="sm" />
          <RouterButtonLink to="/settings/integrations" variant="ghost" size="sm">
            <Trans>Connect the zone</Trans>
          </RouterButtonLink>
        </div>
      </>
    );
  }
  return (
    <>
      <p className="traffic-step-sub">
        {entry.proxied ? <Trans>Cloudflare, proxied</Trans> : <Trans>Cloudflare, zone {entry.zone}</Trans>}
      </p>
      <ul className="traffic-list">
        {entry.records.map((r) => (
          <li key={`${r.type} ${r.address}`} className="traffic-item">
            <span className={r.withdrawn ? "traffic-mono traffic-withdrawn" : "traffic-mono"}>
              {r.type} {r.address}
            </span>
            <span className="traffic-meta">
              {r.withdrawn ? t`Out while ${r.serverName || r.address} is unhealthy` : r.serverName}
            </span>
          </li>
        ))}
      </ul>
      {entry.ipv6Unchecked ? (
        <p className="traffic-meta">
          <Trans>AAAA records follow the IPv4 check, as the control server has no IPv6</Trans>
        </p>
      ) : null}
    </>
  );
}

function IngressRow({ ingress }: { ingress: TrafficIngress }) {
  const { t } = useLingui();
  const problemWords = (i: TrafficIngress) => {
    switch (i.problem) {
      case TrafficProblem.OFFLINE:
        return t`Its agent is offline`;
      case TrafficProblem.OLD_AGENT:
        return t`Update its agent to serve the domain`;
      case TrafficProblem.INGRESS:
        return i.message;
      case TrafficProblem.NOT_SERVING:
        return t`It doesn't answer for the domain with its certificate`;
      case TrafficProblem.REMOTES_CLOSED:
        return t`It can't reach replicas on other servers`;
      default:
        return "";
    }
  };
  return (
    <li className={ingress.healthy ? "traffic-item" : "traffic-item is-down"}>
      <StatusBadge
        status={
          ingress.healthy
            ? ingress.problem === TrafficProblem.REMOTES_CLOSED
              ? "degraded"
              : "healthy"
            : ingress.stale
              ? "unknown"
              : "down"
        }
        label={ingress.serverName}
        meta={ingress.region || undefined}
      />
      {ingress.healthy ? (
        <span className="traffic-meta traffic-share-line">
          <Share share={ingress.share} />
          <span>{t`${percent(ingress.share)} of requests`}</span>
        </span>
      ) : null}
      {ingress.problem !== TrafficProblem.UNSPECIFIED ? (
        <span className="traffic-meta">{problemWords(ingress)}</span>
      ) : null}
    </li>
  );
}

function ReplicaRow({ replica, mesh }: { replica: TrafficReplica; mesh: boolean }) {
  const { t } = useLingui();
  return (
    <li className="traffic-item">
      <StatusBadge
        status={replica.draining ? "deploying" : replicaStatus(replica.health)}
        label={replica.serverName}
        meta={replica.region || undefined}
      />
      <span className="traffic-meta traffic-share-line">
        {replica.draining ? (
          <span>{t`Draining`}</span>
        ) : (
          <>
            <Share share={replica.share} />
            <span>{t`${percent(replica.share)} of requests`}</span>
          </>
        )}
        {mesh && !replica.reachable ? <span>{t`Its own server alone reaches it`}</span> : null}
      </span>
      {replica.fleetAddressProblem ? <span className="traffic-meta">{replica.fleetAddressProblem}</span> : null}
    </li>
  );
}
