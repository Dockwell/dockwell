// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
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

const fleet = (count: number, extra: object[] = []) => ({
  servers: [
    ...Array.from({ length: count }, (_, i) => ({
      serverId: `srv_${i}`,
      name: `web-${i + 1}`,
      state: "running",
      address: `10.111.255.${i + 1}`,
    })),
    ...extra,
  ],
});

function renderMesh(getServerMesh: () => object, changes: object = {}) {
  return renderWithApi(
    <ChangeSheetProvider>
      <MeshCard showSetup />
    </ChangeSheetProvider>,
    { servers: { getServerMesh }, changes: { watchChange: feed<WatchChangeResponse>().stream, ...changes } },
  );
}

it("folds three servers and more into one line that counts them by state, with the way to each", async () => {
  renderMesh(() =>
    fleet(2, [
      { serverId: "srv_c", name: "web-c", state: "checking_paths" },
      { serverId: "srv_w", name: "web-w", state: "waiting_agent" },
    ]),
  );
  const card = await screen.findByRole("region", { name: "Private network" });
  const counts = await within(card).findByRole("list", { name: "Servers by private network state" });
  expect(counts).toHaveTextContent("1 waiting for an agent1 checking paths2 running");
  expect(within(card).queryByText("web-1")).toBeNull();
  const user = userEvent.setup();
  const more = within(card).getByRole("button", { name: "Show each server" });
  expect(more).toHaveAttribute("aria-expanded", "false");
  await user.click(more);
  expect(within(card).getByText("web-1")).toBeVisible();
  expect(within(card).getByText("Waiting for its agent")).toBeVisible();
  await user.click(within(card).getByRole("button", { name: "Show fewer" }));
  expect(within(card).queryByText("web-1")).toBeNull();
});

it("keeps a server with a fix of its own in sight under the folded line, with its fix", async () => {
  renderMesh(() =>
    fleet(3, [
      {
        serverId: "srv_db",
        name: "db-1",
        state: "no_path",
        blockedPeer: "web-2",
        problem: "No tested path works",
        reason: { code: "no_path" },
        action: { kind: "use_tailscale" },
      },
    ]),
  );
  const card = await screen.findByRole("region", { name: "Private network" });
  expect(await within(card).findByText("db-1")).toBeVisible();
  expect(within(card).getByText("No path to web-2")).toBeVisible();
  expect(within(card).getByRole("button", { name: "Review Tailscale plan" })).toBeVisible();
  expect(within(card).queryByText("web-1")).toBeNull();
});

it("lists two servers without folding", async () => {
  renderMesh(() => fleet(2));
  const card = await screen.findByRole("region", { name: "Private network" });
  expect(await within(card).findByText("web-1")).toBeVisible();
  expect(within(card).getByText("web-2")).toBeVisible();
  expect(within(card).queryByRole("button", { name: "Show each server" })).toBeNull();
});

it("offers the plan the fleet shares once, at the card's head, not on each row", async () => {
  const planServerMesh = vi.fn(() => ({
    change: create(ChangeSchema, { id: "chg_mesh", state: ChangeState.PLANNED, plan: meshPlan }),
  }));
  renderMesh(
    () => ({
      servers: ["a", "b"].map((name) => ({
        serverId: `srv_${name}`,
        name,
        state: "not_joined",
        action: { kind: "review_plan" },
      })),
    }),
    { planServerMesh },
  );
  const card = await screen.findByRole("region", { name: "Private network" });
  await within(card).findByText("a");
  const review = within(card).getAllByRole("button", { name: "Review mesh plan" });
  expect(review).toHaveLength(1);
  expect(review[0]?.closest(".dw-panel-actions")).not.toBeNull();
  const user = userEvent.setup();
  await user.click(review[0] as HTMLElement);
  expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
  expect(planServerMesh).toHaveBeenCalledTimes(1);
});

it("shows the shape of the card while it reads, and a line with Try again when it can't", async () => {
  let fail = true;
  const getServerMesh = vi.fn(() => {
    if (fail) throw new ConnectError("unavailable", Code.Unavailable);
    return fleet(2);
  });
  renderMesh(getServerMesh);
  const card = await screen.findByRole("region", { name: "Private network" });
  expect(card.querySelector("[aria-busy='true']")).not.toBeNull();
  expect(
    await within(card).findByText("Could not read the private network. Paths between your servers keep working."),
  ).toBeVisible();
  fail = false;
  await userEvent.setup().click(within(card).getByRole("button", { name: "Try again" }));
  expect(await within(card).findByText("web-1")).toBeVisible();
});
