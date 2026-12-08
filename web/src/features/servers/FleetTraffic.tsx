// SPDX-License-Identifier: AGPL-3.0-only

import { createQueryOptions, useTransport } from "@connectrpc/connect-query";
import {
  type Domain,
  DomainService,
  HealthState,
  type Server,
  type ServiceInfo,
  type TrafficIngress,
  type TrafficPath,
  type TrafficReplica,
} from "@dockwell/api";
import { Button, cx, LoadingStatus, Panel, Skeleton, type Status, StatusBadge } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQueries } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";

import { environmentOf } from "../apps/app";
import { useAllDomains } from "../apps/domains";
import { useServices } from "../apps/useServices";
import { useLiveServerCheck } from "../domains/fleetLive";
import {
  type ReplicaAction,
  ReplicaActionButton,
  type ReplicaProblem,
  ServerProblemActions,
  type ServerWide,
  sameServerWide,
  serverWideOf,
  useReplicaProblem,
  useServerProblem,
} from "../domains/replicaProblem";
import {
  Problem,
  percent,
  replicaCanTakeTraffic,
  replicaStatus,
  Share,
  TrafficPathSheet,
  useIngressLook,
} from "../domains/TrafficPath";
import { type ServerState, useServerState } from "./serverState";
import "./FleetTraffic.css";

/** How often each fleet domain's path is read again while the page is open: shares and health move. */
const REFRESH_MS = 15_000;

/** Reads a path again, and whether that's under way. */
interface Retry {
  run: () => void;
  busy: boolean;
}

/**
 * One fleet domain this server is ingress for: how it stands here, with what to read
 * again where that's what it said last; that its path can't be read; or that it's
 * still being read.
 */
type IngressHere =
  | { kind: "read"; domain: string; ingress: TrafficIngress; stale?: Retry }
  | { kind: "unread"; domain: string; retry: Retry }
  | { kind: "pending"; domain: string };

/** One fleet domain's state for a replica on this server (P1, #1106). */
interface ReplicaDomainHere {
  domain: string;
  share: number;
  takes: boolean;
  /** Only this server reaches it on this domain, though the private network runs. */
  alone: boolean;
  /** Healthy and reachable over mesh, yet no live ingress can forward to it on this domain. */
  blockedByIngress: boolean;
}

/** One app with replicas here that fleet domains send traffic to, each domain with this replica's share of it. */
interface ReplicaHere {
  key: string;
  service: string;
  serviceId: string;
  /** "project / environment", where another app here has the same name. */
  where: string;
  health: HealthState;
  draining: boolean;
  /** Taking traffic on at least one fleet domain from a live ingress server that can reach it. */
  taking: boolean;
  /** Only this server reaches it, though the private network runs. */
  alone: boolean;
  /** Healthy and not draining, yet no live ingress can forward to it. */
  blockedByIngress: boolean;
  /** Each problem once, however many domains say it. */
  problems: ReplicaProblem[];
  /** It has a fleet address problem, its own or this server's. */
  attention: boolean;
  domains: ReplicaDomainHere[];
}

/**
 * Whether a fleet domain can involve a server: its routes run there, which makes it
 * ingress, or an app its routes reach is deployed there, which puts a replica behind
 * it. A replica the control plane finds only by its containers' addresses, outside its
 * app's placement, as while it's drained off, is missed until its path is read for
 * another reason; that's brief, and reading every fleet domain on every server's page
 * isn't worth it.
 */
function involves(d: Domain, serverId: string, services: readonly ServiceInfo[]): boolean {
  if (d.servers.some((s) => s.serverId === serverId)) return true;
  return d.routes.some((route) =>
    services.some(
      (s) =>
        environmentOf(s) === d.environmentId &&
        s.resource?.name === route.service &&
        s.deployments.some((dep) => dep.serverId === serverId),
    ),
  );
}

/**
 * The fleet domains a server is ingress for and the replicas on it they send traffic
 * to, from each fleet domain's traffic path (ADR 0120): what Traffic path says of this
 * server, gathered on its page. With nothing of it in the fleet, there's no card, and
 * no path is read.
 */
