// SPDX-License-Identifier: AGPL-3.0-only

import { type Timestamp, timestampMs } from "@bufbuild/protobuf/wkt";
import type { ServerMesh, ServerMeshPathTest, ServerMeshPeer } from "@dockwell/api";

/** Paths from fastest to slowest: a pair on a later one than it was is on a fallback. */
const PATH_ORDER = ["public_ipv4", "public_ipv6", "tailscale", "relay"];

/** A pair that moved off a path that stopped answering onto a slower one, and runs there. */
export function onFallback(peer: ServerMeshPeer): boolean {
  const previous = PATH_ORDER.indexOf(peer.previousPath);
  return (
    peer.running &&
    peer.switchReason === "active_path_failed" &&
    previous >= 0 &&
    PATH_ORDER.indexOf(peer.path) > previous
  );
}

/**
 * Problems a running pair can have that need a person, or that a person should see while the agents settle them. The
 * control plane keeps such a pair running, so its word comes from the problem, not from running.
 */
const RUNNING_ATTENTION: ReadonlySet<string> = new Set(["relay_exit_blocked", "relay_move_failed"]);

/** A pair that runs with a problem a person should see: it and both its servers read as needing attention. */
export function needsAttention(peer: ServerMeshPeer): boolean {
  return peer.running && peer.problem !== "" && RUNNING_ATTENTION.has(peer.reason?.code ?? "");
}

/** One end of a pair. */
export interface PairEnd {
  id: string;
  name: string;
}

/**
 * Two servers of the network, once. The control plane reports each pair from both ends; the pair keeps one end's
 * view of it, and the checks both ends ran.
 */
export interface MeshPair {
  key: string;
  /** The end whose view the pair shows, then the other. */
  from: PairEnd;
  to: PairEnd;
  peer: ServerMeshPeer;
  tests: ServerMeshPathTest[];
  lastHandshake: Timestamp | undefined;
  /** When a check last ran, of those both ends report. */
  lastCheck: Timestamp | undefined;
  proving: boolean;
}

/**
 * Whether a pair is worth a row: it runs, has a path, a proposed one or a measured switch, or both ends are in the network
 * and it has a problem. A server not in the network yet has its own row, and no pairs.
 */
function shown(peer: ServerMeshPeer, joined: boolean): boolean {
  return (
    peer.running ||
    peer.path !== "" ||
    peer.plannedPath !== "" ||
    peer.pathSwitch !== undefined ||
    (joined && peer.problem !== "")
  );
}

/** What a view says beyond running, so the view that says it is the one the pair shows. */
function telling(peer: ServerMeshPeer): number {
  return (peer.switchProving ? 4 : 0) + (peer.pathSwitch ? 2 : 0) + (peer.problem ? 1 : 0);
}

const later = (a: Timestamp | undefined, b: Timestamp | undefined) =>
  !a ? b : !b ? a : timestampMs(b) > timestampMs(a) ? b : a;

/**
 * Each pair once, from both ends' reports. A view from a server whose agent reports is taken before one from a
 * server that's down, whose last word is stale, and among those, the one that says more.
 */
export function meshPairs(servers: readonly ServerMesh[], live: (serverId: string) => boolean): MeshPair[] {
  const names = new Map(servers.map((s) => [s.serverId, s.name]));
  const joined = new Set(servers.filter((s) => s.address).map((s) => s.serverId));
  const views = new Map<string, { from: ServerMesh; peer: ServerMeshPeer }[]>();
  const order: string[] = [];
  for (const server of servers) {
    for (const peer of server.peers) {
      if (!shown(peer, joined.has(server.serverId) && joined.has(peer.serverId))) continue;
      const key = [server.serverId, peer.serverId].sort().join(" ");
      let list = views.get(key);
      if (!list) {
        list = [];
        views.set(key, list);
        order.push(key);
      }
      list.push({ from: server, peer });
    }
  }
  return order.map((key) => {
    const list = views.get(key) ?? [];
    const ranked = [...list].sort(
      (a, b) => Number(live(b.from.serverId)) - Number(live(a.from.serverId)) || telling(b.peer) - telling(a.peer),
    );
    const { from, peer: shown } = ranked[0] ?? (list[0] as { from: ServerMesh; peer: ServerMeshPeer });
    // A path the plan proposes is the pair's, whichever end's report carries it.
    const plannedPath = shown.plannedPath || list.find((view) => view.peer.plannedPath)?.peer.plannedPath || "";
    const peer = plannedPath === shown.plannedPath ? shown : { ...shown, plannedPath };
    const tests = new Map<string, ServerMeshPathTest>();
    let lastHandshake: Timestamp | undefined;
    let lastCheck: Timestamp | undefined;
    for (const view of list) {
      lastHandshake = later(lastHandshake, view.peer.lastHandshake);
      for (const test of view.peer.tests) {
        const id = JSON.stringify([test.fromServer, test.toServer, test.kind, test.endpoint]);
        if (!tests.has(id)) tests.set(id, test);
        lastCheck = later(lastCheck, test.checkedAt);
      }
    }
    return {
      key,
      from: { id: from.serverId, name: from.name },
      to: { id: peer.serverId, name: names.get(peer.serverId) || peer.name },
      peer,
      tests: [...tests.values()],
      lastHandshake,
      lastCheck,
      proving: list.some((view) => view.peer.switchProving),
    };
  });
}
