// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DomainService,
  type TrafficAwaited,
  TrafficAwaitedReason,
  type TrafficIngress,
  type TrafficPath,
  TrafficProblem,
} from "@dockwell/api";
import { Button, Icon, Panel, type Status, StatusBadge } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { type MouseEvent, useMemo } from "react";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { ServerStateFixButton } from "../servers/serverState";
import { RefLink } from "../shell/RefLink";
import { useLiveServerCheck, useRefetchOnFleetChange } from "./fleetLive";
import { type AwaitedLook, useAwaitedLook, useIngressLook } from "./TrafficPath";
import "./FleetServing.css";

/** How long a Domains page's batched traffic-path read stays fresh before a manual refresh or re-entry. */
const STALE_MS = 60_000;

/** How many serving server names a domain row spells out before counting the rest. */
const NAMES_SHOWN = 3;

/** Live fleet traffic paths across the install, with error and retry state (#1049, E4). */
export interface FleetPathsState {
  paths: ReadonlyMap<string, TrafficPath>;
  isError: boolean;
  isFetching: boolean;
  refetch: () => void;
}

/**
 * Reads every visible fleet domain's TrafficPath in one batched RPC on mount (#1049, E4):
 * no per-domain fan-out and no background polling while Domains sits open (opening a
 * domain's Traffic path sheet polls that one domain every 15 s when live inspection is needed).
 */
export function useFleetPaths(enabled: boolean): FleetPathsState {
  const read = useQuery(
    DomainService.method.listTrafficPaths,
    {},
    {
      enabled,
      staleTime: STALE_MS,
      refetchOnWindowFocus: false,
    },
  );
  const paths = useMemo(() => {
    const map = new Map<string, TrafficPath>();
    for (const path of read.data?.paths ?? []) {
      map.set(path.domain, path);
    }
    return map;
  }, [read.data]);
  const refetch = () => void read.refetch();
  useRefetchOnFleetChange(enabled, refetch);
  return {
    paths,
    isError: enabled && read.isError,
    isFetching: read.isFetching,
    refetch,
  };
}

/** Inline error or stale notice when fleet traffic paths could not be read or refreshed. */
export function FleetServingError({
  stale,
  isFetching,
  onRetry,
}: {
  stale?: boolean | undefined;
  isFetching?: boolean | undefined;
  onRetry: () => void;
}) {
  return (
    <div className="domains-fleet-error" aria-live="polite">
      <Icon name="alert" size={14} />
      <span>
        {stale ? (
          <Trans>Could not refresh fleet traffic. These states may be out of date.</Trans>
        ) : (
          <Trans>Could not read fleet traffic.</Trans>
        )}
      </span>
      <Button
        variant="ghost"
        size="sm"
        loading={isFetching}
        onClick={(event: MouseEvent) => {
          event.stopPropagation();
          onRetry();
        }}
      >
        <Trans>Try again</Trans>
      </Button>
    </div>
  );
}

/** How traffic enters a fleet domain, in a few words. */
function useEntryWords(): (path: TrafficPath) => string {
  const { t } = useLingui();
  return (path) => {
    if (path.cloudEntry) {
      return path.cloudEntry.floatingIp ? t`Hetzner floating IP` : t`Hetzner load balancer`;
    }
    const entry = path.entry;
    if (!entry) return "";
    if (entry.tunnel) return t`Through a tunnel`;
    if (entry.records.length > 0) {
      const base = entry.proxied ? t`Cloudflare, proxied` : t`Direct DNS`;
      const withdrawn = entry.records.filter((r) => r.withdrawn).length;
      if (withdrawn > 0) {
        const out = plural(withdrawn, { one: "# record out", other: "# records out" });
        return `${base} · ${out}`;
      }
      return base;
    }
    if (entry.pointAt.length > 0) return t`Manual DNS`;
    return "";
  };
}

/**
 * How one fleet domain is served, shown directly on its Domains row (#1049, E4):
 * which ingress servers are taking traffic, how traffic enters, any down, waiting,
 * awaited or local-fallback servers with their buttons, and a direct Traffic path trigger.
 */