export function FleetTraffic({ server }: { server: Server }) {
  const { t } = useLingui();
  const transport = useTransport();
  const all = useAllDomains();
  const services = useServices().data ?? [];
  const domains: Domain[] =
    (all.data ?? all.last)?.domains.filter((d) => d.fleet && involves(d, server.id, services)) ?? [];
  const reads = useQueries({
    queries: domains.map((d) => ({
      ...createQueryOptions(DomainService.method.getTrafficPath, { domain: d.name }, { transport }),
      refetchInterval: REFRESH_MS,
    })),
  });
  const problemOf = useReplicaProblem();
  const serverProblemOf = useServerProblem();
  const isLive = useLiveServerCheck();
  const serverState = useServerState()(server);
  const away = serverState.kind !== "live" ? serverState : undefined;
  const serverIsLive = (id: string) => (id === server.id ? !away && isLive(id) : isLive(id));
  // What this server's agent says as it connects, which holds for every replica here: said once.
  const serverWide: ServerWide[] = [];
  const [open, setOpen] = useState<string>();

  const ingress: IngressHere[] = [];
  const replicas: ReplicaHere[] = [];
  // Domains with replicas here and no ingress, whose paths can't be read now: counted, as their replicas are unknown.
  const otherUnread: Retry[] = [];
  domains.forEach((d, i) => {
    const read = reads[i];
    const listed = d.servers.some((s) => s.serverId === server.id);
    const retry: Retry = { run: () => void read?.refetch(), busy: read?.isFetching ?? false };
    const path = read?.data?.path;
    if (!path) {
      if (read?.isError) {
        if (listed) ingress.push({ kind: "unread", domain: d.name, retry });
        else otherUnread.push(retry);
      } else if (listed) ingress.push({ kind: "pending", domain: d.name });
      return;
    }
    // A read that worked once and fails now leaves what it said last, which says so.
    const stale = read?.isError ? retry : undefined;
    const here = path.ingress.find((x) => x.serverId === server.id);
    if (here) ingress.push({ kind: "read", domain: d.name, ingress: here, stale });
    else if (stale) otherUnread.push(stale);
    for (const r of path.replicas) {
      if (r.serverId !== server.id) continue;
      const serviceId = path.routes.find((x) => x.service === r.service)?.serviceId;
      addReplica(replicas, path, r, problemOf(r, { serviceId: serviceId || undefined }), serverIsLive);
      const wide = serverWideOf(r);
      if (wide && !serverWide.some((w) => sameServerWide(w, wide))) serverWide.push(wide);
    }
  });
  for (const row of replicas) {
    if (row.draining || replicaStatus(row.health) !== "healthy") row.taking = false;
  }
  nameClashes(replicas);

  if (ingress.length === 0 && replicas.length === 0 && otherUnread.length === 0) return null;
  // A domain this server is ingress for is still being read: its row holds its place, and nothing is counted yet.
  const pending = ingress.some((i) => i.kind === "pending");
  const read = ingress.flatMap((i) => (i.kind === "read" ? [i] : []));
  const serving = away ? 0 : read.filter((i) => i.ingress.healthy).length;
  const taking = away ? 0 : replicas.filter((r) => r.taking).length;
  const total = replicas.length;
  const attention = away ? 0 : replicas.filter((r) => r.attention).length;
  const openPath = (domain: string) => setOpen(domain);
  const retryOthers = () => {
    for (const r of otherUnread) r.run();
  };

  return (
    <Panel title={t`Fleet traffic`} className="fleet-traffic" flush>
      {pending ? <LoadingStatus label={t`Reading the fleet's traffic`} /> : null}
      {!away
        ? serverWide.map((wide) => {
            const problem = serverProblemOf(wide, server.id);
            return problem ? (
              <div
                key={`${wide.reason}:${wide.conflict?.range ?? ""}:${wide.conflict?.name ?? ""}`}
                className="fleet-traffic-server"
              >
                <Problem>{problem.words}</Problem>
                {/* Upgrade agent is the page's, in its header and the Agent card (#1049's review, L1). */}
                {problem.copy || (problem.action && problem.action.kind !== "agent") ? (
                  <span className="traffic-actions">
                    <ServerProblemActions
                      problem={{ ...problem, action: problem.action?.kind === "agent" ? undefined : problem.action }}
                    />
                  </span>
                ) : null}
              </div>
            ) : null;
          })
        : null}
      {ingress.length > 0 || replicas.length > 0 ? (
        <div className="fleet-traffic-parts">
          {ingress.length > 0 ? (
            <section className="fleet-traffic-part" aria-labelledby="fleet-traffic-ingress">
              <div className="fleet-traffic-head">
                <h3 id="fleet-traffic-ingress" className="fleet-traffic-title">
                  <Trans>Ingress</Trans>
                </h3>
                {/* Of the domains read, and only once each has been, so it never counts what isn't known. */}
                {!pending && read.length > 0 ? (
                  <span className="fleet-traffic-sub">
                    {/* Domains, which some languages count with another word than Traffic path's servers. */}
                    {t({ message: `${serving} of ${read.length} serving`, context: "fleet domains" })}
                  </span>
                ) : null}
              </div>
              <ul className="fleet-traffic-rows" aria-busy={pending || undefined}>
                {ingress.map((i) => (
                  <IngressRow key={i.domain} row={i} onOpen={openPath} />
                ))}
              </ul>
            </section>
          ) : null}
          {replicas.length > 0 ? (
            <section className="fleet-traffic-part" aria-labelledby="fleet-traffic-replicas">
              <div className="fleet-traffic-head">
                <h3 id="fleet-traffic-replicas" className="fleet-traffic-title">
                  <Trans>Replicas</Trans>
                </h3>
                <span className="fleet-traffic-sub">
                  {[
                    t`${taking} of ${total} taking traffic`,
                    attention > 0 ? plural(attention, { one: "# needs attention", other: "# need attention" }) : "",
                  ]
                    .filter(Boolean)
                    .join(" · ")}
                </span>
              </div>
              <ul className="fleet-traffic-rows">
                {replicas.map((r) => (
                  <ReplicaRow key={r.key} replica={r} away={away} onOpen={openPath} />
                ))}
              </ul>
            </section>
          ) : null}
        </div>
      ) : null}
      {otherUnread.length > 0 ? (
        <div className="fleet-traffic-foot">
          <span className="traffic-reason">
            {plural(otherUnread.length, {
              one: "Can't read the traffic path of # more fleet domain with replicas here",
              other: "Can't read the traffic paths of # more fleet domains with replicas here",
            })}
          </span>
          <TryAgain retry={{ run: retryOthers, busy: otherUnread.some((r) => r.busy) }} />
        </div>
      ) : null}
      {open ? <TrafficPathSheet domain={open} onClose={() => setOpen(undefined)} /> : null}
    </Panel>
  );
}

