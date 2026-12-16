// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { DockerInstallSchema, PlanSchema } from "@dockwell/api";
import { describe, expect, it } from "vitest";
import { needsConfirming, needsPasskey } from "../changes/notices";
import { dockerChoices } from "./dockerVersions";

describe("Docker upgrades", () => {
  it("offers only releases and newer majors shared by every CE server", () => {
    const ce = (version: string, versions: string[]) =>
      create(DockerInstallSchema, { kind: "docker-ce", version, versions, newestTested: 29 });
    const a = ce("27.3.1", ["30.0.0", "28.0.1", "27.5.1", "27.3.2"]);
    const b = ce("27.3.2", ["30.0.0", "28.0.2", "27.5.1", "27.3.2"]);
    expect(dockerChoices([a, b])).toEqual({ majors: [30, 28, 27], versions: ["30.0.0", "27.5.1"] });
    expect(dockerChoices([a, create(DockerInstallSchema, { kind: "docker.io" })])).toEqual({
      majors: [],
      versions: [],
    });
  });
  it("keeps the typed confirmation and passkey when live-restore is on", () => {
    const plan = create(PlanSchema, {
      hostAccess: true,
      resources: [{ dockerUpgrade: { transaction: { keepsRunning: true } } }],
    });
    expect(needsConfirming(plan)).toBe(true);
    expect(needsPasskey(plan)).toBe(true);
  });
});
