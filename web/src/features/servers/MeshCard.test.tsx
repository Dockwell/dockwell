// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { ChangeSchema, ChangeState, PlanAction, type WatchChangeResponse } from "@dockwell/api";
import { screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { openHowItWorks } from "../../test/changes";
import { feed, renderWithApi } from "../../test/render";
import { ChangeSheetProvider } from "../changes/ChangeSheet";
import { MeshCard } from "./MeshCard";

afterEach(() => activateLocale("en"));

const meshPlan = {
  summary: { change: 1 },
  resources: [{ id: "mesh_fleet", resource: { kind: "fleet.mesh", name: "mesh" }, action: PlanAction.UPDATE }],
};

it("renders the reported failure and directional plan evidence in Chinese", async () => {
  await activateLocale("zh-CN");
  const problem = "The reviewed path is unavailable. Check the upstream UDP firewall or review an endpoint override";
  const evidence = "North to South over Public IPv4 (no answer)";
  const transition = "North and South changed from no path to Tailscale (100.64.0.2:51820)";
  const change = create(ChangeSchema, {
    id: "chg_mesh",
    state: ChangeState.PLANNED,
    plan: {
      ...meshPlan,
      notes: [
        {
          reason: "mesh_pair_unreachable",
          message: evidence,
          meshPath: {
            firstServer: "North",
            secondServer: "South",
            tests: [{ fromServer: "North", toServer: "South", kind: "public_ipv4", outcome: "no_answer" }],
          },
        },
        {
          reason: "mesh_path_changed",
          message: transition,
          meshPath: {
            firstServer: "North",
            secondServer: "South",
            kind: "tailscale",
            endpoints: ["100.64.0.2:51820"],
          },
        },
      ],
    },
  });
  renderWithApi(
    <ChangeSheetProvider>
      <MeshCard showSetup />
    </ChangeSheetProvider>,
    {
      servers: {
        getServerMesh: () => ({
          servers: [
            {
              serverId: "srv_north",
              name: "North",
              state: "no_path",
              blockedPeer: "South",
              problem,
              reason: { code: "path_lost" },
              action: { kind: "review_plan" },
            },
          ],
        }),
      },
      changes: { planServerMesh: () => ({ change }), watchChange: feed<WatchChangeResponse>().stream },
    },
  );
  const user = userEvent.setup();
  await user.click(await screen.findByText("North", { exact: true }));
  expect(await screen.findByText("已审核的路径不可用。检查上游 UDP 防火墙，或审核其他端点。")).toBeVisible();
  expect(screen.queryByText(problem)).toBeNull();
  await user.click(screen.getByRole("button", { name: "查看私有网络计划" }));
  const sheet = await screen.findByRole("dialog", { name: "审查计划" });
  openHowItWorks(sheet);
  expect(await within(sheet).findByText("从 North 经公网 IPv4到 South（无应答）")).toBeVisible();
  expect(
    await within(sheet).findByText(
      "North 与 South 之间的路径已从「无可用路径」切换到「Tailscale · 100.64.0.2:51820」.",
    ),
  ).toBeVisible();
  expect(sheet).not.toHaveTextContent(evidence);
  expect(sheet).not.toHaveTextContent(transition);
});

it("replaces an out-of-date public draft with the new private network review", async () => {
  const old = create(ChangeSchema, {
    id: "chg_public",
    state: ChangeState.PLANNED,
    staleMeshDraft: true,
    plan: meshPlan,
  });
  const planServerMesh = vi.fn(() => ({
    change: create(ChangeSchema, { id: "chg_mesh", state: ChangeState.PLANNED, plan: meshPlan }),
  }));
  renderWithApi(
    <ChangeSheetProvider>
      <MeshCard showSetup />
    </ChangeSheetProvider>,
    {
      servers: {
        getServerMesh: () => ({
          servers: [
            {
              serverId: "srv_north",
              name: "North",
              state: "not_joined",
              action: { kind: "review_plan", changeId: old.id },
            },
          ],
        }),
      },
      changes: { getChange: () => ({ change: old }), planServerMesh, watchChange: feed<WatchChangeResponse>().stream },
    },
  );
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "Review mesh plan" }));
  const sheet = await screen.findByRole("dialog", { name: "Review plan" });
  expect(await within(sheet).findByText("This private network plan is out of date")).toBeVisible();
  expect(within(sheet).queryByRole("button", { name: "Apply plan" })).toBeNull();
  await user.click(within(sheet).getByRole("button", { name: "Review new plan" }));
  expect(planServerMesh).toHaveBeenCalledTimes(1);
  expect(await screen.findByRole("button", { name: "Apply plan" })).toBeVisible();
});
