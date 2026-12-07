// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { BuildInfoSchema } from "@dockwell/api";
import { describe, expect, it } from "vitest";

import { compareVersions, isRelease } from "../../lib/versions";
import { aServer } from "../../test/servers";
import { agentBehind, agentDiffers } from "./AgentUpdate";

const on = (version: string, controlServer = false) =>
  aServer({ controlServer, agentBuild: create(BuildInfoSchema, { version }) });

describe("an agent older than the control plane (#1049's review, M2)", () => {
  it("is one whose release is lower, number by number", () => {
    expect(agentBehind(on("v0.46.2"), "0.48.0")).toBe(true);
    expect(agentBehind(on("0.9.0"), "0.10.0")).toBe(true);
    expect(agentBehind(on("0.48.0-rc.1"), "0.48.0")).toBe(true);
  });

  it("is never one that's newer, or the same", () => {
    expect(agentBehind(on("v0.49.0"), "0.48.0")).toBe(false);
    expect(agentBehind(on("0.10.0"), "0.9.0")).toBe(false);
    expect(agentBehind(on("v0.48.0"), "0.48.0")).toBe(false);
  });

  it("is never one under a control plane that's a development build, which has no release to upgrade to", () => {
    expect(agentBehind(on("v0.46.2"), "0.48.1-dev")).toBe(false);
    expect(agentBehind(on("v0.46.2"), "dev")).toBe(false);
    // Its version still differs, which the page says, with no Upgrade agent.
    expect(agentDiffers(on("v0.46.2"), "0.48.1-dev")).toBe(true);
    expect(agentDiffers(on("v0.48.1-0.20261203000000-abcdef123456"), "0.48.1-dev")).toBe(false);
    expect(agentDiffers(on("v0.46.2"), "0.48.0")).toBe(false);
  });

  it("is never the control server's, which is the control plane's own build", () => {
    expect(agentBehind(on("v0.46.2", true), "0.48.0")).toBe(false);
    expect(agentDiffers(on("v0.46.2", true), "dev")).toBe(false);
  });

  it("knows a release from a development build, and orders releases", () => {
    expect(isRelease("0.48.0")).toBe(true);
    expect(isRelease("v0.48.0")).toBe(true);
    expect(isRelease("0.48.0-rc.1")).toBe(true);
    expect(isRelease("0.48.1-dev")).toBe(false);
    expect(isRelease("dev")).toBe(false);
    expect(compareVersions("0.48.0", "0.48.0")).toBe(0);
    expect(compareVersions("v0.48.0", "0.48.0")).toBe(0);
    expect(compareVersions("1.0.0", "0.99.9")).toBeGreaterThan(0);
    expect(compareVersions("0.48.0-rc.2", "0.48.0-rc.10")).toBeLessThan(0);
    expect(compareVersions("0.48.0-rc.1", "0.48.0")).toBeLessThan(0);
  });
});
