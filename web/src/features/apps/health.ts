// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { createConnectQueryKey, useTransport } from "@connectrpc/connect-query";
import {
  HealthCheckKind,
  HealthService,
  HealthState,
  ListHealthResponseSchema,
  type ServerHealth,
  type ServiceHealth,
} from "@dockwell/api";
import type { Status } from "@dockwell/ui";
import { type QueryClient, useQueryClient } from "@tanstack/react-query";
import { useMemo } from "react";

import type { Unread } from "../../lib/online";
import { READ_EVERY_MS, READ_TIMEOUT_MS, useStandingRead } from "../../lib/standing";
import { serverStateKind } from "../servers/serverState";
import { useSharedFleetView } from "../servers/useFleet";

/** The most ListHealth returns at once. */
const PAGE_SIZE = 1000;

/** How often it reads for a while after a change moved on, as what runs is what changed. */
const READ_SOON_MS = 2_000;
const SOON_FOR_MS = 30_000;

export { READ_TIMEOUT_MS } from "../../lib/standing";
export { TRUST_FOR_MS } from "../../lib/wake";

/**
 * How something runs, as far as anything checked. The record of what was deployed is
 * AppState's. "finished" is a one-shot job that ran to its end, which isn't down, as
 * Alerts has it too.
 */
export type HealthKind =
  | "healthy"
  | "running"
  | "starting"
  | "unhealthy"
  | "not-running"
  | "paused"
  | "unknown"
  | "finished";

/**
 * How the design system draws each. Only a check that passed reads as healthy. What
 * nothing checks has a shape of its own, and so does what nobody can say anything of,
 * so neither reads green, and not knowing never reads as not running.
 */
const LOOKS: Readonly<Record<HealthKind, Status>> = {
  healthy: "healthy",
  running: "running",
  starting: "deploying",
  unhealthy: "degraded",
  "not-running": "down",
  paused: "stopped",
  unknown: "unknown",
  finished: "stopped",
};

const KINDS: Readonly<Record<HealthState, HealthKind>> = {
  [HealthState.UNSPECIFIED]: "unknown",
  [HealthState.UNKNOWN]: "unknown",
  [HealthState.NO_CHECK]: "running",
  [HealthState.STARTING]: "starting",
  [HealthState.HEALTHY]: "healthy",
  [HealthState.UNHEALTHY]: "unhealthy",
  [HealthState.NOT_RUNNING]: "not-running",
  [HealthState.PAUSED]: "paused",
};

/** What a check last said. */
export interface LastCheck {
  passed: boolean;
  output: string;
  at: Date | undefined;
}

/** How a service runs on one server. */
export interface RunsOnServer {
  serverId: string;
  serverName: string;
  kind: HealthKind;
  status: Status;
  /** Its agent isn't connected, or what it said is too old to stand. */
  stale: boolean;
  /** Since when it has been like this. */
  since: Date | undefined;
  /** What its check last said, where anything has. */
  last: LastCheck | undefined;
  /** How many checks in a row have failed. */
  failing: number;
  /** What checks it. */
  check: HealthCheckKind;
  /** How it last read, when it can't be said now, and when that was known. */
  lastSaid: HealthKind | undefined;
  lastKnown: Date | undefined;
  /** The name of the container this is about, as Docker has it. */
  container: string;
  /** When its agent last read the list of containers, on the server's clock. */
  scannedAt: Date | undefined;
  /** How many containers of it are there: two while one takes over. */
  containers: number;
  /** Since when its agent can't read Docker, on the server's clock, while it is connected and can't. */
  dockerUnreadableSince: Date | undefined;
  /**
   * While a rollout has two containers here, how the newest is and what its check
   * last said: the latest revision's, which the server's own state may not be yet.
   */
  newest: { kind: HealthKind; last: LastCheck | undefined } | undefined;
}

/** A name a replace gives what it swaps in, newer than the container of that number it replaces. */
const SWAPPED_IN = /^[0-9a-f]{12}_/;

