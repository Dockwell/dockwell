// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { ServerMeshSchema } from "@dockwell/api";
import { describe, expect, it } from "vitest";

import { meshPairs, onFallback } from "./meshPairs";

const server = (id: string, address: string, peers: object[]) =>
  create(ServerMeshSchema, { serverId: id, name: id, address, state: "running", peers });

describe("meshPairs", () => {
  it("lists each pair once, from the end whose agent reports, with both ends' checks", () => {
    const check = (from: string, to: string, at: number) => ({
      fromServer: from,
      toServer: to,
      kind: "public_ipv4",
      outcome: "passed",
      checkedAt: { seconds: BigInt(at) },
    });
    const pairs = meshPairs(
      [
        server("a", "10.0.0.1", [
          { serverId: "b", name: "b", path: "relay", problem: "stale", tests: [check("a", "b", 100)] },
        ]),
        server("b", "10.0.0.2", [
          { serverId: "a", name: "a", path: "relay", running: true, tests: [check("b", "a", 200)] },
        ]),
      ],
      (id) => id !== "a",
    );
    expect(pairs).toHaveLength(1);
    expect(pairs[0]?.from.name).toBe("b");
    expect(pairs[0]?.peer.running).toBe(true);
    expect(pairs[0]?.tests).toHaveLength(2);
    expect(pairs[0]?.lastCheck?.seconds).toBe(200n);
  });

  it("takes the view that says more, and the path either end's report proposes", () => {
    const pairs = meshPairs(
      [
        server("a", "10.0.0.1", [{ serverId: "b", name: "b", path: "tailscale", running: true }]),
        server("b", "10.0.0.2", [
          {
            serverId: "a",
            name: "a",
            path: "tailscale",
            running: true,
            plannedPath: "public_ipv4",
            pathSwitch: { firstServerId: "b", secondServerId: "a", kind: "public_ipv4" },
          },
        ]),
      ],
      () => true,
    );
    expect(pairs[0]?.from.name).toBe("b");
    expect(pairs[0]?.peer.pathSwitch?.kind).toBe("public_ipv4");
    expect(pairs[0]?.peer.plannedPath).toBe("public_ipv4");
  });

  it("lists no pair for a server not in the network yet, whose problems are its row's", () => {
    const pairs = meshPairs(
      [
        server("a", "10.0.0.1", [{ serverId: "j", name: "j", problem: "No tested path" }]),
        server("j", "", [{ serverId: "a", name: "a", problem: "No tested path" }]),
      ],
      () => true,
    );
    expect(pairs).toEqual([]);
  });

  it("says a pair is on a fallback only when it runs on a slower path after its path failed", () => {
    const peer = (o: object) => create(ServerMeshSchema, { peers: [o] }).peers[0] as never;
    const base = { running: true, switchReason: "active_path_failed", previousPath: "public_ipv4" };
    expect(onFallback(peer({ ...base, path: "tailscale" }))).toBe(true);
    expect(onFallback(peer({ ...base, path: "tailscale", running: false }))).toBe(false);
    expect(onFallback(peer({ ...base, path: "public_ipv4" }))).toBe(false);
    expect(onFallback(peer({ ...base, path: "relay", switchReason: "reviewed_fallback" }))).toBe(false);
  });
});