export function FleetServingRow({
  path,
  environmentId,
  onTraffic,
}: {
  path: TrafficPath;
  environmentId?: string | undefined;
  onTraffic: (domain: string) => void;
}) {
  const { t } = useLingui();
  const entryWords = useEntryWords();
  const lookOf = useIngressLook();
  const awaitedLookOf = useAwaitedLook();
  const isLive = useLiveServerCheck();
  const mayUpdate = useMayUpgradeAgents();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const envScope = environmentId || path.environmentId;
  const mayFleet = useMay()(DomainService.method.planFleetDomain, envScope ? { environment: envScope } : undefined);
  const sheet = useChangeSheet();
  const transport = useTransport();

  const planMesh = (event: MouseEvent) => {
    event.stopPropagation();
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });
  };
  const planFleet = (event: MouseEvent) => {
    event.stopPropagation();
    sheet.open({
      kind: "plan",
      make: () => createClient(DomainService, transport).planFleetDomain({ domain: path.domain, fleet: true }),
    });
  };

  const ingress = path.ingress;
  const awaiting = path.awaiting;
  const serving = ingress.filter((i) => i.healthy && isLive(i.serverId));
  const remotesClosed = ingress.filter((i) => i.problem === TrafficProblem.REMOTES_CLOSED && isLive(i.serverId));
  const notServing = ingress.filter((i) => !i.healthy || !isLive(i.serverId));
  const meshOff = !path.mesh && ingress.length > 0;
  const entry = entryWords(path);
  const noIngress = ingress.length === 0 && awaiting.length === 0;

  const summaryStatus: Status = noIngress
    ? "stopped"
    : ingress.length > 0 && serving.length === 0
      ? "down"
      : notServing.length > 0 || remotesClosed.length > 0 || awaiting.length > 0 || meshOff
        ? "degraded"
        : "healthy";

  const summaryLabel = noIngress
    ? t`No ingress server`
    : ingress.length === 0
      ? plural(awaiting.length, { one: "# server waiting", other: "# servers waiting" })
      : t`${serving.length} of ${ingress.length} serving`;

  const shownServing = serving.slice(0, NAMES_SHOWN);
  const extraServing = serving.length - shownServing.length;
  const hasIssues = notServing.length > 0 || remotesClosed.length > 0 || awaiting.length > 0 || meshOff;

  return (
    <div className="domains-fleet">
      <div className="domains-fleet-line">
        <StatusBadge status={summaryStatus} label={summaryLabel} labelIsState />
        {noIngress && mayFleet.allowed ? (
          <Button variant="secondary" size="sm" onClick={planFleet}>
            <Trans>Serve from every server</Trans>
          </Button>
        ) : null}
        {shownServing.length > 0 ? (
          <span className="domains-fleet-servers">
            {shownServing.map((s, i) => (
              <span key={s.serverId}>
                {i > 0 ? ", " : null}
                <code>
                  <RefLink kind="server" id={s.serverId} look="plain">
                    {s.serverName}
                  </RefLink>
                </code>
              </span>
            ))}
            {extraServing > 0 ? ` ${t`+${extraServing} more`}` : null}
          </span>
        ) : null}
        {entry ? <span className="domains-fleet-entry">{entry}</span> : null}
        <button
          type="button"
          className="domains-fleet-link"
          onClick={(event) => {
            event.stopPropagation();
            onTraffic(path.domain);
          }}
        >
          <Trans>Traffic path</Trans>
        </button>
      </div>
      {hasIssues ? (
        <ul className="domains-fleet-issues" aria-label={t`Servers that need attention for ${path.domain}`}>
          {notServing.map((i) => (
            <IngressIssue key={i.serverId} ingress={i} look={lookOf(i)} mayUpdate={mayUpdate} />
          ))}
          {remotesClosed.map((i) => {
            const look = lookOf(i);
            return (
              <li key={`rc-${i.serverId}`} className="domains-fleet-issue">
                <StatusBadge
                  status={look.status}
                  label={
                    <code>
                      <RefLink kind="server" id={i.serverId} look="plain">
                        {i.serverName}
                      </RefLink>
                    </code>
                  }
                />
                {look.reason ? <span className="domains-fleet-reason">{look.reason}</span> : null}
              </li>
            );
          })}
          {awaiting.map((a) => (
            <AwaitedIssue
              key={`await-${a.serverId}`}
              awaited={a}
              look={awaitedLookOf(a, path.domain)}
              mayUpdate={mayUpdate}
              mayMesh={mayMesh.allowed}
              onPlanMesh={planMesh}
            />
          ))}
          {meshOff && !awaiting.some((a) => a.reason === TrafficAwaitedReason.MESH_OFF) ? (
            <li className="domains-fleet-issue">
              <StatusBadge status="degraded" label={t`Private network off`} labelIsState />
              <span className="domains-fleet-reason">
                <Trans>Each server serves its own replicas</Trans>
              </span>
              {mayMesh.allowed ? (
                <Button variant="secondary" size="sm" onClick={planMesh}>
                  <Trans>Set up private network</Trans>
                </Button>
              ) : null}
            </li>
          ) : null}
        </ul>
      ) : null}
    </div>
  );
}

