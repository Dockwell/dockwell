// SPDX-License-Identifier: AGPL-3.0-only

import { describe, expect, it } from "vitest";

import { nextFreeServerName, serverNameProblem, typedServerName } from "./serverName";

const fleet = [
  { id: "srv_1", name: "web-1" },
  { id: "srv_2", name: "web-2" },
];

describe("a server's name", () => {
  it("is typed as a hostname becomes one at join", () => {
    expect(typedServerName("Web Server_1.example")).toBe("web-server-1-example");
  });

  it("follows the rules the control plane keeps", () => {
    expect(serverNameProblem("web-3", fleet, "srv_2")).toBeUndefined();
    expect(serverNameProblem(" Web-3 ", fleet, "srv_2")).toBeUndefined();
    expect(serverNameProblem("z".repeat(63), fleet, "srv_2")).toBeUndefined();
    expect(serverNameProblem("", fleet, "srv_2")).toEqual({ kind: "empty" });
    expect(serverNameProblem("z".repeat(64), fleet, "srv_2")).toEqual({ kind: "long", length: 64 });
    expect(serverNameProblem("wéb", fleet, "srv_2")).toEqual({ kind: "character", character: "é" });
    expect(serverNameProblem("-web", fleet, "srv_2")).toEqual({ kind: "edge" });
    expect(serverNameProblem("we--b", fleet, "srv_2")).toEqual({ kind: "double" });
  });

  it("is taken when another server has it, in any case, and offers one no server has", () => {
    // Its own number stays: web-1 is no join's suffix on a web in the fleet.
    expect(serverNameProblem("WEB-1", fleet, "srv_2")).toEqual({ kind: "taken", next: "web-1-2" });
    expect(nextFreeServerName("node-24", new Set(["node-24"]))).toBe("node-24-2");
    expect(nextFreeServerName("ip-10-0-12-34", new Set(["ip-10-0-12-34"]))).toBe("ip-10-0-12-34-2");
    // A join's suffix is counted on: web-2 beside web is followed by web-3.
    expect(nextFreeServerName("web-2", new Set(["web", "web-2"]))).toBe("web-3");
    // Its own name isn't another's.
    expect(serverNameProblem("web-2", fleet, "srv_2")).toBeUndefined();
    expect(nextFreeServerName("db", new Set(["db"]))).toBe("db-2");
    expect(nextFreeServerName("x".repeat(63), new Set(["x".repeat(63)]))).toBe(`${"x".repeat(61)}-2`);
  });
});
