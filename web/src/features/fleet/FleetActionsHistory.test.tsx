// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  type Change,
  ChangeFleetActionSchema,
  ChangeSchema,
  ChangeState,
  type ListChangesRequest,
  PlanAction,
  StepState,
  Surface,
  SystemServiceAction,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { places } from "../../test/apps";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { POLL } from "./FleetActionsHistory";

const host = (scope: string) => ({ kind: "server.host", scope, name: "host" });

/** A fleet action over servers, as ListChanges returns it: its plan, waves and steps. */
function action(
  id: string,
  state: ChangeState,
  servers: string[],
  what: { reboot?: object; install?: object; unit?: object; agentUpgrade?: object },
  failedOn?: string,
): Change {
  const ids = servers.map((s) => `srv_${s}`);
  return create(ChangeSchema, {
    id,
    summary: `Something on ${servers.join(", ")}`,
    state,
    proposedVia: Surface.PANEL,
    proposedBy: { name: "Mira Chen" },
    createTime: { seconds: BigInt(Math.floor(Date.now() / 1000) - 600) },
    plan: {
      resources: ids.map((s) => ({ id: `res_${s}`, resource: host(s), action: PlanAction.UPDATE, ...what })),
      servers: ids.map((s, i) => ({ serverId: s, serverName: servers[i] ?? "" })),
      rollout:
        servers.length > 1
          ? {
              waves: [
                { serverIds: ids.slice(0, 1), serverNames: servers.slice(0, 1) },
                { serverIds: ids.slice(1), serverNames: servers.slice(1) },
              ],
            }
          : undefined,
    },
    steps: ids.map((s, i) => ({
      serverId: s,
      state:
        failedOn === servers[i] ? StepState.FAILED : state === ChangeState.APPLIED ? StepState.DONE : StepState.QUEUED,
    })),
  });
}

function renderHistory(changes: Change[], url = "/fleet-actions", extra: Partial<Api> = {}) {
  const asked: ListChangesRequest[] = [];
  const watch = feed<WatchServersResponse>();
  watch.push(changed(aServer({ id: "srv_web-1", name: "web-1" })), snapshotComplete);
  const rendered = renderAt(url, {
    servers: { watchServers: watch.stream },
    resources: places(),
    events: { listEvents: () => ({ events: [] }) },
    changes: {
      listChanges: (req: ListChangesRequest) => {
        asked.push(req);
        return { changes };
      },
      getChange: (req: { id: string }) => ({ change: changes.find((c) => c.id === req.id) }),
    },
    ...extra,
  });
  return { ...rendered, asked };
}

afterEach(() => vi.unstubAllGlobals());