/**
 * The newest of a server's containers, by the rollout's own rule: numbers only
 * go up, one swapped in is newer than the one of its number it replaces, and
 * one being stopped is on its way out.
 */
function newestOf(instances: readonly ServerHealth["instances"][number][]) {
  const staying = instances.filter((i) => !i.container.startsWith("stopping_"));
  const pool = staying.length > 0 ? staying : instances;
  return [...pool].sort(
    (a, b) => b.number - a.number || Number(SWAPPED_IN.test(b.container)) - Number(SWAPPED_IN.test(a.container)),
  )[0];
}

/**
 * What the panel can say of how a service runs. "read" says it comes from the server:
 * "reading" and "failed" say nothing of the app, only that nobody here can tell yet.
 */
export interface AppHealth {
  kind: HealthKind;
  status: Status;
  read: "read" | "reading" | "failed";
  servers: readonly RunsOnServer[];
  /** What checks it, as far as any server says. */
  check: HealthCheckKind;
  /** Why it couldn't be read: this browser is offline, or the control plane doesn't answer. */
  why?: Unread;
  /** When it was last read, where it was, for one that can't be now. */
  heard?: Date;
}

export type { Unread } from "../../lib/online";

const date = (at: Parameters<typeof timestampDate>[0] | undefined): Date | undefined =>
  at ? timestampDate(at) : undefined;

/** A server's containers of a service each ran to its end: a one-shot job that did its work. */
function finishedOn(server: ServerHealth): boolean {
  return (
    server.state === HealthState.NOT_RUNNING && server.instances.length > 0 && server.instances.every((i) => i.finished)
  );
}

function onServer(server: ServerHealth): RunsOnServer {
  const kind = finishedOn(server) ? "finished" : KINDS[server.state];
  // While two are there, the one this is about is the one that reads as the server does.
  const instance = server.instances.find((i) => i.state === server.state) ?? server.instances[0];
  const said = instance ? KINDS[instance.state] : undefined;
  const last = instance?.last;
  return {
    serverId: server.serverId,
    serverName: server.serverName,
    kind,
    status: LOOKS[kind],
    stale: server.stale,
    since: date(server.since),
    last: last ? { passed: last.passed, output: last.output, at: date(last.time) } : undefined,
    failing: instance?.failing ?? 0,
    check: instance?.check ?? HealthCheckKind.UNSPECIFIED,
    lastSaid: kind === "unknown" && said !== "unknown" ? said : undefined,
    lastKnown: kind === "unknown" ? date(instance?.confirmedAt ?? last?.time) : undefined,
    container: instance?.container ?? "",
    containers: server.instances.length,
    scannedAt: date(server.scannedAt),
    dockerUnreadableSince: date(server.dockerUnreadableSince),
    newest: newestBy(server),
  };
}

function newestBy(server: ServerHealth): RunsOnServer["newest"] {
  if (server.instances.length < 2) return undefined;
  const instance = newestOf(server.instances);
  if (!instance) return undefined;
  const last = instance.last;
  return {
    kind: KINDS[instance.state],
    last: last ? { passed: last.passed, output: last.output, at: date(last.time) } : undefined,
  };
}

/** How a service runs, from what the server said of it. */
export function healthOf(service: ServiceHealth): AppHealth {
  const servers = service.servers.map(onServer);
  // Not running where it finished is as well as it gets: the rest of its servers say how it is.
  let kind = KINDS[service.state];
  if (kind === "not-running" && servers.length > 0 && !servers.some((s) => s.kind === "not-running")) {
    kind = servers.reduce<HealthKind>(
      (worst, s) => (WORST_FIRST.indexOf(s.kind) < WORST_FIRST.indexOf(worst) ? s.kind : worst),
      "finished",
    );
  }
  return {
    kind,
    status: LOOKS[kind],
    read: "read",
    servers,
    check: servers.find((s) => s.check !== HealthCheckKind.UNSPECIFIED)?.check ?? HealthCheckKind.UNSPECIFIED,
  };
}

