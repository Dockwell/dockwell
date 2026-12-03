// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  ChangeSchema,
  ChangeState,
  Connection,
  PlanAction,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { act, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { openHowItWorks } from "../../test/changes";
import { feed, onPhone, renderWithApi } from "../../test/render";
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

it.each([false, true])("folds fallback rows and explains the pair after disclosure (phone %s)", async (phone) => {
  if (phone) onPhone();
  renderMesh(() =>
    fleet(10, [
      {
        serverId: "srv_north",
        name: "North",
        state: "running",
        peers: [
          {
            serverId: "srv_south",
            name: "South",
            path: "tailscale",
            running: true,
            previousPath: "public_ipv4",
            switchReason: "active_path_failed",
            switchedAt: { seconds: 1764662400n, nanos: 0 },
            fallbackPaths: ["public_ipv4", "public_ipv6", "relay"],
            pathMtu: 1220,
          },
        ],
      },
    ]),
  );
  const mesh = within(await card());
  expect(await mesh.findByText("1 using a fallback")).toBeVisible();
  expect(mesh.queryByText("North")).toBeNull();
  const user = userEvent.setup();
  await user.click(mesh.getByRole("button", { name: /show.*server/i }));
  await user.click(await mesh.findByText("North"));
  expect(await mesh.findByText(/Using Tailscale\. Public IPv4 was down at/)).toBeVisible();
  expect(mesh.getByText(/Measured alternatives/)).toHaveTextContent("Public IPv4 · Public IPv6 · Dockwell relay");
  expect(mesh.getByText("1220")).toBeVisible();
});

it("opens a review for the pair and measured path named by the switch action", async () => {
  const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
  const planServerMesh = vi.fn((_request: { pathSwitch?: typeof pathSwitch }) => ({
    change: create(ChangeSchema, { id: "chg_mesh", state: ChangeState.PLANNED, plan: meshPlan }),
  }));
  renderMesh(
    () =>
      fleet(0, [
        {
          serverId: "srv_north",
          name: "North",
          state: "running",
          peers: [{ serverId: "srv_south", name: "South", path: "tailscale", running: true, pathSwitch }],
        },
      ]),
    { changes: { planServerMesh } },
  );
  const user = userEvent.setup();
  await user.click(await screen.findByText("North"));
  expect(
    await screen.findByText("Public IPv4 passed its checks. Working paths change only after review."),
  ).toBeVisible();
  await user.click(screen.getByRole("button", { name: "Switch to Public IPv4" }));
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
  ["zh-CN", "recovery_scheduled", "公网 IPv4已通过检测。Dockwell 先在影子隧道上验证，然后自动切换。"],
  ["zh-CN", "recovery_exclusive", "自动切换需要一个其他对端都不使用的地址。请审核切换来完成。"],
] as const)("says in %s why a measured switch is %s", async (locale, code, message) => {
  await activateLocale(locale);
  const pathSwitch = { firstServerId: "srv_north", secondServerId: "srv_south", kind: "public_ipv4" };
  renderMesh(() =>
    fleet(0, [
      {
        serverId: "srv_north",
        name: "North",
        state: "running",
        peers: [
          {
            serverId: "srv_south",
            name: "South",
            path: "tailscale",
            running: true,
            pathSwitch,
            switchReviewReason: { code },
          },
        ],
      },
    ]),
  );
  const user = userEvent.setup();
  await user.click(await screen.findByText("North"));
  expect(await screen.findByText(message)).toBeVisible();
});

it.each([
  ["en", "preferred_path_returned", /Returned to Public IPv4 on its own at .+\./],
  ["en", "relay_endpoint_returned", /Moved to a faster relay address on its own at .+\./],
  ["zh-CN", "preferred_path_returned", /已于 .+ 自动切回公网 IPv4。/],
  ["zh-CN", "relay_endpoint_returned", /已于 .+ 自动切换到更快的中继地址。/],
] as const)("shows in %s an automatic %s", async (locale, switchReason, message) => {
  await activateLocale(locale);
  renderMesh(() =>
    fleet(0, [
      {
        serverId: "srv_north",
        name: "North",
        state: "running",
        peers: [
          {
            serverId: "srv_south",
            name: "South",
            path: switchReason === "relay_endpoint_returned" ? "relay" : "public_ipv4",
            running: true,
            previousPath: switchReason === "relay_endpoint_returned" ? "relay" : "tailscale",
            switchReason,
            switchState: "returned",
            switchedAt: { seconds: 1764662400n, nanos: 0 },
          },
        ],
      },
    ]),
  );
  const user = userEvent.setup();
  await user.click(await screen.findByText("North"));
  expect(await screen.findByText(message)).toBeVisible();
});

it.each([
  ["en", "reviewed", /Switched to the reviewed relay address at .+\./],
  ["en", "confirmed", /Confirmed .+ at full packet size after switching at .+\./],
  ["en", "restored", /Restored .+ at .+\./],
  ["zh-CN", "reviewed", /已于 .+ 切换到已审核的中继地址。/],
  ["zh-CN", "confirmed", /已于 .+ 切换到 .+，并通过了完整包大小的检查。/],
  ["zh-CN", "restored", /已于 .+ 恢复 .+。/],
] as const)("shows the relay address move in %s when %s", async (locale, switchState, message) => {
  await activateLocale(locale);
  renderMesh(() =>
    fleet(2, [
      {
        serverId: "srv_a",
        name: "North",
        state: "running",
        peers: [
          {
            serverId: "srv_b",
            name: "South",
            path: "relay",
            relayServer: "Relay",
            running: true,
            switchReason: "relay_endpoint_changed",
            switchState,
            switchedAt: { seconds: 1764662400n, nanos: 0 },
          },
        ],
      },
    ]),
  );
  const mesh = within(await card());
  await userEvent.click(await mesh.findByText("North"));
  expect(await mesh.findByText(message)).toBeVisible();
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