describe("Fleet actions", () => {
  it("lists what the fleet has run, newest first, each with what, where, who, and how it ended", async () => {
    const { asked, container } = renderHistory([
      action("chg_4", ChangeState.PLANNED, ["web-1", "web-2"], { reboot: {} }),
      action(
        "chg_3",
        ChangeState.FAILED,
        ["web-1", "web-2", "web-3", "db-1", "cache-1"],
        { agentUpgrade: { to: "v0.9.4" } },
        "web-3",
      ),
      action("chg_2", ChangeState.APPLIED, ["web-1"], {
        unit: { name: "nginx.service", action: SystemServiceAction.RELOAD },
      }),
      action("chg_1", ChangeState.APPLIED, ["web-1", "web-2"], { install: {} }),
    ]);
    const table = await screen.findByRole("table", { name: "Fleet actions" });
    const rows = within(table).getAllByRole("row").slice(1);
    expect(rows).toHaveLength(4);
    expect(rows[0]).toHaveTextContent("Reboot");
    expect(rows[0]).toHaveTextContent("web-1, web-2");
    expect(rows[0]).toHaveTextContent("2 waves");
    expect(within(rows[0] as HTMLElement).getByRole("button", { name: "Review plan" })).toBeVisible();
    expect(rows[1]).toHaveTextContent("Upgrade agents to v0.9.4");
    expect(rows[1]).toHaveTextContent("web-1, web-2, web-3 and 2 more");
    expect(rows[1]).toHaveTextContent("Failed on web-3");
    expect(within(rows[1] as HTMLElement).getByRole("button", { name: "See why" })).toBeVisible();
    expect(rows[2]).toHaveTextContent("Reload nginx.service");
    expect(rows[2]).toHaveTextContent("1 server");
    expect(rows[3]).toHaveTextContent("Apply OS updates");
    expect(rows[3]).toHaveTextContent("Mira Chen · 10 min ago");
    expect(rows[3]).toHaveTextContent("Applied");
    expect(screen.getByRole("link", { name: "New fleet action" })).toHaveAttribute("href", "/fleet-actions?new=true");
    expect(asked.some((r) => r.fleetActions)).toBe(true);
    await expectAccessible(container);
  });

  it("opens an action's plan and result", async () => {
    const user = userEvent.setup();
    renderHistory([action("chg_1", ChangeState.APPLIED, ["web-1", "web-2"], { reboot: {} })]);
    const table = await screen.findByRole("table", { name: "Fleet actions" });
    await user.click(within(table).getByRole("button", { name: "Open" }));
    expect(await screen.findByRole("dialog")).toBeVisible();
  });

  it("offers New fleet action where there's none yet", async () => {
    const user = userEvent.setup();
    const { router } = renderHistory([]);
    expect(await screen.findByText("No fleet actions yet")).toBeVisible();
    const links = screen.getAllByRole("link", { name: "New fleet action" });
    await user.click(links[links.length - 1] as HTMLElement);
    expect(router.state.location.search).toEqual({ new: true });
    expect(await screen.findByRole("heading", { name: "New fleet action" })).toBeVisible();
  });

  it("goes straight to New fleet action with servers picked on Servers", async () => {
    renderHistory([], "/fleet-actions?servers=srv_web-1");
    expect(await screen.findByRole("heading", { name: "New fleet action" })).toBeVisible();
    expect(screen.queryByText("No fleet actions yet")).toBeNull();
  });

  it("stacks each action on a phone, as a row that opens it, with its waves and what a press does", async () => {
    onPhone();
    const user = userEvent.setup();
    renderHistory([
      action("chg_4", ChangeState.PLANNED, ["web-1", "web-2"], { reboot: {} }),
      action("chg_3", ChangeState.APPLYING, ["web-1", "web-2"], { install: {} }),
      action("chg_2", ChangeState.FAILED, ["web-1", "web-2"], { install: {} }, "web-2"),
      action("chg_1", ChangeState.APPLIED, ["web-1"], { reboot: {} }),
    ]);
    const list = await screen.findByRole("list", { name: "Fleet actions" });
    const rows = within(list).getAllByRole("button");
    expect(rows.map((r) => r.textContent)).toEqual([
      expect.stringMatching(/^Reboot.*web-1, web-2.*2 waves.*Planned.*Review plan$/),
      expect.stringMatching(/^Apply OS updates.*2 waves.*Applying.*0 of 2 steps done.*Follow$/),
      expect.stringMatching(/^Apply OS updates.*2 waves.*Failed.*Failed on web-2.*See why$/),
      expect.stringMatching(/^Reboot.*1 server.*Applied.*Open$/),
    ]);
    await user.click(rows[0] as HTMLElement);
    expect(await screen.findByRole("dialog")).toBeVisible();
  });

  it("names every action on a system service as its step does, and the summary for one it doesn't know", async () => {
    const unit = (id: string, action: SystemServiceAction) =>
      action_(id, ChangeState.APPLIED, ["web-1"], { unit: { name: "nginx.service", action } });
    const action_ = action;
    const unknown = action("chg_9", ChangeState.APPLIED, ["web-1"], {
      unit: { name: "nginx.service", action: 99 as SystemServiceAction },
    });
    unknown.summary = "Freeze nginx.service on web-1";
    renderHistory([
      unit("chg_1", SystemServiceAction.START),
      unit("chg_2", SystemServiceAction.STOP),
      unit("chg_3", SystemServiceAction.RESTART),
      unit("chg_4", SystemServiceAction.RELOAD),
      unit("chg_5", SystemServiceAction.ENABLE),
      unit("chg_6", SystemServiceAction.DISABLE),
      unit("chg_7", SystemServiceAction.MASK),
      unit("chg_8", SystemServiceAction.UNMASK),
      unknown,
    ]);
    const table = await screen.findByRole("table", { name: "Fleet actions" });
    const titles = within(table)
      .getAllByRole("row")
      .slice(1)
      .map((r) => r.querySelector(".dw-cell-title")?.textContent);
    expect(titles).toEqual([
      "Start nginx.service",
      "Stop nginx.service",
      "Restart nginx.service",
      "Reload nginx.service",
      "Start nginx.service at boot",
      "Stop nginx.service starting at boot",
      "Mask nginx.service",
      "Unmask nginx.service",
      "Freeze nginx.service on web-1",
    ]);
  });

  it("reads the newest page again as one there goes on, and an older page once (the re-check's M4)", async () => {
    const user = userEvent.setup();
    const was = { ...POLL };
    POLL.active = 100;
    POLL.idle = 100;
    try {
      const running = action("chg_2", ChangeState.APPLYING, ["web-1", "web-2"], { install: {} });
      // How it went, as the list sends it in brief, without its steps.
      const failed = action("chg_1", ChangeState.FAILED, ["web-1", "web-2"], { reboot: {} });
      failed.steps = [];
      failed.fleetAction = create(ChangeFleetActionSchema, { steps: 2, stepsDone: 1, failedServers: ["web-2"] });
      const asked: string[] = [];
      renderHistory([], "/fleet-actions", {
        changes: {
          listChanges: (req: ListChangesRequest) => {
            if (!req.fleetActions) return { changes: [] };
            asked.push(req.pageToken);
            return req.pageToken === "" ? { changes: [running], nextPageToken: "p2" } : { changes: [failed] };
          },
        },
      });
      await user.click(await screen.findByRole("button", { name: "Show older" }));
      const table = await screen.findByRole("table", { name: "Fleet actions" });
      expect(await within(table).findByText("Failed on web-2")).toBeVisible();
      await waitFor(() => expect(asked.filter((t) => t === "").length).toBeGreaterThanOrEqual(4), { timeout: 5_000 });
      expect(asked.filter((t) => t === "p2")).toHaveLength(1);
    } finally {
      Object.assign(POLL, was);
    }
  });

  it("keeps older actions a press away when a page holds none, and a failed read a press from again", async () => {
    const user = userEvent.setup();
    const older = action("chg_old", ChangeState.APPLIED, ["web-1", "web-2"], { reboot: {} });
    let down = true;
    const asked: string[] = [];
    renderHistory([], "/fleet-actions", {
      changes: {
        listChanges: (req: ListChangesRequest) => {
          if (!req.fleetActions) return { changes: [] };
          asked.push(req.pageToken);
          if (down) throw new ConnectError("the control plane went away", Code.Unavailable);
          // A page the control plane sends with none in it, and more after it.
          return req.pageToken === "" ? { changes: [], nextPageToken: "p2" } : { changes: [older] };
        },
      },
    });
    const retry = await screen.findByRole("button", { name: "Try again" }, { timeout: 10_000 });
    down = false;
    await user.click(retry);
    await user.click(await screen.findByRole("button", { name: "Show older" }));
    expect(screen.queryByText("No fleet actions yet")).toBeNull();
    const table = await screen.findByRole("table", { name: "Fleet actions" });
    expect(within(table).getByText("Reboot")).toBeVisible();
    expect(asked).toContain("p2");
  });
});