/** A replica here, once per app however many fleet domains reach it. */
function addReplica(
  into: ReplicaHere[],
  path: TrafficPath,
  r: TrafficReplica,
  problem: ReplicaProblem | undefined,
  isLive: (serverId: string) => boolean,
) {
  const route = path.routes.find((x) => x.service === r.service);
  const key = route?.serviceId || `${route?.project ?? ""}/${route?.environment ?? ""}/${r.service}`;
  let row = into.find((x) => x.key === key);
  if (!row) {
    row = {
      key,
      service: r.service,
      serviceId: route?.serviceId ?? "",
      where: route?.project ? `${route.project} / ${route.environment}` : "",
      health: r.health,
      draining: false,
      taking: false,
      alone: false,
      blockedByIngress: false,
      problems: [],
      attention: false,
      domains: [],
    };
    into.push(row);
  }
  row.draining ||= r.draining;
  if (replicaStatus(row.health) === "healthy" && replicaStatus(r.health) !== "healthy") {
    row.health = r.health;
  }
  const takesHere = replicaCanTakeTraffic(path, r, isLive);
  const aloneHere = path.mesh && !r.reachable;
  const blockedByIngressHere =
    !takesHere &&
    !r.draining &&
    replicaStatus(r.health) === "healthy" &&
    path.mesh &&
    r.reachable &&
    !r.fleetAddressProblem &&
    !r.agentOutdated;
  row.taking ||= takesHere;
  row.alone ||= aloneHere;
  row.blockedByIngress ||= blockedByIngressHere;
  if (problem?.words && !row.problems.some((p) => p.words === problem.words)) row.problems.push(problem);
  row.attention ||= r.agentOutdated || r.fleetAddressProblem !== "";
  if (!row.domains.some((d) => d.domain === path.domain)) {
    row.domains.push({
      domain: path.domain,
      share: r.share,
      takes: takesHere,
      alone: aloneHere,
      blockedByIngress: blockedByIngressHere,
    });
  }
}

