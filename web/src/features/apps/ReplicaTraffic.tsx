// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DomainService,
  HealthState,
  type ServiceInfo,
  type TrafficLinkHold,
  type TrafficPath,
  type TrafficReplica,
} from "@dockwell/api";
import { Button, Icon, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useLiveServerCheck, useRefetchOnFleetChange } from "../domains/fleetLive";
import { LinkHoldAction, LinkHoldReason, LinkHoldState } from "../domains/LinkHold";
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
import { Problem, percent, replicaCanTakeTraffic, replicaStatus, Share } from "../domains/TrafficPath";
import { type ServerState, ServerStateFixButton } from "../servers/serverState";
import { environmentOf, nameOf } from "./app";
import { useAppDomains } from "./domains";

/** How long the app page's batched traffic-path read stays fresh before a manual refresh or re-entry. */
const STALE_MS = 60_000;

/** Why a healthy replica isn't taking traffic on one of its app's fleet domains (M1). */
export type ReplicaDomainReason = "alone" | "blockedByIngress" | "problem" | "link";

/** One fleet domain's traffic state for a replica on the app page (M1, #1106). */
export interface AppReplicaDomain {
  domain: string;
  share: number;
  takes: boolean;
  /** Private network runs, and only this replica's own server reaches it on this domain. */
  alone: boolean;
  /** Why this healthy replica isn't taking traffic on this domain (unset while taking). */
  reason?: ReplicaDomainReason | undefined;
  /** Whether this domain runs with the private network off. */
  meshOff: boolean;
}

/** What one replica's fleet traffic looks like across every fleet domain that reaches this app. */
export interface AppReplicaTraffic {
  serverId: string;
  serverName: string;
  health: HealthState;
  draining: boolean;
  /** Taking traffic on at least one fleet domain from an ingress server that can reach it. */
  taking: boolean;
  /** Private network runs, and only this replica's own server reaches it. */
  alone: boolean;
  /** Healthy and not draining, yet unreachable over the private network with no local ingress. */
  unreachableByMesh: boolean;
  /** Healthy and not draining, reachable over mesh, yet no healthy ingress can forward to it. */
  blockedByIngress: boolean;
  /** At least one fleet domain runs with the private network off. */
  meshOff: boolean;
  domains: AppReplicaDomain[];
  problems: ReplicaProblem[];
  serverWide: ServerWide[];
  /** Fleet ingress holds it as its link to a database on another server fails (ADR 0134). */
  linkHold?: TrafficLinkHold | undefined;
}

export interface AppTrafficView {
  /** Whether the app has at least one fleet domain configured. */
  hasFleetDomains: boolean;
  /** Fleet domains whose traffic path loaded for this app. */
  domains: string[];
  /** Per-server traffic state for this app's replicas. */
  byServer: ReadonlyMap<string, AppReplicaTraffic>;
  /** True when at least one fleet domain runs with the private network off. */
  meshOff: boolean;
  /** True when reading or refreshing the app's fleet traffic paths failed. */
  isError: boolean;
  /** True while a read or retry is in flight. */
  isFetching: boolean;
  /** Re-reads the app's fleet traffic paths. */
  refetch: () => void;
}

export { replicaCanTakeTraffic };

/**
 * Reads every fleet domain that routes to service in one batched RPC, and collects each replica's
 * live traffic state (taking traffic and share, draining, held out and why, fleet address problems)
 * so the app page's Replicas panel shows it beside each server (#1049, E5).
 */
