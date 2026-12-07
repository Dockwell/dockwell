// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { createQueryOptions, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DomainService,
  HealthState,
  type ServiceInfo,
  type TrafficPath,
  type TrafficReplica,
} from "@dockwell/api";
import { Button, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQueries } from "@tanstack/react-query";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import {
  ReplicaActionButton,
  type ReplicaProblem,
  ServerProblemActions,
  type ServerWide,
  sameServerWide,
  serverWideOf,
  useReplicaProblem,
  useServerProblem,
} from "../domains/replicaProblem";
import { Problem, percent, replicaStatus, Share } from "../domains/TrafficPath";
import { type ServerState, ServerStateFixButton } from "../servers/serverState";
import { nameOf } from "./app";
import { useAppDomains } from "./domains";

/** How often fleet domains' traffic paths refresh while the app page is open. */
const REFRESH_MS = 15_000;

/** What one replica's fleet traffic looks like across every fleet domain that reaches this app. */
export interface AppReplicaTraffic {
  serverId: string;
  serverName: string;
  health: HealthState;
  draining: boolean;
  /** Taking traffic on at least one fleet domain. */
  taking: boolean;
  /** Private network runs, and only this replica's own server reaches it. */
  alone: boolean;
  /** At least one fleet domain runs with the private network off. */
  meshOff: boolean;
  domains: { domain: string; share: number }[];
  problems: ReplicaProblem[];
  serverWide: ServerWide[];
}

export interface AppTrafficView {
  /** Fleet domains whose traffic path loaded for this app. */
  domains: string[];
  /** Per-server traffic state for this app's replicas. */
  byServer: ReadonlyMap<string, AppReplicaTraffic>;
  /** True when at least one fleet domain runs with the private network off. */
  meshOff: boolean;
}

/**
 * Reads each fleet domain that routes to service, and collects each replica's live traffic
 * state (taking traffic and share, draining, held out and why, fleet address problems) so
 * the app page's Replicas panel shows it beside each server (#1049, E5).
 */
export function useAppReplicaTraffic(service: ServiceInfo, enabled: boolean): AppTrafficView {
  const transport = useTransport();
  const { domains } = useAppDomains(service);
  const appName = nameOf(service);
  const fleetDomains = enabled ? domains.filter((d) => d.fleet && d.routes.some((r) => r.service === appName)) : [];
  const reads = useQueries({
    queries: fleetDomains.map((d) => ({
      ...createQueryOptions(DomainService.method.getTrafficPath, { domain: d.name }, { transport }),
      refetchInterval: REFRESH_MS,
    })),
  });
  const problemOf = useReplicaProblem();

  const loaded: string[] = [];
  const byServer = new Map<string, AppReplicaTraffic>();
  let meshOff = false;

  const mergeReplica = (path: TrafficPath, r: TrafficReplica) => {
    let entry = byServer.get(r.serverId);
    if (!entry) {
      entry = {
        serverId: r.serverId,
        serverName: r.serverName,
        health: r.health,
        draining: false,
        taking: false,
        alone: false,
        meshOff: false,
        domains: [],
        problems: [],
        serverWide: [],
      };
      byServer.set(r.serverId, entry);
    }
    entry.draining ||= r.draining;
    // If any domain reports unhealthy/stopped/starting, keep the non-healthy state visible.
    if (replicaStatus(entry.health) === "healthy" && replicaStatus(r.health) !== "healthy") {
      entry.health = r.health;
    }
    entry.alone ||= path.mesh && !r.reachable;
    entry.meshOff ||= !path.mesh;
    if (!entry.domains.some((item) => item.domain === path.domain)) {
      entry.domains.push({ domain: path.domain, share: r.share });
    }
    const prob = problemOf(r, { serviceId: service.id });
    if (prob?.words && !entry.problems.some((p) => p.words === prob.words)) entry.problems.push(prob);
    const wide = serverWideOf(r);
    if (wide && !entry.serverWide.some((w) => sameServerWide(w, wide))) entry.serverWide.push(wide);
  };

  fleetDomains.forEach((_d, i) => {
    const path = reads[i]?.data?.path;
    if (!path || loaded.includes(path.domain)) return;
    loaded.push(path.domain);
    if (!path.mesh) meshOff = true;
    const matchedNames = new Set(
      path.routes
        .filter((rt) => (rt.serviceId ? rt.serviceId === service.id : rt.service === appName))
        .map((rt) => rt.service),
    );
    if (matchedNames.size === 0) matchedNames.add(appName);
    for (const r of path.replicas) {
      if (!matchedNames.has(r.service)) continue;
      mergeReplica(path, r);
    }
  });

  for (const entry of byServer.values()) {
    entry.taking = !entry.draining && replicaStatus(entry.health) === "healthy";
  }

  return { domains: loaded, byServer, meshOff };
}

