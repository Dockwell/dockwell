// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ChangeSchema,
  ChangeState,
  Connection,
  LinkReachProblem,
  PlanAction,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { act, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { anApp } from "../../test/apps";
import { openHowItWorks } from "../../test/changes";
import { feed, onPhone, renderAt, renderWithApi } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { ChangeSheetProvider } from "../changes/ChangeSheet";
import { MeshCard } from "./MeshCard";
import { FleetProvider } from "./useFleet";

afterEach(() => {
  activateLocale("en");
  localStorage.clear();
  vi.useRealTimers();
});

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
  await user.click(screen.getByRole("button", { name: "设置私有网络" }));
  const sheet = await screen.findByRole("dialog", { name: "审查计划" });
  openHowItWorks(sheet);
  expect(await within(sheet).findByText("从 North 经公网 IPv4到 South（无应答）")).toBeVisible();
  expect(
    await within(sheet).findByText(
      "North 与 South 之间的路径已从「无可用路径」切换到「Tailscale · 100.64.0.2:51820」。",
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
  await user.click(await screen.findByRole("button", { name: "Review network plan" }));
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

function renderMesh(getServerMesh: () => object, { changes = {}, fleetSize = 0, extra = {} } = {}) {
  return renderWithApi(
    <ChangeSheetProvider>
      <MeshCard showSetup fleetSize={fleetSize} />
    </ChangeSheetProvider>,
    {
      servers: { getServerMesh },
      changes: { watchChange: feed<WatchChangeResponse>().stream, ...changes },
      ...extra,
    },
  );
}

const card = () => screen.findByRole("region", { name: /^(Private network|私有网络)$/ });

const ago = (minutes: number) => ({ seconds: BigInt(Math.floor(Date.now() / 1000) - minutes * 60), nanos: 0 });
const ahead = (minutes: number) => ({ seconds: BigInt(Math.floor(Date.now() / 1000) + minutes * 60), nanos: 0 });

/** A pair's row, by its two names. */
const pairRow = async (first: string, second: string) => {
  const list = await screen.findByRole("list", {
    name: /^(Each pair|Pairs that need a look|每个节点对|需要查看的节点对)$/,
  });
  const toggle = await within(list).findByRole("button", { name: new RegExp(`^${first} .+ ${second}$`) });
  return toggle.closest("li") as HTMLElement;
};

/** North and South, each reporting the pair, as the control plane does. */
const both = (north: object, south: object = north) =>
  fleet(0, [
    {
      serverId: "srv_north",
      name: "North",
      state: "running",
      address: "10.111.255.10",
      peers: [{ serverId: "srv_south", name: "South", ...north }],
    },
    {
      serverId: "srv_south",
      name: "South",
      state: "running",
      address: "10.111.255.11",
      peers: [{ serverId: "srv_north", name: "North", ...south }],
    },
  ]);

const fallback = {
  path: "tailscale",
  running: true,
  previousPath: "public_ipv4",
  switchReason: "active_path_failed",
  switchedAt: ago(14),
  fallbackPaths: ["public_ipv4", "public_ipv6", "relay"],
  pathMtu: 1220,
  lastHandshake: ago(1),
};

describe("pairs", () => {
  it.each([false, true])("shows a fallback at every width, on the server and its pair (phone %s)", async (phone) => {
    if (phone) onPhone();
    renderMesh(() => both(fallback));
    const mesh = within(await card());
    const counts = await mesh.findByRole("list", { name: "Servers by private network state" });
    expect(within(counts).getByText("2 with pairs on a fallback").closest(".dw-status")).toHaveClass("dw-tone-warning");
    const server = (await mesh.findByText("North", { selector: ".mesh-server-name" })).closest(
      "summary",
    ) as HTMLElement;
    expect(within(server).getByText("1 pair on a fallback").closest(".dw-status")).toHaveClass("dw-tone-warning");
    expect(server).not.toHaveTextContent("Running");
    const row = await pairRow("North", "South");
    expect(within(row).getByText("On a fallback").closest(".dw-status")).toHaveClass("dw-tone-warning");
    expect(row).toHaveTextContent("Tailscale");
    expect(row).toHaveTextContent("Public IPv4 stopped answering 14 min ago");
    // The absolute time is on hover.
    expect(within(row).getByText("14 min ago")).toHaveAttribute("title", expect.stringMatching(/\d{2}:\d{2}/));
  });

  it("lists each pair once, from both ends' reports, with its facts labelled", async () => {
    renderMesh(() => both(fallback));
    const list = await screen.findByRole("list", { name: "Each pair" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(1);
    const row = await pairRow("North", "South");
    await userEvent.setup().click(within(row).getByRole("button", { name: "North and South" }));
    const facts = row.querySelector("dl") as HTMLElement;
    const fact = (term: string) => within(facts).getByText(term).nextElementSibling;
    expect(fact("Path")).toHaveTextContent("Tailscale");
    // The row's note already says since when, so the facts don't say it again.
    expect(within(facts).queryByText("Since")).toBeNull();
    expect(fact("Packet size")).toHaveTextContent("1220 bytes");
    expect(fact("Last handshake")).toHaveTextContent("1 min ago");
    expect(fact("Measured alternatives")).toHaveTextContent("Public IPv4 · Public IPv6 · Dockwell relay");
  });

  it("offers one Switch to for a pair both ends report, and reviews that pair and path", async () => {
    const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
    const planServerMesh = vi.fn((_request: { pathSwitch?: typeof pathSwitch }) => ({
      change: create(ChangeSchema, { id: "chg_mesh", state: ChangeState.PLANNED, plan: meshPlan }),
    }));
    renderMesh(() => both({ ...fallback, pathSwitch }), { changes: { planServerMesh } });
    const mesh = within(await card());
    const row = await pairRow("North", "South");
    expect(
      within(row).getByText("Public IPv4 passed its checks. Working paths change only after review."),
    ).toBeVisible();
    expect(mesh.getAllByRole("button", { name: "Switch to Public IPv4" })).toHaveLength(1);
    expect(mesh.getByRole("list", { name: "Servers by private network state" })).toHaveTextContent(
      "1 switch to review",
    );
    await userEvent.setup().click(within(row).getByRole("button", { name: "Switch to Public IPv4" }));
    expect(await screen.findByRole("dialog", { name: /review plan/i })).toBeVisible();
    expect(planServerMesh.mock.calls[0]?.[0]).toMatchObject({ pathSwitch });
  });

  it.each([
    [
      "en",
      "recovery_scheduled",
      "Public IPv4 passed its checks. Dockwell proves it on a shadow tunnel, then switches on its own.",
    ],
    ["en", "recovery_holding", "Switching on its own needs 10 minutes of passing full-size checks. It waits for them."],
    ["en", "recovery_agent_update", "Switching on its own needs an updated agent on both servers."],
    ["zh-CN", "recovery_scheduled", "“公网 IPv4”已通过检测。Dockwell 先在影子隧道上验证，然后自动切换。"],
    ["zh-CN", "recovery_exclusive", "自动切换需要一个其他对端都不使用的地址。请审核切换来完成。"],
  ] as const)("says in %s why a measured switch is %s, beside its Switch to", async (locale, code, message) => {
    await activateLocale(locale);
    const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
    renderMesh(() => both({ path: "tailscale", running: true, pathSwitch, switchReviewReason: { code } }));
    const row = await pairRow("North", "South");
    expect(within(row).getByText(message)).toBeVisible();
    expect(
      within(row).getByRole("button", { name: locale === "en" ? "Switch to Public IPv4" : /公网 IPv4/ }),
    ).toBeVisible();
    const counts = screen.getByRole("list", { name: /Servers by private network state|按私有网络状态/ });
    // A switch Dockwell makes on its own, now or once its checks hold, isn't one to review.
    if (code === "recovery_scheduled" || code === "recovery_holding") {
      expect(counts.querySelector(".mesh-count-review")).toBeNull();
    } else expect(counts.querySelector(".mesh-count-review")).not.toBeNull();
  });

  it("says when a faster path that failed its proof is tried again, with the time on hover", async () => {
    const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
    const view = renderMesh(() =>
      both({
        ...fallback,
        pathSwitch,
        switchReviewReason: { code: "recovery_rejected" },
        switchRetryAt: ahead(8),
      }),
    );
    let row = await pairRow("North", "South");
    expect(row).toHaveTextContent(/Public IPv4 failed its last proof\. Dockwell tries again in [78] min\./);
    expect(row.querySelector(".mesh-pair-why time")).toHaveAttribute("title", expect.stringMatching(/\d{2}:\d{2}/));
    expect(within(row).getByRole("button", { name: "Switch to Public IPv4" })).toBeVisible();
    view.unmount();

    renderMesh(() => both({ ...fallback, pathSwitch, switchReviewReason: { code: "recovery_rejected" } }));
    row = await pairRow("North", "South");
    expect(row).toHaveTextContent("Public IPv4 failed its last proof. Dockwell tries again once its checks hold.");
  });

  it("says a faster path is held back for its whole rejection, with no switch the plan would refuse", async () => {
    // After the trial's own hold, the control plane offers no switch, and says when the path is tried again.
    const view = renderMesh(() =>
      both({ ...fallback, switchReviewReason: { code: "recovery_rejected" }, switchRetryAt: ahead(5) }),
    );
    let row = await pairRow("North", "South");
    expect(within(row).getByText("On a fallback").closest(".dw-status")).toHaveClass("dw-tone-warning");
    expect(row.querySelector(".mesh-pair-why")).toHaveTextContent(
      /^A faster path failed its last proof\. Dockwell tries again in [45] min\.$/,
    );
    expect(row.querySelector(".mesh-pair-why time")).toHaveAttribute("title", expect.stringMatching(/\d{2}:\d{2}/));
    expect(within(row).queryByRole("button", { name: /Switch to/ })).toBeNull();
    expect(
      screen.getByRole("list", { name: "Servers by private network state" }).querySelector(".mesh-count-review"),
    ).toBeNull();
    view.unmount();

    renderMesh(() => both({ ...fallback, switchReviewReason: { code: "recovery_rejected" } }));
    row = await pairRow("North", "South");
    expect(row.querySelector(".mesh-pair-why")).toHaveTextContent(
      "A faster path failed its last proof. Dockwell tries again once its checks hold.",
    );
  });

  it("says when a held-back path it can't prove on its own can be reviewed again, never that Dockwell tries it", async () => {
    renderMesh(() =>
      both({ ...fallback, switchReviewReason: { code: "recovery_exclusive" }, switchRetryAt: ahead(9) }),
    );
    const row = await pairRow("North", "South");
    expect(row.querySelector(".mesh-pair-why")).toHaveTextContent(
      /^A faster path failed its last switch\. You can review it again in [89] min\.$/,
    );
    expect(row).not.toHaveTextContent("Dockwell tries again");
    expect(within(row).queryByRole("button", { name: /Switch to/ })).toBeNull();
  });

  it("shows a pair proving a faster path as work in flight, with nothing to press", async () => {
    const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
    renderMesh(() =>
      both(
        { ...fallback, pathSwitch, switchReviewReason: { code: "recovery_scheduled" }, switchProving: true },
        { ...fallback, pathSwitch, switchReviewReason: { code: "recovery_scheduled" } },
      ),
    );
    const row = await pairRow("North", "South");
    expect(within(row).getByText("Proving a faster path").closest(".dw-status")).toHaveClass("dw-tone-cobalt");
    // Still on its fallback while the proof runs, as its server's row and the counts say (#1049's review, L4).
    expect(row.querySelector(".mesh-pair-note")).toHaveTextContent("Public IPv4 stopped answering 14 min ago");
    expect(row).toHaveTextContent(
      "Proving Public IPv4 on a shadow tunnel. The pair moves to it on its own if the proof holds.",
    );
    expect(within(row).queryByRole("button", { name: /Switch to/ })).toBeNull();
    expect(screen.getByRole("list", { name: "Servers by private network state" })).toHaveTextContent(
      "1 pair proving a faster path",
    );
  });

  it.each([
    [
      "en",
      "preferred_path_returned",
      "Confirming the return",
      /Back on Public IPv4 on its own \d+ min ago, checking at full packet size/,
    ],
    [
      "en",
      "relay_endpoint_returned",
      "Confirming the return",
      /Moved to a faster relay address on its own \d+ min ago/,
    ],
    ["zh-CN", "preferred_path_returned", "正在确认切回", /已于 \d+ 分钟前自动回到“公网 IPv4”/],
  ] as const)(
    "shows in %s a pair confirming its return on its own after %s",
    async (locale, switchReason, word, note) => {
      await activateLocale(locale);
      const relay = switchReason === "relay_endpoint_returned";
      renderMesh(() =>
        both({
          path: relay ? "relay" : "public_ipv4",
          running: true,
          previousPath: relay ? "relay" : "tailscale",
          switchReason,
          switchState: "returned",
          switchedAt: ago(2),
        }),
      );
      const row = await pairRow("North", "South");
      expect(within(row).getByText(word).closest(".dw-status")).toHaveClass("dw-tone-cobalt");
      expect(row.querySelector(".mesh-pair-note")).toHaveTextContent(note);
      expect(screen.getByRole("list", { name: /Servers by private network state|按私有网络状态/ })).toHaveTextContent(
        locale === "en" ? "1 pair confirming its return" : "1 个节点对正在确认切回",
      );
    },
  );

  it("quotes path names in zh-CN so Latin and Chinese path words read cleanly without stray spaces (F11, L2)", async () => {
    await activateLocale("zh-CN");
    try {
      const latinPath = renderMesh(() =>
        both({
          path: "relay",
          running: true,
          previousPath: "public_ipv4",
          switchReason: "active_path_failed",
          switchedAt: ago(14),
          pathSwitch: { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" },
          switchReviewReason: { code: "recovery_rejected" },
          switchRetryAt: ahead(8),
        }),
      );
      const latinRow = await pairRow("North", "South");
      expect(latinRow.querySelector(".mesh-pair-note")).toHaveTextContent("“公网 IPv4”于 14 分钟前停止响应");
      expect(latinRow.querySelector(".mesh-pair-why")).toHaveTextContent(
        /“公网 IPv4”上次验证失败。Dockwell 将在 [78] 分钟后重试。/,
      );
      expect(within(latinRow).getByRole("button", { name: "切换到“公网 IPv4”" })).toBeVisible();
      latinPath.unmount();

      const chinesePath = renderMesh(() =>
        both({
          path: "relay",
          running: true,
          previousPath: "relay",
          switchReason: "active_path_failed",
          switchedAt: ago(14),
          pathSwitch: { firstServerId: "srv_north", secondServerId: "srv_south", kind: "relay" },
          switchReviewReason: { code: "recovery_rejected" },
        }),
      );
      const chineseRow = await pairRow("North", "South");
      expect(chineseRow.querySelector(".mesh-pair-why")).toHaveTextContent(
        "“新中继地址”上次验证失败。检查稳定后，Dockwell 会再次尝试。",
      );
      expect(within(chineseRow).getByRole("button", { name: "切换到“新中继地址”" })).toBeVisible();
      await userEvent.setup().click(within(chineseRow).getByRole("button", { name: /North.*South/ }));
      expect(chineseRow).toHaveTextContent("“Dockwell 中继”于 14 分钟前停止响应");
      chinesePath.unmount();

      const relaySwitch = renderMesh(() =>
        both({
          path: "tailscale",
          running: true,
          pathSwitch: { firstServerId: "srv_north", secondServerId: "srv_south", kind: "relay" },
          switchReviewReason: { code: "recovery_rejected" },
        }),
      );
      const relayRow = await pairRow("North", "South");
      expect(relayRow.querySelector(".mesh-pair-why")).toHaveTextContent(
        "“Dockwell 中继”上次验证失败。检查稳定后，Dockwell 会再次尝试。",
      );
      expect(within(relayRow).getByRole("button", { name: "切换到“Dockwell 中继”" })).toBeVisible();
      relaySwitch.unmount();

      const tailscaleReturn = renderMesh(() =>
        both({
          path: "tailscale",
          running: true,
          previousPath: "relay",
          switchReason: "preferred_path_returned",
          switchState: "returned",
          switchedAt: ago(2),
        }),
      );
      const returnRow = await pairRow("North", "South");
      expect(returnRow.querySelector(".mesh-pair-note")).toHaveTextContent(/已于 \d+ 分钟前自动回到“Tailscale”/);
      tailscaleReturn.unmount();
    } finally {
      await activateLocale("en");
    }
  });

  it.each([
    ["confirmed", "preferred_path_returned", /Back on Public IPv4 on its own 6 min ago, checked at full packet size/],
    [
      "confirmed",
      "preferred_path_recovered",
      /On Public IPv4 since your review 6 min ago, checked at full packet size/,
    ],
    ["reviewed", "preferred_path_recovered", /On Public IPv4 since your review 6 min ago$/],
    ["restored", "reviewed_path_restored", /Back on Public IPv4 6 min ago, after the new path failed/],
    ["reviewed", "relay_endpoint_changed", /On the reviewed relay address since 6 min ago$/],
  ] as const)("says since when a pair is on its path once %s after %s", async (switchState, switchReason, since) => {
    const relay = switchReason === "relay_endpoint_changed";
    renderMesh(() =>
      both({
        path: relay ? "relay" : "public_ipv4",
        relayServer: relay ? "Relay" : "",
        running: true,
        switchReason,
        switchState,
        switchedAt: ago(6),
      }),
    );
    const row = await pairRow("North", "South");
    // A pair that runs is calm: its history waits behind its facts.
    expect(within(row).getByText("Running")).toBeVisible();
    expect(row.querySelector(".mesh-pair-note")).toBeNull();
    await userEvent.setup().click(within(row).getByRole("button", { name: "North and South" }));
    expect(within(row).getByText("Since").nextElementSibling).toHaveTextContent(since);
    // The path word stays in its column, relayed or restored.
    expect(row.querySelector(".mesh-pair-path")).toHaveTextContent(relay ? "Dockwell relay via Relay" : "Public IPv4");
  });

  it("says a pair whose server is down in the server list's word, glyph and fix (#1049, C3)", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_north", name: "North" })),
      changed(aServer({ id: "srv_south", name: "South", connection: Connection.UNREACHABLE })),
      snapshotComplete,
    );
    const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
    renderWithApi(
      <FleetProvider>
        <ChangeSheetProvider>
          <MeshCard showSetup />
        </ChangeSheetProvider>
      </FleetProvider>,
      {
        servers: {
          watchServers: watch.stream,
          getServerMesh: () =>
            both(
              { path: "relay", relayServer: "web-2", running: false, problem: "x", reason: { code: "peer_offline" } },
              { ...fallback, pathSwitch },
            ),
        },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const row = await pairRow("North", "South");
    expect(await within(row).findByText("Down")).toBeVisible();
    expect(within(row).getByText("Down").closest(".dw-status")).toHaveClass("dw-tone-critical");
    expect(row.querySelector(".mesh-pair-note")).toHaveTextContent("South");
    expect(within(row).getByRole("button", { name: "Copy the restart command" })).toBeVisible();
    // The live end's view is the one shown, and nothing offers to move a pair whose server can't take part.
    expect(row.querySelector(".mesh-pair-path")).toHaveTextContent("Dockwell relay via web-2");
    expect(within(row).queryByRole("button", { name: /Switch to/ })).toBeNull();
  });

  it.each([
    [
      "relay_exit_blocked",
      "Needs attention",
      "dw-tone-warning",
      "Keeping this pair on the relay so its other pairs stay connected. Update or reconnect the agent on relay-1.",
      ["2 need attention", "2 running"],
    ],
    [
      "relay_move_failed",
      "Needs attention",
      "dw-tone-warning",
      "This pair is missing WireGuard checks. The group stays on the selected address while the agents check the failure and the old address.",
      ["2 need attention", "2 running"],
    ],
    [
      "relay_move_wait",
      "Running",
      "dw-tone-running",
      "Wait for the next path check before reviewing the relay move. Every pair needs a passing check on the installed address.",
      ["4 running"],
    ],
  ] as const)(
    "keeps a running pair's %s in sight, past four pairs, with its line, and counts its servers so (#1049's review, H1)",
    async (code, word, tone, line, counts) => {
      const names = ["a", "b", "c", "d"];
      const trouble = {
        path: "relay",
        relayServer: "relay-1",
        running: true,
        problem: "the control plane's English",
        reason: { code, server: "relay-1" },
      };
      renderMesh(() => ({
        servers: names.map((name, i) => ({
          serverId: `srv_${name}`,
          name,
          state: "running",
          address: `10.111.255.${i + 1}`,
          peers: names
            .filter((other) => other !== name)
            .map((other) => ({
              serverId: `srv_${other}`,
              name: other,
              path: "public_ipv4",
              running: true,
              ...((name === "a" && other === "b") || (name === "b" && other === "a") ? trouble : {}),
            })),
        })),
      }));
      const list = await screen.findByRole("list", { name: "Pairs that need a look" });
      expect(within(list).getAllByRole("listitem")).toHaveLength(1);
      const row = await pairRow("a", "b");
      expect(within(row).getByText(word).closest(".dw-status")).toHaveClass(tone);
      expect(row.querySelector(".mesh-pair-why")).toHaveTextContent(line);
      expect(screen.queryByText("Every pair is running.")).toBeNull();
      // The servers and the counts line agree with the pair: never all running above a pair that needs a person (N4).
      const line_ = screen.getByRole("list", { name: "Servers by private network state" });
      expect(
        within(line_)
          .getAllByRole("listitem")
          .map((item) => item.textContent),
      ).toEqual(counts);
    },
  );

  it("shows the pairs that need a look past four, and the way to every pair", async () => {
    const names = ["a", "b", "c", "d"];
    renderMesh(() => ({
      servers: names.map((name, i) => ({
        serverId: `srv_${name}`,
        name,
        state: "running",
        address: `10.111.255.${i + 1}`,
        peers: names
          .filter((other) => other !== name)
          .map((other) => ({
            serverId: `srv_${other}`,
            name: other,
            path: "public_ipv4",
            running: true,
            ...(name === "a" && other === "b" ? fallback : {}),
          })),
      })),
    }));
    const list = await screen.findByRole("list", { name: "Pairs that need a look" });
    expect(within(list).getAllByRole("listitem")).toHaveLength(1);
    const more = screen.getByRole("button", { name: "Show all 6 pairs" });
    await userEvent.setup().click(more);
    expect(within(screen.getByRole("list", { name: "Each pair" })).getAllByRole("listitem")).toHaveLength(6);
    expect(screen.getByRole("button", { name: "Show fewer pairs" })).toHaveAttribute("aria-expanded", "true");
  });

  it("lists no pair for a server not in the network yet", async () => {
    renderMesh(() =>
      fleet(0, [
        { serverId: "srv_a", name: "a", state: "running", address: "10.111.255.1", peers: [] },
        {
          serverId: "srv_j",
          name: "j",
          state: "not_joined",
          peers: [{ serverId: "srv_a", name: "a", problem: "No tested path", reason: { code: "no_path" } }],
        },
      ]),
    );
    await within(await card()).findByText("j");
    expect(screen.queryByRole("region", { name: "Pairs" })).toBeNull();
  });
});

describe("the private network's states", () => {
  it("says a server whose agent hasn't reported its network has no report yet, and one waiting on another names it", async () => {
    await activateLocale("zh-CN");
    renderMesh(() =>
      fleet(1, [
        {
          serverId: "srv_a",
          name: "web-a",
          state: "waiting_agent",
          problem: "The agent has no current private network report",
          reason: { code: "agent_offline" },
        },
        {
          serverId: "srv_b",
          name: "web-b",
          state: "waiting_agent",
          problem: "Waiting for the agent on web-a to report its private network paths",
          reason: { code: "waiting_peer", server: "web-a" },
        },
      ]),
    );
    const mesh = within(await card());
    const report = await mesh.findByText("尚未收到网络报告");
    const peer = mesh.getByText("正在等待 web-a");
    // Nothing has failed yet: drawn on its way, not as a problem, and never in the fleet's words for an agent.
    for (const badge of [report, peer]) expect(badge.closest(".dw-status")).toHaveClass("dw-tone-unknown");
    expect(mesh.queryByText("等待代理连接")).toBeNull();
  });

  it("counts the two kinds of waiting apart, with a glyph by state, in the order that needs a look first", async () => {
    onPhone();
    renderMesh(() =>
      fleet(2, [
        { serverId: "srv_j", name: "web-j", state: "not_joined" },
        { serverId: "srv_a", name: "web-a", state: "waiting_agent", reason: { code: "agent_offline" }, problem: "x" },
        {
          serverId: "srv_b",
          name: "web-b",
          state: "waiting_agent",
          reason: { code: "waiting_peer", server: "web-a" },
          problem: "y",
        },
      ]),
    );
    const counts = await within(await card()).findByRole("list", { name: "Servers by private network state" });
    expect(counts).toHaveTextContent(
      "1 with no network report yet1 waiting for another server1 not in the network yet2 running",
    );
    for (const item of within(counts).getAllByRole("listitem").slice(0, 3)) {
      expect(item.querySelector(".dw-status")).toHaveClass("dw-tone-unknown");
    }
  });
});

describe("folding", () => {
  it("folds three servers on a phone, with the toggle right after the counts, and remembers it was opened", async () => {
    onPhone();
    const view = renderMesh(() => fleet(3), { fleetSize: 3 });
    const mesh = within(await card());
    await mesh.findByRole("list", { name: "Servers by private network state" });
    expect(mesh.queryByText("web-1")).toBeNull();
    const more = mesh.getByRole("button", { name: "Show each server" });
    expect(more).toHaveAttribute("aria-expanded", "false");
    expect(document.getElementById(more.getAttribute("aria-controls") ?? "")).not.toBeNull();
    expect(more.previousElementSibling).toHaveClass("mesh-counts");
    await userEvent.setup().click(more);
    expect(mesh.getByText("web-1")).toBeVisible();
    view.unmount();

    renderMesh(() => fleet(3), { fleetSize: 3 });
    const again = within(await card());
    expect(await again.findByText("web-1")).toBeVisible();
    expect(again.getByRole("button", { name: "Show fewer" })).toHaveAttribute("aria-expanded", "true");
  });

  it("lists up to six servers on a wide screen, and folds from seven", async () => {
    const six = renderMesh(() => fleet(6));
    expect(await within(await card()).findByText("web-6")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Show each server" })).toBeNull();
    six.unmount();

    renderMesh(() => fleet(7));
    const mesh = within(await card());
    expect(await mesh.findByRole("button", { name: "Show each server" })).toBeVisible();
    expect(mesh.queryByText("web-1")).toBeNull();
  });

  it("keeps in sight under the fold every server that needs a look, with or without a fix of its own", async () => {
    const rows = [
      {
        serverId: "srv_db",
        name: "db-1",
        state: "no_path",
        blockedPeer: "web-2",
        problem: "No tested path works",
        reason: { code: "no_path" },
        action: { kind: "configure" },
      },
      {
        serverId: "srv_up",
        name: "old-1",
        state: "needs_attention",
        problem: "Update the agent to test private network paths",
        reason: { code: "agent_update" },
      },
    ];
    onPhone();
    renderMesh(() => fleet(3, rows));
    const mesh = within(await card());
    expect(await mesh.findByText("db-1")).toBeVisible();
    expect(mesh.getByText("old-1")).toBeVisible();
    expect(mesh.getByText("Needs attention")).toBeVisible();
    expect(mesh.getByRole("button", { name: "Review options" })).toBeVisible();
    expect(mesh.queryByText("web-1")).toBeNull();
    expect(mesh.getByRole("list", { name: "Servers that need attention" })).toBeVisible();
    // Reading and planning the network take the same role, so whoever sees these rows may also act on them; the rows
    // stay in sight whatever the viewer may do, as only the button asks for the plan.
  });
});

describe("the card's head", () => {
  const planned = () => ({
    change: create(ChangeSchema, { id: "chg_mesh", state: ChangeState.PLANNED, plan: meshPlan }),
  });

  it("offers Set up private network before anything is, with Options apart, and no row repeats it", async () => {
    const planServerMesh = vi.fn(planned);
    renderMesh(
      () => ({
        servers: ["a", "b"].map((name) => ({
          serverId: `srv_${name}`,
          name,
          state: "not_joined",
          action: { kind: "review_plan" },
        })),
      }),
      { changes: { planServerMesh } },
    );
    const mesh = await card();
    await within(mesh).findByText("a");
    const head = mesh.querySelector(".dw-panel-actions") as HTMLElement;
    expect(
      within(head)
        .getAllByRole("button")
        .map((b) => b.textContent),
    ).toEqual(["Set up private network", "Options"]);
    expect(mesh.querySelectorAll(".dw-btn-primary")).toHaveLength(1);
    const user = userEvent.setup();
    await user.click(within(head).getByRole("button", { name: "Set up private network" }));
    expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
    expect(planServerMesh).toHaveBeenCalledTimes(1);
  });

  it("leaves the plan to a row whose fix is that plan, as Tailscale for a pair with no path", async () => {
    renderMesh(() =>
      fleet(2, [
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
    const mesh = await card();
    await within(mesh).findByText("db-1");
    const primaries = [...mesh.querySelectorAll(".dw-btn-primary")].map((b) => b.textContent);
    expect(primaries).toEqual(["Review Tailscale plan"]);
    expect(within(mesh.querySelector(".dw-panel-actions") as HTMLElement).getByRole("button")).toHaveTextContent(
      "Configure",
    );
  });

  it("offers a waiting plan by its change once set up, and Configure alone with nothing waiting", async () => {
    const getChange = vi.fn(() => planned());
    const waiting = renderMesh(() => ({ ...fleet(2), changeId: "chg_mesh" }), { changes: { getChange } });
    let mesh = await card();
    await within(mesh).findByText("web-1");
    await userEvent.setup().click(within(mesh).getByRole("button", { name: "Review network plan" }));
    expect(await screen.findByRole("dialog", { name: "Review plan" })).toBeVisible();
    expect(getChange).toHaveBeenCalled();
    waiting.unmount();

    renderMesh(() => fleet(2));
    mesh = await card();
    await within(mesh).findByText("web-1");
    expect(within(mesh.querySelector(".dw-panel-actions") as HTMLElement).getByRole("button")).toHaveTextContent(
      "Configure",
    );
    expect(mesh.querySelector(".dw-btn-primary")).toBeNull();
  });
});

it("shows the shape of the card while it reads, and says only what it knows when it can't", async () => {
  let fail = true;
  const getServerMesh = vi.fn(() => {
    if (fail) throw new ConnectError("unavailable", Code.Unavailable);
    return fleet(2);
  });
  renderMesh(getServerMesh, { fleetSize: 8 });
  const mesh = await card();
  // Eight servers will fold: one line while it reads.
  expect(mesh.querySelectorAll(".dw-skeleton-row")).toHaveLength(1);
  expect(await within(mesh).findByText("Could not read the private network.")).toBeVisible();
  fail = false;
  await userEvent.setup().click(within(mesh).getByRole("button", { name: "Try again" }));
  expect(await within(mesh).findByText("web-1")).toBeVisible();
});

it("says what it showed may be out of date when a refresh fails", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  let calls = 0;
  const getServerMesh = vi.fn(() => {
    calls++;
    if (calls > 1) throw new ConnectError("unavailable", Code.Unavailable);
    return fleet(2);
  });
  renderMesh(getServerMesh);
  const mesh = await card();
  await within(mesh).findByText("web-1");
  // The card reads again every 10 s while the fleet has servers to set up.
  await act(() => vi.advanceTimersByTimeAsync(10_500));
  expect(
    await within(mesh).findByText("Could not refresh the private network. These states may be out of date."),
  ).toBeVisible();
  expect(within(mesh).getByText("web-1")).toBeVisible();
});

it("says a server that's down, or waiting for its agent, in the server list's word and glyph, and counts it so (#1049)", async () => {
  // On a phone three servers fold to a line of counts, which say down and waiting in the server list's words.
  onPhone();
  const watch = feed<WatchServersResponse>();
  watch.push(
    changed(aServer({ id: "srv_0", name: "web-1" })),
    changed(aServer({ id: "srv_1", name: "web-2", connection: Connection.UNREACHABLE })),
    changed(aServer({ id: "srv_2", name: "web-3", connection: Connection.PENDING })),
    snapshotComplete,
  );
  renderWithApi(
    <FleetProvider>
      <ChangeSheetProvider>
        <MeshCard showSetup fleetSize={3} />
      </ChangeSheetProvider>
    </FleetProvider>,
    {
      servers: {
        watchServers: watch.stream,
        getServerMesh: () =>
          fleet(1, [
            { serverId: "srv_1", name: "web-2", state: "waiting_agent", address: "10.111.255.2" },
            { serverId: "srv_2", name: "web-3", state: "not_joined" },
          ]),
      },
      changes: { watchChange: feed<WatchChangeResponse>().stream },
    },
  );
  const mesh = await card();
  const counts = await within(mesh).findByRole("list", { name: "Servers by private network state" });
  expect(await within(counts).findByText("1 down")).toBeVisible();
  expect(within(counts).getByText("1 down").closest(".dw-status")).toHaveClass("dw-tone-critical");
  expect(counts).not.toHaveTextContent("no network report");
  // The fold stays a line: a server that's down is the server list's to show.
  expect(within(mesh).queryByText("web-2", { selector: ".mesh-server-name" })).toBeNull();
  expect(counts).toHaveTextContent("1 waiting for its agent");
  expect(within(counts).getByText("1 waiting for its agent").closest(".dw-status")).toHaveClass("dw-tone-idle");
});

it("says a server down or waiting for its agent so in its row, as the server list does (#1049, A1 and A3)", async () => {
  const watch = feed<WatchServersResponse>();
  watch.push(
    changed(aServer({ id: "srv_0", name: "web-1" })),
    changed(aServer({ id: "srv_1", name: "web-2", connection: Connection.UNREACHABLE })),
    changed(aServer({ id: "srv_2", name: "web-3", connection: Connection.PENDING })),
    snapshotComplete,
  );
  renderWithApi(
    <FleetProvider>
      <ChangeSheetProvider>
        <MeshCard showSetup fleetSize={3} />
      </ChangeSheetProvider>
    </FleetProvider>,
    {
      servers: {
        watchServers: watch.stream,
        getServerMesh: () =>
          fleet(1, [
            { serverId: "srv_1", name: "web-2", state: "waiting_agent", address: "10.111.255.2" },
            { serverId: "srv_2", name: "web-3", state: "not_joined" },
          ]),
      },
      changes: { watchChange: feed<WatchChangeResponse>().stream },
    },
  );
  const mesh = await card();
  const waiting = (await within(mesh).findByText("web-3", { selector: ".mesh-server-name" })).closest(
    "summary",
  ) as HTMLElement;
  expect(await within(waiting).findByText("Waiting for its agent")).toBeVisible();
  expect(waiting.querySelector(".dw-tone-idle")).not.toBeNull();
  expect(waiting).not.toHaveTextContent("Not in the network yet");
  const down = (await within(mesh).findByText("web-2", { selector: ".mesh-server-name" })).closest(
    "summary",
  ) as HTMLElement;
  expect(within(down).getByText("Down")).toBeVisible();
  expect(down.querySelector(".dw-tone-critical")).not.toBeNull();
  expect(down).not.toHaveTextContent("No network report yet");
});

// The private network card lists each port path a link across servers opens, once,
// from its app's server, and each peer's round trip (ADR 0134).
describe("database paths", () => {
  it("lists each path with its app, database, port and last check, and each peer's round trip", async () => {
    const path = {
      app: "blog",
      appProject: "shop",
      appEnvironment: "production",
      appServerId: "srv_north",
      appServer: "North",
      database: "shared-db",
      databaseProject: "data",
      databaseEnvironment: "production",
      databaseServerId: "srv_south",
      databaseServer: "South",
      port: 5432,
      readers: 1,
      rttMicros: 800,
      link: "db",
    };
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_north", name: "North" })),
      changed(aServer({ id: "srv_south", name: "South" })),
      snapshotComplete,
    );
    const mesh = () =>
      fleet(0, [
        {
          serverId: "srv_north",
          name: "North",
          state: "running",
          address: "10.111.255.10",
          peers: [{ serverId: "srv_south", name: "South", running: true, rttMicros: 1200 }],
          portPaths: [path],
        },
        {
          serverId: "srv_south",
          name: "South",
          state: "running",
          address: "10.111.255.11",
          peers: [{ serverId: "srv_north", name: "North", running: true }],
          portPaths: [
            path,
            { ...path, appServerId: "srv_third", appServer: "Third", rttMicros: 0, problem: 2 },
            { ...path, appProject: "reports" },
          ],
        },
      ]);
    renderAt("/servers", { servers: { watchServers: watch.stream, getServerMesh: mesh } });
    await card();
    const paths = (await screen.findByText("Database paths")).closest("details") as HTMLElement;
    const rows = within(paths).getAllByRole("listitem");
    expect(rows).toHaveLength(3);
    expect(rows[2]).toHaveTextContent(
      "blog in reports / production on North reaches shared-db in data / production on South, port 5432",
    );
    expect(rows[0]).toHaveTextContent(
      "blog in shop / production on North reaches shared-db in data / production on South, port 5432",
    );
    expect(within(rows[0] as HTMLElement).getByRole("link", { name: "North" })).toHaveAttribute(
      "href",
      "/servers/srv_north",
    );
    expect(rows[1]).toHaveTextContent(
      "blog in shop / production on Third reaches shared-db in data / production on South, port 5432",
    );
    expect(within(rows[0] as HTMLElement).getByText("0.8 ms")).toBeVisible();
    expect(within(rows[1] as HTMLElement).getByText("No working path")).toBeVisible();
    const row = await pairRow("North", "South");
    await userEvent.setup().click(within(row).getByRole("button", { name: "North and South" }));
    const facts = row.querySelector("dl") as HTMLElement;
    expect(within(facts).getByText("Round trip").nextElementSibling).toHaveTextContent("1.2 ms");
  });

  // Each problem carries the action ADR 0134's table gives it, one step away (the review's L6).
  it("puts each problem's action beside it", async () => {
    const path = {
      app: "blog",
      appProject: "shop",
      appEnvironment: "production",
      appServerId: "srv_north",
      appServer: "North",
      database: "shared-db",
      databaseProject: "data",
      databaseEnvironment: "staging",
      databaseServerId: "srv_south",
      databaseServer: "South",
      databaseId: "svc_shared-db",
      appId: "svc_blog",
      port: 5432,
      link: "db",
    };
    const watch = feed<WatchServersResponse>();
    watch.push(
      changed(aServer({ id: "srv_north", name: "North" })),
      changed(aServer({ id: "srv_south", name: "South" })),
      snapshotComplete,
    );
    const at = (appServerId: string, appServer: string, problem: LinkReachProblem) => ({
      ...path,
      appServerId,
      appServer,
      problem,
      link: `db-${appServer}`,
    });
    const mesh = () =>
      fleet(0, [
        {
          serverId: "srv_north",
          name: "North",
          state: "running",
          address: "10.111.255.10",
          peers: [{ serverId: "srv_south", name: "South", running: true }],
          portPaths: [
            at("srv_a", "A", LinkReachProblem.NOT_ANSWERED),
            at("srv_b", "B", LinkReachProblem.REFUSED),
            at("srv_c", "C", LinkReachProblem.ADDRESS_TAKEN),
            at("srv_d", "D", LinkReachProblem.AGENT_OUTDATED),
            at("srv_e", "E", LinkReachProblem.UNREADABLE),
          ],
        },
      ]);
    renderAt("/servers", {
      servers: { watchServers: watch.stream, getServerMesh: mesh },
      services: { listServices: () => ({ services: [anApp("shared-db", "postgres:17")] }) },
    });
    await card();
    const paths = (await screen.findByText("Database paths")).closest("details") as HTMLElement;
    const row = (server: string) =>
      within(paths)
        .getAllByRole("listitem")
        .find((r) => r.textContent?.includes(`on ${server} reaches`)) as HTMLElement;
    expect(within(row("A")).getByRole("link", { name: "blog" })).toHaveAttribute("href", "/apps/svc_blog");
    expect(within(row("A")).getByRole("link", { name: "shared-db" })).toHaveAttribute(
      "href",
      "/databases/svc_shared-db",
    );
    expect(row("B").querySelector(".link-reach-warning code")).toHaveTextContent("5432");
    expect(row("A")).toHaveTextContent("shared-db in data / staging on South");
    expect(await within(row("A")).findByRole("button", { name: "Start shared-db" })).toBeEnabled();
    expect(within(row("B")).getByRole("link", { name: "Open shared-db's logs" })).toHaveAttribute(
      "href",
      "/apps/svc_shared-db/logs",
    );
    expect(within(row("C")).getByRole("button", { name: "Redeploy shared-db" })).toBeVisible();
    expect(within(row("D")).getByRole("link", { name: "Upgrade agents" })).toHaveAttribute(
      "href",
      expect.stringContaining("/fleet-actions"),
    );
    expect(row("E")).toHaveTextContent("Dockwell can't read its database connection");
    expect(within(row("E")).getByRole("link", { name: "Open blog" })).toHaveAttribute("href", "/apps/svc_blog");
    // Each action sits in a span of its own, which takes a line of its own on a phone (the re-check's R4).
    for (const server of ["A", "B", "C", "D", "E"]) {
      expect(row(server).querySelector(".mesh-port-action")).not.toBeNull();
    }
  });
});