/** Each docs section a row's problems link to, once. */
/**
 * The actions a replica's problems keep on the card: the docs, and an environment's Compose
 * file, where its networks are set (#1060's re-check, N5), each once.
 */
function cardActions(problems: ReplicaProblem[]) {
  const out: Extract<ReplicaAction, { kind: "docs" | "compose" }>[] = [];
  for (const { action } of problems) {
    if (action?.kind === "docs" && !out.some((a) => a.kind === "docs" && a.href === action.href)) out.push(action);
    if (
      action?.kind === "compose" &&
      !out.some((a) => a.kind === "compose" && a.environmentId === action.environmentId)
    )
      out.push(action);
  }
  return out;
}

/** A key for a card action, unique among a replica's. */
function actionKey(action: Extract<ReplicaAction, { kind: "docs" | "compose" }>) {
  return action.kind === "docs" ? action.href : `compose:${action.environmentId}`;
}

/** Two apps here by one name, in different environments, each say where they are; otherwise nothing does. */
function nameClashes(rows: ReplicaHere[]) {
  rows.sort((a, b) => a.service.localeCompare(b.service));
  for (const row of rows) {
    if (!rows.some((other) => other !== row && other.service === row.service)) row.where = "";
  }
}

/** A domain's name, which opens its traffic path. */
function DomainButton({ domain, onOpen }: { domain: string; onOpen: (domain: string) => void }) {
  const { t } = useLingui();
  return (
    <button
      type="button"
      className="fleet-traffic-link"
      title={t`Open the traffic path of ${domain}`}
      onClick={() => onOpen(domain)}
    >
      {domain}
    </button>
  );
}

/** Reads a path again: one look for every row and the foot, as each does the same. */
function TryAgain({ retry }: { retry: Retry }) {
  return (
    <Button size="sm" variant="ghost" onClick={retry.run} loading={retry.busy}>
      <Trans>Try again</Trans>
    </Button>
  );
}

function IngressRow({ row, onOpen }: { row: IngressHere; onOpen: (domain: string) => void }) {
  const { t } = useLingui();
  const look = useIngressLook({ here: true });
  const name = <DomainButton domain={row.domain} onOpen={onOpen} />;
  if (row.kind === "pending")
    return (
      <li className="fleet-traffic-row">
        <StatusBadge status="unknown" stateWord={t`Reading`} label={name} />
        <span className="fleet-traffic-end">
          <Skeleton text="caption" width={112} />
        </span>
      </li>
    );
  if (row.kind === "unread")
    return (
      <li className="fleet-traffic-row">
        <StatusBadge status="unknown" label={name} />
        <span className="fleet-traffic-end">
          <TryAgain retry={row.retry} />
        </span>
        <div className="fleet-traffic-notes">
          <span className="traffic-reason">{t`Can't read this domain's traffic path now`}</span>
        </div>
      </li>
    );
  const { ingress, stale } = row;
  const state = look(ingress);
  return (
    <li className="fleet-traffic-row">
      <StatusBadge status={state.status} label={name} />
      {stale ? (
        <span className="fleet-traffic-end">
          <TryAgain retry={stale} />
        </span>
      ) : ingress.healthy && (state.status === "healthy" || state.status === "degraded") ? (
        <span className="fleet-traffic-shares">
          <span className="traffic-meta traffic-share-line">
            <Share share={ingress.share} />
            <span>{t`${percent(ingress.share)} of requests`}</span>
          </span>
        </span>
      ) : null}
      {state.reason || stale ? (
        <div className="fleet-traffic-notes">
          {state.reason ? <span className="traffic-reason">{state.reason}</span> : null}
          {stale ? (
            <span className="traffic-meta">{t`Can't read this domain's traffic path now, so this is what it said last`}</span>
          ) : null}
        </div>
      ) : null}
    </li>
  );
}