/** Summary bar above the replicas list when the app has fleet domains: how many take traffic, and Traffic path. */
export function ReplicasTrafficBar({
  traffic,
  replicaServerIds,
  awayIds,
  onOpenTraffic,
}: {
  traffic: AppTrafficView;
  replicaServerIds: readonly string[];
  awayIds: ReadonlySet<string>;
  onOpenTraffic: (domain: string) => void;
}) {
  const { t } = useLingui();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();
  if (traffic.domains.length === 0) return null;

  const total = replicaServerIds.length;
  const taking = replicaServerIds.filter((id) => !awayIds.has(id) && traffic.byServer.get(id)?.taking).length;
  const status =
    total === 0 ? "stopped" : taking === 0 ? "down" : taking < total || traffic.meshOff ? "degraded" : "healthy";
  const label = total === 0 ? t`No replica taking traffic` : t`${taking} of ${total} taking traffic`;

  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });

  return (
    <div className="replicas-traffic-bar">
      <div className="replicas-traffic-summary">
        <StatusBadge status={status} label={label} labelIsState />
        <span className="replicas-traffic-domains">
          {traffic.domains.map((domain) => (
            <button
              key={domain}
              type="button"
              className="replicas-traffic-domain"
              title={t`Open the traffic path of ${domain}`}
              onClick={() => onOpenTraffic(domain)}
            >
              {domain}
            </button>
          ))}
        </span>
      </div>
      {traffic.meshOff ? (
        <div className="replicas-traffic-mesh">
          <span className="replicas-traffic-note">
            <Trans>Private network is off, so each server sends only to its own replicas.</Trans>
          </span>
          {mayMesh.allowed ? (
            <Button variant="secondary" size="sm" onClick={planMesh}>
              <Trans>Set up private network</Trans>
            </Button>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

/** One replica's traffic state line inside its row in ReplicasPanel (#1049, E5). */
export function ReplicaTrafficLine({
  serverId,
  serverName,
  away,
  traffic,
  hasFleetDomains,
  onOpenTraffic,
}: {
  serverId: string;
  serverName: string;
  away: ServerState | undefined;
  traffic: AppReplicaTraffic | undefined;
  hasFleetDomains: boolean;
  onOpenTraffic: (domain: string) => void;
}) {
  const { t } = useLingui();
  const serverProblemOf = useServerProblem();

  if (!hasFleetDomains) return null;

  // A server that's down or waiting for its agent takes no traffic, with its shared fix right beside it.
  if (away) {
    return (
      <div className="replicas-traffic">
        <span className="replicas-traffic-state">
          <Trans>Not taking traffic</Trans>
          {away.heard ? ` · ${away.heard}` : null}
        </span>
        {away.fix ? <ServerStateFixButton state={away} size="sm" /> : null}
      </div>
    );
  }

  if (!traffic) {
    return (
      <div className="replicas-traffic">
        <span className="replicas-traffic-state">
          <Trans>Not taking traffic yet</Trans>
        </span>
      </div>
    );
  }

  const stateLine = (() => {
    if (traffic.draining) {
      return (
        <span className="replicas-traffic-state">
          <StatusBadge status="deploying" label={t`Draining`} labelIsState />
          <span className="replicas-traffic-note">
            <Trans>Held out for new requests</Trans>
          </span>
        </span>
      );
    }
    if (traffic.taking) {
      return (
        <span className="replicas-traffic-state">
          <span className="replicas-traffic-taking">
            <Trans>Taking traffic</Trans>
          </span>
          {traffic.domains.map(({ domain, share }) => (
            <span key={domain} className="traffic-meta traffic-share-line">
              <Share share={share} />
              <span>
                <Trans>
                  {percent(share)} of{" "}
                  <button
                    type="button"
                    className="replicas-traffic-domain"
                    title={t`Open the traffic path of ${domain}`}
                    onClick={() => onOpenTraffic(domain)}
                  >
                    {domain}
                  </button>
                </Trans>
              </span>
            </span>
          ))}
          {traffic.alone ? (
            <span className="replicas-traffic-note">
              <Trans>Own server only</Trans>
            </span>
          ) : null}
        </span>
      );
    }
    switch (traffic.health) {
      case HealthState.UNHEALTHY:
        return (
          <span className="replicas-traffic-state">
            <Trans>Held out · failing health check</Trans>
          </span>
        );
      case HealthState.STARTING:
        return (
          <span className="replicas-traffic-state">
            <Trans>Held out · starting</Trans>
          </span>
        );
      case HealthState.NOT_RUNNING:
        return (
          <span className="replicas-traffic-state">
            <Trans>Not taking traffic · not running</Trans>
          </span>
        );
      default:
        return (
          <span className="replicas-traffic-state">
            <Trans>Traffic state unknown</Trans>
          </span>
        );
    }
  })();

  const wideProblems = traffic.serverWide
    .map((wide) => ({
      key: `${wide.reason}:${wide.conflict?.range ?? ""}:${wide.conflict?.name ?? ""}`,
      problem: serverProblemOf(wide, serverId, <code>{serverName}</code>),
    }))
    .filter(
      (entry): entry is { key: string; problem: NonNullable<typeof entry.problem> } => entry.problem !== undefined,
    );

  return (
    <div className="replicas-traffic">
      {stateLine}
      {wideProblems.map(({ key, problem }) => (
        <div key={key} className="replicas-traffic-problem">
          <Problem>{problem.words}</Problem>
          {problem.copy || problem.action ? (
            <span className="traffic-actions">
              <ServerProblemActions problem={problem} />
            </span>
          ) : null}
        </div>
      ))}
      {traffic.problems.map((p) => (
        <div key={p.words} className="replicas-traffic-problem">
          <Problem>{p.words}</Problem>
          {p.action ? (
            <span className="traffic-actions">
              <ReplicaActionButton action={p.action} />
            </span>
          ) : null}
        </div>
      ))}
    </div>
  );
}
