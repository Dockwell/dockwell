// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { createQueryOptions, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  type Domain,
  DomainService,
  type TrafficAwaited,
  TrafficAwaitedReason,
  type TrafficIngress,
  type TrafficPath,
  TrafficProblem,
} from "@dockwell/api";
import { Button, Panel, type Status, StatusBadge } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQueries } from "@tanstack/react-query";
import type { MouseEvent } from "react";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { ServerStateFixButton } from "../servers/serverState";
import { RefLink } from "../shell/RefLink";
import { useIngressLook } from "./TrafficPath";
import "./FleetServing.css";

/** How often loaded fleet domains' traffic paths refresh while Domains is open. */
const REFRESH_MS = 15_000;

/** How many serving server names a domain row spells out before counting the rest. */
const NAMES_SHOWN = 3;

/**
 * Reads the live TrafficPath for each visible fleet domain on Domains (#1049, E4).
 * Returns a map keyed by domain name; domains whose path hasn't arrived or can't be
 * read are simply omitted so rows stay calm until data arrives.
 */
export function useFleetPaths(domains: readonly Domain[], enabled: boolean): ReadonlyMap<string, TrafficPath> {
  const transport = useTransport();
  const names = enabled ? [...new Set(domains.filter((d) => d.fleet).map((d) => d.name))] : [];
  const reads = useQueries({
    queries: names.map((domain) => ({
      ...createQueryOptions(DomainService.method.getTrafficPath, { domain }, { transport }),
      refetchInterval: REFRESH_MS,
    })),
  });
  const map = new Map<string, TrafficPath>();
  names.forEach((name, i) => {
    const path = reads[i]?.data?.path;
    if (path) map.set(name, path);
  });
  return map;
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
export function FleetServingRow({ path, onTraffic }: { path: TrafficPath; onTraffic: (domain: string) => void }) {
  const { t } = useLingui();
  const entryWords = useEntryWords();
  const lookOf = useIngressLook();
  const mayUpdate = useMayUpgradeAgents();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();

  const planMesh = (event: MouseEvent) => {
    event.stopPropagation();
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });
  };

  const ingress = path.ingress;
  const awaiting = path.awaiting;
  const serving = ingress.filter((i) => i.healthy);
  const remotesClosed = ingress.filter((i) => i.problem === TrafficProblem.REMOTES_CLOSED);
  const notServing = ingress.filter((i) => !i.healthy);
  const meshOff = !path.mesh && ingress.length > 0;
  const entry = entryWords(path);

  const summaryStatus: Status =
    ingress.length === 0 && awaiting.length === 0
      ? "stopped"
      : ingress.length > 0 && serving.length === 0
        ? "down"
        : notServing.length > 0 || remotesClosed.length > 0 || awaiting.length > 0 || meshOff
          ? "degraded"
          : "healthy";

  const summaryLabel =
    ingress.length === 0 && awaiting.length === 0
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
          {remotesClosed.map((i) => (
            <li key={`rc-${i.serverId}`} className="domains-fleet-issue">
              <StatusBadge
                status="degraded"
                label={
                  <code>
                    <RefLink kind="server" id={i.serverId} look="plain">
                      {i.serverName}
                    </RefLink>
                  </code>
                }
              />
              <span className="domains-fleet-reason">
                <Trans>Own replicas only (can't reach other servers)</Trans>
              </span>
            </li>
          ))}
          {awaiting.map((a) => (
            <AwaitedIssue
              key={`await-${a.serverId}`}
              awaited={a}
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
  mayUpdate,
  mayMesh,
  onPlanMesh,
}: {
  awaited: TrafficAwaited;
  mayUpdate: boolean;
  mayMesh: boolean;
  onPlanMesh: (event: MouseEvent) => void;
}) {
  const { t } = useLingui();
  const status: Status =
    awaited.reason === TrafficAwaitedReason.DOWN
      ? "down"
      : awaited.reason === TrafficAwaitedReason.WAITING_AGENT
        ? "stopped"
        : awaited.reason === TrafficAwaitedReason.READY
          ? "deploying"
          : "degraded";
  const reason = (() => {
    switch (awaited.reason) {
      case TrafficAwaitedReason.DOWN:
        return t`Down · added when it's back`;
      case TrafficAwaitedReason.WAITING_AGENT:
        return t`Waiting for its agent · added when it connects`;
      case TrafficAwaitedReason.OLD_AGENT:
        return t`Outdated agent`;
      case TrafficAwaitedReason.NO_FLEET_ADDRESS:
        return t`Can't give replicas fleet addresses`;
      case TrafficAwaitedReason.MESH_OFF:
        return t`Private network is off`;
      case TrafficAwaitedReason.READY:
        return t`Added within a minute`;
      default:
        return t`Not serving yet`;
    }
  })();
  return (
    <li className="domains-fleet-issue">
      <StatusBadge
        status={status}
        label={
          <code>
            <RefLink kind="server" id={awaited.serverId} look="plain">
              {awaited.serverName}
            </RefLink>
          </code>
        }
      />
      <span className="domains-fleet-reason">{reason}</span>
      {awaited.reason === TrafficAwaitedReason.OLD_AGENT && mayUpdate ? (
        <UpgradeAgentLink serverIds={[awaited.serverId]} />
      ) : awaited.reason === TrafficAwaitedReason.MESH_OFF && mayMesh ? (
        <Button variant="secondary" size="sm" onClick={onPlanMesh}>
          <Trans>Set up private network</Trans>
        </Button>
      ) : null}
    </li>
  );
}

/** One server's aggregate standing across every fleet domain on the page, for the side Ingress panel. */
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
 * every ingress server across the fleet domains, whether it's serving, down, waiting
 * or on a local fallback, with its action. Shown only when fleet domains are present.
 */
export function FleetIngressPanel({ paths }: { paths: ReadonlyMap<string, TrafficPath> }) {
  const { t } = useLingui();
  const lookOf = useIngressLook();
  const mayUpdate = useMayUpgradeAgents();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();

  if (paths.size === 0) return null;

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
      if (ing.healthy) row.serving++;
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
      const st: Status =
        awaited.reason === TrafficAwaitedReason.DOWN
          ? "down"
          : awaited.reason === TrafficAwaitedReason.WAITING_AGENT
            ? "stopped"
            : awaited.reason === TrafficAwaitedReason.READY
              ? "deploying"
              : "degraded";
      if (STATUS_SEVERITY[st] < STATUS_SEVERITY[row.status] || row.total === 0) {
        row.status = st;
        if (!row.note) {
          row.note =
            awaited.reason === TrafficAwaitedReason.DOWN
              ? t`Down · added when it's back`
              : awaited.reason === TrafficAwaitedReason.WAITING_AGENT
                ? t`Waiting for its agent`
                : awaited.reason === TrafficAwaitedReason.OLD_AGENT
                  ? t`Outdated agent`
                  : awaited.reason === TrafficAwaitedReason.MESH_OFF
                    ? t`Private network is off`
                    : awaited.reason === TrafficAwaitedReason.READY
                      ? t`Added within a minute`
                      : t`Not serving yet`;
        }
      }
      row.oldAgent ||= awaited.reason === TrafficAwaitedReason.OLD_AGENT;
      row.meshOff ||= awaited.reason === TrafficAwaitedReason.MESH_OFF;
    }
  }

  const rows = [...byServer.values()].sort(
    (a, b) => STATUS_SEVERITY[a.status] - STATUS_SEVERITY[b.status] || a.serverName.localeCompare(b.serverName),
  );
  if (rows.length === 0) return null;

  const healthy = rows.filter((r) => r.status === "healthy").length;
  const panelStatus: Status = healthy === rows.length ? "healthy" : healthy === 0 ? "down" : "degraded";

  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });

  return (
    <Panel
      className="domains-ingress"
      title={t`Ingress`}
      actions={<StatusBadge status={panelStatus} label={t`${healthy} of ${rows.length} serving`} labelIsState />}
    >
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
