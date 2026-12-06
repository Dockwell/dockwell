// SPDX-License-Identifier: AGPL-3.0-only

import {
  Connection,
  ContainerUsageUnread,
  DesiredRunState,
  ServerService,
  type ServiceInfo,
  UpdateService,
} from "@dockwell/api";

import { useMay } from "../auth/may";
import { useFleet, useFleetUnread } from "../servers/useFleet";
import { appOf } from "./app";
import { useHealth } from "./health";

/** What an app used over its servers' recent samples, every replica together (#797). */
export interface AppUsageSeries {
  /** Its CPU at each sample, as a share of one CPU, summed over its replicas, oldest first; null where it had nothing running. */
  cpu: readonly (number | null)[];
  /** Its memory in bytes at each sample, as cpu. */
  memory: readonly (number | null)[];
  /** How many replicas it ran at each sample, as cpu, which a CPU limit for one is multiplied by. */
  replicas: readonly (number | null)[];
  /** The newest sample's CPU, memory and replicas. */
  cpuNow: number;
  memoryNow: number;
  replicasNow: number;
  /** Its memory limit, summed over its replicas, or 0 where any has none. */
  memoryLimit: number;
  /** How many of the servers it's on aren't reporting, whose use is left out (#852's review, L3). */
  missing: number;
  /**
   * Whether what the panel last heard still stands: not while its watch of the
   * fleet reconnects, or has heard nothing for too long (#852's review, L4).
   */
  current: boolean;
}

type Point = { cpu: number; memory: number; replicas: number; limit: number };

/**
 * An app's CPU and memory over the samples its servers keep, 5 minutes of them,
 * summed over every replica on every server it's on, each server's samples lined
 * up from the newest (#797). Undefined while none of its servers' newest samples
 * have any of it running, so a card or a hint never shows figures from before it
 * stopped (#848's review, M1), and while no sample has any of it: an agent from
 * before this, a host without cgroup v2, or nothing of it running. A server that
 * doesn't read connected counts as running none of it: it sends no more samples,
 * so its last one would stay its newest (#852).
 */
export function useAppUsage(service: ServiceInfo): AppUsageSeries | undefined {
  const fleet = useFleet();
  const unread = useFleetUnread();
  if (fleet.status === "connecting" || !fleet.usage) return undefined;
  const usage = fleet.usage;
  const connected = new Set(fleet.servers.filter((s) => s.connection === Connection.CONNECTED).map((s) => s.id));
  const on = [...new Set(service.deployments.map((d) => d.serverId))];
  const servers = on.filter((id) => connected.has(id));
  const perServer = servers.map((id) =>
    (usage.get(id) ?? []).map((sample): Point | undefined => {
      const mine = sample.containers.find((c) => c.serviceId === service.id);
      if (!mine) return undefined;
      return {
        cpu: mine.cpuPercent,
        memory: Number(mine.memoryBytes),
        replicas: Math.max(1, mine.replicas),
        limit: Number(mine.memoryLimitBytes),
      };
    }),
  );
  // The newest sample of each server it's on says whether it runs now.
  const newest = perServer.map((samples) => samples.at(-1));
  if (!newest.some((p) => p !== undefined)) return undefined;
  const length = Math.max(...perServer.map((samples) => samples.length));
  const cpu: (number | null)[] = [];
  const memory: (number | null)[] = [];
  const replicas: (number | null)[] = [];
  for (let back = length - 1; back >= 0; back--) {
    let point: Point | undefined;
    for (const samples of perServer) {
      const s = samples[samples.length - 1 - back];
      if (!s) continue;
      point = point
        ? { cpu: point.cpu + s.cpu, memory: point.memory + s.memory, replicas: point.replicas + s.replicas, limit: 0 }
        : { ...s };
    }
    cpu.push(point?.cpu ?? null);
    memory.push(point?.memory ?? null);
    replicas.push(point?.replicas ?? null);
  }
  // A limit for the whole is one where every server's replicas have theirs (L4).
  const running = newest.filter((p): p is Point => p !== undefined);
  const memoryLimit = running.every((p) => p.limit > 0) ? running.reduce((sum, p) => sum + p.limit, 0) : 0;
  return {
    cpu,
    memory,
    replicas,
    cpuNow: cpu.at(-1) ?? 0,
    memoryNow: memory.at(-1) ?? 0,
    replicasNow: replicas.at(-1) ?? 1,
    memoryLimit,
    missing: on.length - servers.length,
    current: fleet.status === "live" && unread === undefined,
  };
}

