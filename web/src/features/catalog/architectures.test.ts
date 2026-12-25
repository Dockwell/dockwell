// SPDX-License-Identifier: AGPL-3.0-only

import { describe, expect, it } from "vitest";

import { ARCHITECTURES, fleetFit, isLimited, runsOnArchitectures, unfitOn } from "./architectures";

describe("unfitOn", () => {
  it("lets an app that names no architecture run anywhere", () => {
    expect(unfitOn([], { architecture: "arm64" })).toBeUndefined();
    expect(unfitOn([], {})).toBeUndefined();
  });
  it("says a server of another architecture, and one that hasn't said", () => {
    expect(unfitOn(["amd64"], { architecture: "amd64" })).toBeUndefined();
    expect(unfitOn(["amd64"], { architecture: "arm64" })).toBe("arm64");
    expect(unfitOn(["amd64"], { architecture: "" })).toBe("unknown");
    expect(unfitOn(["amd64"], {})).toBe("unknown");
  });
});

describe("isLimited and runsOnArchitectures", () => {
  it("treats empty or both architectures as unlimited", () => {
    expect(isLimited([])).toBe(false);
    expect(isLimited(["amd64", "arm64"])).toBe(false);
    expect(runsOnArchitectures([])).toEqual(ARCHITECTURES);
    expect(runsOnArchitectures(["amd64", "arm64"])).toEqual(ARCHITECTURES);
  });
  it("keeps a limited app's own architectures", () => {
    expect(isLimited(["amd64"])).toBe(true);
    expect(isLimited(["arm64"])).toBe(true);
    expect(runsOnArchitectures(["amd64"])).toEqual(["amd64"]);
  });
});

describe("fleetFit", () => {
  it("claims nothing when an app runs on both, or servers are loading or empty", () => {
    expect(fleetFit([], [{ name: "pi-1", architecture: "arm64" }])).toBeUndefined();
    expect(fleetFit(["amd64", "arm64"], [{ name: "pi-1", architecture: "arm64" }])).toBeUndefined();
    expect(fleetFit(["amd64"], undefined)).toBeUndefined();
    expect(fleetFit(["amd64"], [])).toBeUndefined();
  });

  it("reports all when every server reported and fits", () => {
    expect(
      fleetFit(
        ["amd64"],
        [
          { name: "hz-1", architecture: "amd64" },
          { name: "hz-2", architecture: "amd64" },
        ],
      ),
    ).toEqual({
      kind: "all",
      fit: [
        { name: "hz-1", architecture: "amd64" },
        { name: "hz-2", architecture: "amd64" },
      ],
      unfit: [],
      unfitArchitectures: [],
      unreported: [],
    });
  });

  it("reports some when at least one fits and at least one does not", () => {
    expect(
      fleetFit(
        ["amd64"],
        [
          { name: "hz-1", architecture: "amd64" },
          { name: "pi-1", architecture: "arm64" },
        ],
      ),
    ).toEqual({
      kind: "some",
      fit: [{ name: "hz-1", architecture: "amd64" }],
      unfit: [{ name: "pi-1", architecture: "arm64" }],
      unfitArchitectures: ["arm64"],
      unreported: [],
    });
  });

  it("reports none only when every server reported and none fits", () => {
    expect(
      fleetFit(
        ["amd64"],
        [
          { name: "pi-1", architecture: "arm64" },
          { name: "pi-2", architecture: "arm64" },
        ],
      ),
    ).toEqual({
      kind: "none",
      fit: [],
      unfit: [
        { name: "pi-1", architecture: "arm64" },
        { name: "pi-2", architecture: "arm64" },
      ],
      unfitArchitectures: ["arm64"],
      unreported: [],
    });
  });

  it("claims nothing about unreported servers, and never reports none while one hasn't reported", () => {
    expect(fleetFit(["amd64"], [{ name: "edge-1", architecture: "" }])).toBeUndefined();
    expect(
      fleetFit(
        ["amd64"],
        [
          { name: "hz-1", architecture: "amd64" },
          { name: "edge-1", architecture: "" },
        ],
      ),
    ).toBeUndefined();
    expect(
      fleetFit(
        ["amd64"],
        [
          { name: "pi-1", architecture: "arm64" },
          { name: "edge-1", architecture: "" },
        ],
      ),
    ).toEqual({
      kind: "some",
      fit: [],
      unfit: [{ name: "pi-1", architecture: "arm64" }],
      unfitArchitectures: ["arm64"],
      unreported: [{ name: "edge-1", architecture: "" }],
    });
  });
});