function IngressIssue({
  ingress,
  look,
  mayUpdate,
}: {
  ingress: TrafficIngress;
  look: ReturnType<ReturnType<typeof useIngressLook>>;
  mayUpdate: boolean;
}) {
  return (
    <li className="domains-fleet-issue">
      <StatusBadge
        status={look.status}
        label={
          <code>
            <RefLink kind="server" id={ingress.serverId} look="plain">
              {ingress.serverName}
            </RefLink>
          </code>
        }
      />
      {look.reason ? <span className="domains-fleet-reason">{look.reason}</span> : null}
      {look.oldAgent && mayUpdate ? (
        <UpgradeAgentLink serverIds={[ingress.serverId]} />
      ) : look.fix ? (
        <ServerStateFixButton state={look} size="sm" />
      ) : null}
    </li>
  );
}

function AwaitedIssue({
  awaited,
  look,
  mayUpdate,
  mayMesh,
  onPlanMesh,
}: {
  awaited: TrafficAwaited;
  look: AwaitedLook;
  mayUpdate: boolean;
  mayMesh: boolean;
  onPlanMesh: (event: MouseEvent) => void;
}) {
  return (
    <li className="domains-fleet-issue">
      <StatusBadge
        status={look.status}
        label={
          <code>
            <RefLink kind="server" id={awaited.serverId} look="plain">
              {awaited.serverName}
            </RefLink>
          </code>
        }
      />
      <span className="domains-fleet-reason">{look.reason}</span>
      {look.oldAgent && mayUpdate ? (
        <UpgradeAgentLink serverIds={[awaited.serverId]} />
      ) : look.meshOff && mayMesh ? (
        <Button variant="secondary" size="sm" onClick={onPlanMesh}>
          <Trans>Set up private network</Trans>
        </Button>
      ) : look.fix ? (
        <ServerStateFixButton state={look} size="sm" />
      ) : null}
    </li>
  );
}

/** One server's aggregate standing across every fleet domain in the install, for the side Ingress panel. */
interface IngressSummary {
  serverId: string;
  serverName: string;
  serving: number;
  total: number;
  status: Status;
  note: string;
  oldAgent: boolean;
  meshOff: boolean;
  fix?: ReturnType<ReturnType<typeof useIngressLook>>["fix"];
}

const STATUS_SEVERITY: Record<Status, number> = {
  down: 0,
  degraded: 1,
  stopped: 2,
  deploying: 3,
  unknown: 4,
  running: 5,
  healthy: 6,
};

/**
 * The fleet Ingress panel beside the Domains list (as Domains-Fleet.dc.html has it):
 * every ingress server across all fleet domains in the install, whether it's serving,
 * down, waiting or on a local fallback, with its action. Shown only when fleet domains are present.
 */
