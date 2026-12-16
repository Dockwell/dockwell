// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { DockerInstallSchema, PlanNoteSchema, PlanSchema } from "@dockwell/api";
import { i18n } from "@lingui/core";
import { describe, expect, it } from "vitest";
import { activateLocale } from "../../app/i18n";
import { dockerNoteText } from "../changes/DockerUpgradeDetails";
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

it("translates Docker downtime, wave delays and availability checks by reason", async () => {
  await activateLocale("zh-CN");
  try {
    const text = (reason: string) =>
      dockerNoteText(create(PlanNoteSchema, { reason, names: ["web", "host", "api"], message: "fallback" }), i18n);
    expect(text("docker_wait")).toContain("等待 host");
    expect(text("docker_serving")).toContain("host 将继续为 web 提供服务");
    expect(text("docker_replica_gate")).toBe("web 没有其他健康的副本");
    expect(text("docker_ingress_gate")).toBe("web 没有其他通过验证的入口");
    expect(text("docker_skip_tunnel")).toContain("隧道");
    expect(text("docker_skip_http")).toContain("HTTPS");
    expect(text("docker_skip_http")).not.toContain("隧道");
    expect(text("new_reason")).toBe("fallback");
  } finally {
    await activateLocale("en");
  }
});