/** Why a connected server the app is placed on can't read container cgroups, as its agent reported it. */
export interface AppUsageProblem {
  serverName: string;
  reason: Exclude<ContainerUsageUnread, ContainerUsageUnread.UNSPECIFIED>;
}

/**
 * Reads the agent's own cgroup-read problem from the newest sample of each
 * connected server the app is placed on, so the Metrics panel can state the
 * real cause and fix instead of guessing.
 */
export function useAppUsageProblem(service: ServiceInfo): AppUsageProblem | undefined {
  const fleet = useFleet();
  if (fleet.status === "connecting" || !fleet.usage) return undefined;
  const byId = new Map(fleet.servers.map((s) => [s.id, s]));
  for (const id of new Set(service.deployments.map((d) => d.serverId))) {
    const server = byId.get(id);
    if (!server || server.connection !== Connection.CONNECTED) continue;
    const newest = fleet.usage.get(id)?.at(-1);
    const reason = newest?.containersUnread;
    if (reason !== undefined && reason !== ContainerUsageUnread.UNSPECIFIED) {
      return { serverName: server.name, reason };
    }
  }
  return undefined;
}

/** Why an app currently has no CPU/memory series to plot (#1073 M2, M3). */
export type AppUsageAbsence =
  | { kind: "loading" }
  | { kind: "stopped" }
  | { kind: "disconnected"; serverName?: string }
  | { kind: "problem"; problem: AppUsageProblem }
  | { kind: "role" }
  | { kind: "empty" };

/**
 * Classifies why an app has no current usage figures so each state gets its own
 * honest wording instead of promising figures that won't arrive (#1073 M2).
 */
export function useAppUsageAbsence(service: ServiceInfo): AppUsageAbsence {
  const fleet = useFleet();
  const may = useMay();
  const health = useHealth().of(service);
  const problem = useAppUsageProblem(service);

  if (fleet.status === "connecting") {
    return { kind: "loading" };
  }

  const desiredStopped = appOf(service)?.desiredRunState === DesiredRunState.STOPPED;
  const healthStopped = health?.read === "read" && (health.kind === "not-running" || health.kind === "finished");

  const byId = new Map(fleet.servers.map((s) => [s.id, s]));
  const placedIds = [...new Set(service.deployments.map((d) => d.serverId))];
  const connectedIds = placedIds.filter((id) => byId.get(id)?.connection === Connection.CONNECTED);

  // An earlier sample on a connected server had usage for this app, and the newest has none: it stopped.
  let hadUsageBefore = false;
  if (fleet.usage) {
    for (const id of connectedIds) {
      const samples = fleet.usage.get(id) ?? [];
      if (samples.length > 1) {
        const newestHas = samples.at(-1)?.containers.some((c) => c.serviceId === service.id) ?? false;
        const earlierHad = samples.slice(0, -1).some((s) => s.containers.some((c) => c.serviceId === service.id));
        if (earlierHad && !newestHas) {
          hadUsageBefore = true;
          break;
        }
      }
    }
  }

  if (desiredStopped || healthStopped || hadUsageBefore) {
    return { kind: "stopped" };
  }

  if (placedIds.length > 0 && connectedIds.length === 0) {
    const names = [
      ...new Set(
        service.deployments
          .map((d) => byId.get(d.serverId)?.name || d.serverName)
          .filter((name): name is string => Boolean(name)),
      ),
    ];
    return names.length === 1 ? { kind: "disconnected", serverName: names[0] } : { kind: "disconnected" };
  }

  if (problem) {
    return { kind: "problem", problem };
  }

  const mayHostDiagnostics =
    may(UpdateService.method.getServerUpdates).allowed || may(ServerService.method.getHostToolbox).allowed;
  if (!mayHostDiagnostics) {
    return { kind: "role" };
  }

  return { kind: "empty" };
}