const unread = (read: "reading" | "failed", why?: Unread, heard?: Date): AppHealth => ({
  kind: "unknown",
  status: LOOKS.unknown,
  read,
  servers: [],
  check: HealthCheckKind.UNSPECIFIED,
  ...(why ? { why } : {}),
  ...(heard ? { heard } : {}),
});

/** The worst first, as a service across servers is as well as its worst, and a project as its worst app. */
const WORST_FIRST: readonly HealthKind[] = [
  "unhealthy",
  "not-running",
  "paused",
  "unknown",
  "starting",
  "running",
  "healthy",
  "finished",
];

/** How a whole project runs: its worst app, with what can't be read last, as a failed read says nothing of it. */
export function worstHealth(all: readonly AppHealth[]): AppHealth {
  let worst: AppHealth | undefined;
  for (const health of all) {
    if (!worst) worst = health;
    else if (health.read !== "read" && worst.read === "read") continue;
    else if (worst.read !== "read" && health.read === "read") worst = health;
    else if (WORST_FIRST.indexOf(health.kind) < WORST_FIRST.indexOf(worst.kind)) worst = health;
  }
  return worst ?? unread("reading");
}

/** Whether a person should look: it doesn't serve, or fails, or nobody can say. Not being able to read here is ours. */
export function healthNeedsALook(health: AppHealth): boolean {
  return (
    health.read === "read" &&
    (health.kind === "unhealthy" ||
      health.kind === "not-running" ||
      health.kind === "paused" ||
      health.kind === "unknown")
  );
}

/** Whether it runs and serves, as far as anyone can say, so what the record says of what it runs stands. */
export function runsAsFarAsAnyoneKnows(health: AppHealth): boolean {
  return (
    health.read === "read" && (health.kind === "healthy" || health.kind === "running" || health.kind === "starting")
  );
}

const soonUntil = new WeakMap<QueryClient, number>();

/** Reads how everything runs now, and often for a while, as a change moved on and what runs is what it changes. */
export function readHealthSoon(queryClient: QueryClient): void {
  soonUntil.set(queryClient, Date.now() + SOON_FOR_MS);
  void queryClient.invalidateQueries({
    queryKey: createConnectQueryKey({ schema: HealthService, cardinality: undefined }),
  });
}

/** How long an agent gets to report on what a change has just made, before what it says counts. */
const REPORT_WITHIN_MS = 30_000;

/**
 * An agent reads Docker on a pace of its own, so for a few seconds after a change a
 * report may be from before it: one that finds no container isn't saying that what the
 * change has just made doesn't run. Until it has looked, or has had time to, nobody here
 * can say, so a deploy's arrival and its row wait.
 */
export function waitingForReport(health: AppHealth, after: Date | undefined, now: number): boolean {
  if (!after || health.kind !== "not-running" || now - after.getTime() > REPORT_WITHIN_MS) return false;
  return health.servers.some(
    (s) => s.kind === "not-running" && (s.scannedAt === undefined || s.scannedAt.getTime() < after.getTime()),
  );
}

/** When a service last deployed anywhere, as far as its record says. */
function lastDeployed(service: ServiceRef): Date | undefined {
  let newest: Date | undefined;
  for (const d of service.deployments ?? []) {
    const at = date(d.updateTime);
    if (at && (!newest || at > newest)) newest = at;
  }
  return newest;
}

/** A service, as far as reading its health needs: its ID, and when it last deployed, where that's known. */
export interface ServiceRef {
  id: string;
  deployments?: readonly { updateTime?: Parameters<typeof timestampDate>[0] | undefined }[];
}