export function FleetIngressPanel({
  fleetPaths,
  hasFleetDomains = true,
}: {
  fleetPaths: FleetPathsState;
  hasFleetDomains?: boolean | undefined;
}) {
  const { t } = useLingui();
  const lookOf = useIngressLook();
  const awaitedLookOf = useAwaitedLook();
  const isLive = useLiveServerCheck();
  const mayUpdate = useMayUpgradeAgents();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();

  const { paths, isError, isFetching, refetch } = fleetPaths;
  if (!hasFleetDomains && paths.size === 0) return null;
  if (paths.size === 0 && !isError) return null;

  if (paths.size === 0 && isError) {
    return (
      <Panel className="domains-ingress" title={t`Ingress`}>
        <FleetServingError isFetching={isFetching} onRetry={refetch} />
      </Panel>
    );
  }

  const byServer = new Map<string, IngressSummary>();
  const ensure = (id: string, name: string): IngressSummary => {
    let row = byServer.get(id);
    if (!row) {
      row = {
        serverId: id,
        serverName: name,
        serving: 0,
        total: 0,
        status: "healthy",
        note: "",
        oldAgent: false,
        meshOff: false,
      };
      byServer.set(id, row);
    }
    return row;
  };

  for (const path of paths.values()) {
    for (const ing of path.ingress) {
      const row = ensure(ing.serverId, ing.serverName);
      row.total++;
      if (ing.healthy && isLive(ing.serverId)) row.serving++;
      const look = lookOf(ing);
      if (STATUS_SEVERITY[look.status] < STATUS_SEVERITY[row.status]) {
        row.status = look.status;
        row.note = look.reason;
      } else if (!row.note && look.reason) {
        row.note = look.reason;
      }
      row.oldAgent ||= look.oldAgent;
      if (look.fix && !row.fix) row.fix = look.fix;
    }
    for (const awaited of path.awaiting) {
      const row = ensure(awaited.serverId, awaited.serverName);
      const look = awaitedLookOf(awaited);
      if (STATUS_SEVERITY[look.status] < STATUS_SEVERITY[row.status] || row.total === 0) {
        row.status = look.status;
        if (!row.note) row.note = look.reason;
      }
      row.oldAgent ||= look.oldAgent;
      row.meshOff ||= look.meshOff;
      if (look.fix && !row.fix) row.fix = look.fix;
    }
  }

  const rows = [...byServer.values()].sort(
    (a, b) => STATUS_SEVERITY[a.status] - STATUS_SEVERITY[b.status] || a.serverName.localeCompare(b.serverName),
  );
  if (rows.length === 0) return null;

  // A server counts as serving whenever it serves at least one fleet domain (including on REMOTES_CLOSED),
  // while the panel status stays degraded if any row has a problem (#1049).
  const serving = rows.filter((r) => r.serving > 0).length;
  const problems = rows.filter((r) => r.status !== "healthy").length;
  const panelStatus: Status = problems === 0 ? "healthy" : serving === 0 ? "down" : "degraded";

  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });

  return (
    <Panel
      className="domains-ingress"
      title={t`Ingress`}
      actions={
        <span className="domains-ingress-summary">
          <StatusBadge status={panelStatus} label={t`${serving} of ${rows.length} serving`} labelIsState />
          {problems > 0 && serving > 0 ? (
            <span className="domains-ingress-problems">
              {plural(problems, { one: "# with a problem", other: "# with problems" })}
            </span>
          ) : null}
        </span>
      }
    >
      {isError ? <FleetServingError stale isFetching={isFetching} onRetry={refetch} /> : null}
      <ul className="domains-ingress-list">
        {rows.map((r) => (
          <li key={r.serverId} className="domains-ingress-row">
            <div className="domains-ingress-head">
              <StatusBadge
                status={r.status}
                label={
                  <code className="domains-ingress-name">
                    <RefLink kind="server" id={r.serverId} look="plain">
                      {r.serverName}
                    </RefLink>
                  </code>
                }
              />
              {r.total > 0 ? (
                <span className="domains-ingress-count">
                  {t({ message: `${r.serving} of ${r.total}`, context: "fleet domains served" })}
                </span>
              ) : null}
            </div>
            {r.note ? <span className="domains-ingress-note">{r.note}</span> : null}
            {r.oldAgent && mayUpdate ? (
              <div className="domains-ingress-act">
                <UpgradeAgentLink serverIds={[r.serverId]} />
              </div>
            ) : r.meshOff && mayMesh.allowed ? (
              <div className="domains-ingress-act">
                <Button variant="secondary" size="sm" onClick={planMesh}>
                  <Trans>Set up private network</Trans>
                </Button>
              </div>
            ) : r.fix ? (
              <div className="domains-ingress-act">
                <ServerStateFixButton state={r} size="sm" />
              </div>
            ) : null}
          </li>
        ))}
      </ul>
    </Panel>
  );
}