export function useAppReplicaTraffic(service: ServiceInfo, enabled: boolean): AppTrafficView {
  const { domains } = useAppDomains(service);
  const appName = nameOf(service);
  const envId = environmentOf(service);
  const hasFleetDomains = enabled && domains.some((d) => d.fleet && d.routes.some((r) => r.service === appName));
  const read = useQuery(
    DomainService.method.listTrafficPaths,
    { environment: envId, service: appName },
    {
      enabled: hasFleetDomains,
      staleTime: STALE_MS,
      refetchOnWindowFocus: false,
    },
  );
  const problemOf = useReplicaProblem();
  const isLive = useLiveServerCheck();
  const refetch = () => void read.refetch();
  useRefetchOnFleetChange(hasFleetDomains, refetch);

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
        unreachableByMesh: false,
        blockedByIngress: false,
        meshOff: false,
        domains: [],
        problems: [],
        serverWide: [],
      };
      byServer.set(r.serverId, entry);
    }
    entry.draining ||= r.draining;
    entry.linkHold ??= r.linkHold;
    // If any domain reports unhealthy/stopped/starting, keep the non-healthy state visible.
    if (replicaStatus(entry.health) === "healthy" && replicaStatus(r.health) !== "healthy") {
      entry.health = r.health;
    }
    const takesHere = replicaCanTakeTraffic(path, r, isLive);
    const aloneHere = path.mesh && !r.reachable;
    entry.taking ||= takesHere;
    entry.alone ||= aloneHere;
    entry.meshOff ||= !path.mesh;
    let reason: ReplicaDomainReason | undefined;
    if (!takesHere && !r.draining && replicaStatus(r.health) === "healthy") {
      if (r.linkHold?.passedOver) {
        reason = "link";
      } else if (!path.mesh || !r.reachable) {
        reason = "alone";
        entry.unreachableByMesh = true;
      } else if (!r.fleetAddressProblem && !r.agentOutdated) {
        reason = "blockedByIngress";
        entry.blockedByIngress = true;
      } else {
        reason = "problem";
      }
    }
    if (!entry.domains.some((item) => item.domain === path.domain)) {
      entry.domains.push({
        domain: path.domain,
        share: r.share,
        takes: takesHere,
        alone: aloneHere,
        reason,
        meshOff: !path.mesh,
      });
    }
    // Already on this app's page, so omit serviceId to avoid a self-referential "Open app" link.
    const prob = problemOf(r, {});
    if (prob?.words && !entry.problems.some((p) => p.words === prob.words)) entry.problems.push(prob);
    const wide = serverWideOf(r);
    if (wide && !entry.serverWide.some((w) => sameServerWide(w, wide))) entry.serverWide.push(wide);
  };

  for (const path of read.data?.paths ?? []) {
    if (loaded.includes(path.domain)) continue;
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
  }

  for (const entry of byServer.values()) {
    // A replica that is draining or non-healthy on any domain is not taking traffic overall.
    if (entry.draining || replicaStatus(entry.health) !== "healthy") {
      entry.taking = false;
    }
  }

  return {
    hasFleetDomains,
    domains: loaded,
    byServer,
    meshOff,
    isError: hasFleetDomains && read.isError,
    isFetching: read.isFetching,
    refetch,
  };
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

  if (traffic.domains.length === 0) {
    if (!traffic.isError || !traffic.hasFleetDomains) return null;
    return (
      <div className="replicas-traffic-bar">
        <div className="replicas-traffic-error" aria-live="polite">
          <Icon name="alert" size={14} />
          <span>
            <Trans>Could not read fleet traffic.</Trans>
          </span>
          <Button variant="ghost" size="sm" loading={traffic.isFetching} onClick={traffic.refetch}>
            <Trans>Try again</Trans>
          </Button>
        </div>
      </div>
    );
  }

  const total = replicaServerIds.length;
  const taking = replicaServerIds.filter((id) => !awayIds.has(id) && traffic.byServer.get(id)?.taking).length;
  const hasBlockedDomain = replicaServerIds.some(
    (id) => !awayIds.has(id) && traffic.byServer.get(id)?.domains.some((d) => !d.takes),
  );
  const status =
    total === 0
      ? "stopped"
      : taking === 0
        ? "down"
        : taking < total || hasBlockedDomain || traffic.meshOff
          ? "degraded"
          : "healthy";
  const label = total === 0 ? t`No replica taking traffic` : t`${taking} of ${total} taking traffic`;

  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });

  return (
    <div className="replicas-traffic-bar">
      {traffic.isError ? (
        <div className="replicas-traffic-error" aria-live="polite">
          <Icon name="alert" size={14} />
          <span>
            <Trans>Could not refresh fleet traffic. These states may be out of date.</Trans>
          </span>
          <Button variant="ghost" size="sm" loading={traffic.isFetching} onClick={traffic.refetch}>
            <Trans>Try again</Trans>
          </Button>
        </div>
      ) : null}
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
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();

  if (!hasFleetDomains) return null;

  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });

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

  const wideProblems = traffic.serverWide
    .map((wide) => ({
      key: `${wide.reason}:${wide.conflict?.range ?? ""}:${wide.conflict?.name ?? ""}`,
      problem: serverProblemOf(wide, serverId, <code>{serverName}</code>),
    }))
    .filter(
      (entry): entry is { key: string; problem: NonNullable<typeof entry.problem> } => entry.problem !== undefined,
    );

  const hasProblem = wideProblems.length > 0 || traffic.problems.length > 0;
  const hold = traffic.linkHold;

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
    if (hold?.passedOver && replicaStatus(traffic.health) === "healthy") {
      return (
        <span className="replicas-traffic-state">
          <StatusBadge status="degraded" label={t`Held out`} labelIsState />
          <span className="replicas-traffic-note">
            <LinkHoldState hold={hold} />
          </span>
        </span>
      );
    }
    if (traffic.taking) {
      const takingDomains = traffic.domains.filter((d) => d.takes);
      const blockedDomains = traffic.domains.filter((d) => !d.takes);
      const aloneOnTaking = takingDomains.some((d) => d.alone);
      const offerNetworkPlan =
        !hasProblem && mayMesh.allowed && blockedDomains.some((d) => !d.meshOff && d.reason === "alone");
      return (
        <>
          <span className="replicas-traffic-state">
            <span className="replicas-traffic-taking">
              <Trans>Taking traffic</Trans>
            </span>
            {takingDomains.map(({ domain, share }) => (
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
            {aloneOnTaking ? (
              <span className="replicas-traffic-note">
                <Trans>Its own server alone reaches it</Trans>
              </span>
            ) : null}
            {hold ? (
              <span className="replicas-traffic-note">
                <LinkHoldState hold={hold} />
              </span>
            ) : null}
          </span>
          {blockedDomains.map(({ domain, reason }) => (
            <span key={domain} className="replicas-traffic-state">
              <Trans>
                Not taking traffic from{" "}
                <button
                  type="button"
                  className="replicas-traffic-domain"
                  title={t`Open the traffic path of ${domain}`}
                  onClick={() => onOpenTraffic(domain)}
                >
                  {domain}
                </button>
              </Trans>
              {reason === "alone" ? (
                <span className="replicas-traffic-note">
                  <Trans>Its own server alone reaches it</Trans>
                </span>
              ) : reason === "blockedByIngress" ? (
                <span className="replicas-traffic-note">
                  <Trans>No ingress server can reach it</Trans>
                </span>
              ) : null}
            </span>
          ))}
          {offerNetworkPlan ? (
            <Button variant="secondary" size="sm" onClick={planMesh}>
              <Trans>Review network plan</Trans>
            </Button>
          ) : null}
        </>
      );
    }
    if (replicaStatus(traffic.health) === "healthy") {
      return (
        <span className="replicas-traffic-state">
          <Trans>Not taking traffic</Trans>
          {traffic.alone || traffic.unreachableByMesh ? (
            <span className="replicas-traffic-note">
              <Trans>Its own server alone reaches it</Trans>
            </span>
          ) : traffic.blockedByIngress ? (
            <span className="replicas-traffic-note">
              <Trans>No ingress server can reach it</Trans>
            </span>
          ) : null}
          {!traffic.meshOff && !hasProblem && (traffic.alone || traffic.unreachableByMesh) && mayMesh.allowed ? (
            <Button variant="secondary" size="sm" onClick={planMesh}>
              <Trans>Review network plan</Trans>
            </Button>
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

  return (
    <div className="replicas-traffic">
      {stateLine}
      {hold ? (
        <div className="replicas-traffic-problem">
          <Problem>
            <LinkHoldReason hold={hold} server={serverName} />
          </Problem>
          <span className="traffic-actions">
            <LinkHoldAction hold={hold} serverId={serverId} />
          </span>
        </div>
      ) : null}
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