function ReplicaRow({
  replica,
  away,
  onOpen,
}: {
  replica: ReplicaHere;
  away: ServerState | undefined;
  onOpen: (domain: string) => void;
}) {
  const { t } = useLingui();
  const status: Status = away ? away.status : replica.draining ? "deploying" : replicaStatus(replica.health);
  const healthyActive = !away && !replica.draining && replicaStatus(replica.health) === "healthy";
  // A share is of requests a replica can take: one that's away, draining, unhealthy, stopped, or unreachable takes none.
  const serves = healthyActive && replica.taking;
  const takingDomains = serves ? replica.domains.filter((d) => d.takes) : [];
  const blockedDomains = serves ? replica.domains.filter((d) => !d.takes) : [];
  const alone = serves ? takingDomains.some((d) => d.alone) : healthyActive && replica.alone;
  const notTakingReason =
    healthyActive && !serves
      ? [
          t`Not taking traffic`,
          replica.alone
            ? t`Only this server reaches it`
            : replica.blockedByIngress
              ? t`No ingress server can reach it`
              : "",
        ]
          .filter(Boolean)
          .join(" · ")
      : "";
  const awayReason = away ? (away.heard ? `${away.word} · ${away.heard}` : away.word) : "";
  const heldOut =
    !away && !replica.draining && !healthyActive
      ? replica.health === HealthState.UNHEALTHY
        ? t`Held out · failing health check`
        : replica.health === HealthState.STARTING
          ? t`Held out · starting`
          : replica.health === HealthState.NOT_RUNNING
            ? t`Not taking traffic · not running`
            : ""
      : "";
  const name = replica.serviceId ? (
    <Link to="/apps/$serviceId" params={{ serviceId: replica.serviceId }} className="fleet-traffic-link">
      {replica.service}
    </Link>
  ) : (
    <span className="fleet-traffic-name">{replica.service}</span>
  );
  const shownDomains = serves ? takingDomains : replica.domains;
  const hasNotes =
    replica.draining ||
    (serves && alone) ||
    Boolean(notTakingReason) ||
    Boolean(heldOut) ||
    blockedDomains.length > 0 ||
    replica.problems.length > 0;
  return (
    <li className={cx("fleet-traffic-row", !serves && "is-idle")}>
      <StatusBadge status={status} label={name} meta={replica.where || undefined} />
      <span className="fleet-traffic-shares">
        {shownDomains.map(({ domain, share }) => (
          <span key={domain} className="traffic-meta traffic-share-line">
            {serves ? (
              <>
                <Share share={share} />
                <span>
                  <Trans>
                    {percent(share)} of <DomainButton domain={domain} onOpen={onOpen} />
                  </Trans>
                </span>
              </>
            ) : (
              <DomainButton domain={domain} onOpen={onOpen} />
            )}
          </span>
        ))}
      </span>
      {away ? (
        <div className="fleet-traffic-notes">
          <span className="traffic-reason">{awayReason}</span>
        </div>
      ) : hasNotes ? (
        <div className="fleet-traffic-notes">
          {replica.draining || (serves && alone) || notTakingReason || heldOut ? (
            <span className="traffic-meta">
              {[
                replica.draining ? t`Draining` : "",
                heldOut,
                notTakingReason,
                serves && alone ? t`Only this server reaches it` : "",
              ]
                .filter(Boolean)
                .join(" · ")}
            </span>
          ) : null}
          {blockedDomains.map(({ domain, alone: aloneHere, blockedByIngress }) => (
            <span key={domain} className="traffic-meta">
              <Trans>
                Not taking traffic from <DomainButton domain={domain} onOpen={onOpen} />
              </Trans>
              {aloneHere
                ? ` · ${t`Only this server reaches it`}`
                : blockedByIngress
                  ? ` · ${t`No ingress server can reach it`}`
                  : null}
            </span>
          ))}
          {replica.problems.map((p) => (
            <Problem key={p.words}>{p.words}</Problem>
          ))}
          {/* Updating the agent is the panel's own action, and the app is the row's name: what's left is the docs, and
              the Compose file that sets a replica's networks. */}
          {cardActions(replica.problems).map((action) => (
            <span key={actionKey(action)} className="traffic-actions">
              <ReplicaActionButton action={action} />
            </span>
          ))}
        </div>
      ) : null}
    </li>
  );
}