/** How everything runs, as far as this panel has read it. */
export interface HealthView {
  /** How a service runs. A deploy that has just ended waits for its agent to report, from after, or its record. */
  of(service: ServiceRef, after?: Date): AppHealth;
  /** Why nothing here can be read now, if it can't: what a screen says once, above what it shows. */
  unread: { why: Unread; heard: Date | undefined } | undefined;
  /** Whether a first read has come, or failed, so a screen can order what it shows by it. */
  settled: boolean;
}

/**
 * Overlays live WatchServers connection state onto a service's health: a server that's down
 * or waiting for its agent cannot say how a container runs, so it reads as unknown rather than
 * contradicting the offline callout with a stale Not running or Healthy reading.
 */
function overlayFleetHealth(health: AppHealth, awayIds: ReadonlySet<string>): AppHealth {
  if (awayIds.size === 0 || health.servers.length === 0) return health;
  let changed = false;
  const servers = health.servers.map((s) => {
    if (!awayIds.has(s.serverId)) return s;
    if (s.kind === "unknown") return s;
    changed = true;
    return {
      ...s,
      kind: "unknown" as const,
      status: LOOKS.unknown,
      stale: true,
      since: undefined,
      lastSaid: s.kind,
      lastKnown: s.scannedAt ?? s.last?.at,
    };
  });
  if (!changed) return health;
  const kind = servers.reduce<HealthKind>(
    (worst, s) => (WORST_FIRST.indexOf(s.kind) < WORST_FIRST.indexOf(worst) ? s.kind : worst),
    "finished",
  );
  return { ...health, kind, status: LOOKS[kind], servers };
}

/**
 * How every service runs, read a page at a time and kept as one list, so a screen of
 * many apps makes one request, and every screen shares it. It reads on a pace of its
 * own (useStandingRead), and soon after a change moves on (readHealthSoon). Past how
 * long a read stands it never shows what it read: it reads as Checking, and then it says
 * it can't read, and why, which is never that the app doesn't run.
 */
export function useHealth(): HealthView {
  const transport = useTransport();
  const queryClient = useQueryClient();
  const fleet = useSharedFleetView()?.servers;
  // Depend on a signature of away servers only so live heartbeats do not rebuild health objects.
  const awaySignature = fleet
    ? fleet
        .filter((s) => serverStateKind(s.connection) !== "live")
        .map((s) => `${s.id}:${serverStateKind(s.connection)}`)
        .sort()
        .join(",")
    : "";
  const {
    data,
    reading,
    unread: lost,
  } = useStandingRead({
    queryKey: createConnectQueryKey({
      schema: HealthService.method.listHealth,
      input: {},
      transport,
      cardinality: "finite",
    }),
    read: async (signal) => {
      const client = createClient(HealthService, transport);
      const all = create(ListHealthResponseSchema);
      let pageToken = "";
      do {
        const page = await client.listHealth(
          { pageSize: PAGE_SIZE, pageToken },
          { signal, timeoutMs: READ_TIMEOUT_MS },
        );
        all.services.push(...page.services);
        pageToken = page.nextPageToken;
      } while (pageToken !== "");
      return all;
    },
    every: () => ((soonUntil.get(queryClient) ?? 0) > Date.now() ? READ_SOON_MS : READ_EVERY_MS),
  });
  return useMemo(() => {
    const awayIds = new Set(
      awaySignature ? awaySignature.split(",").map((entry) => entry.slice(0, entry.lastIndexOf(":"))) : [],
    );
    const byId = new Map((data?.services ?? []).map((s) => [s.id, overlayFleetHealth(healthOf(s), awayIds)]));
    return {
      unread: lost,
      settled: !reading,
      of(service, after) {
        if (reading) return unread("reading");
        if (lost) return unread("failed", lost.why, lost.heard);
        // A service made since the last read says nothing yet.
        const health = byId.get(service.id);
        if (!health) return unread("reading");
        return waitingForReport(health, after ?? lastDeployed(service), Date.now()) ? unread("reading") : health;
      },
    };
  }, [data, reading, lost, awaySignature]);
}
