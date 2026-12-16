// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import {
  BuildInfoSchema,
  ChangeSchema,
  ChangeState,
  Connection,
  PlanAction,
  type PlanAgentUpgradeRequest,
  type PlanDockerUpgradeRequest,
  type PlanSshKeyRotationRequest,
  type PlanSystemServiceActionRequest,
  type Server,
  StepEffect,
  Surface,
  SystemServiceAction,
  type WatchChangeResponse,
  type WatchServersResponse,
} from "@dockwell/api";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it } from "vitest";

import { expectAccessible } from "../../test/a11y";
import { places } from "../../test/apps";
import { type Api, feed, onPhone, renderAt } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { fleetPlanError, poolWaves, splitWaves } from "./FleetActionPage";
import { agentRelease, waveSizes } from "./rollout";

const build = (version: string) => create(BuildInfoSchema, { version });
const control = aServer({ id: "srv_c", name: "control", controlServer: true, agentBuild: build("v0.9.4") });
const alpha = aServer({ id: "srv_a", name: "alpha", labels: { pool: "web" }, agentBuild: build("v0.9.3") });
const bravo = aServer({ id: "srv_b", name: "bravo", labels: { pool: "web" }, agentBuild: build("v0.9.3") });
const charlie = aServer({ id: "srv_d", name: "charlie", labels: { pool: "web" }, agentBuild: build("v0.9.4") });
const delta = aServer({ id: "srv_e", name: "delta", labels: { pool: "db" }, agentBuild: build("v0.9.3") });

function renderFleetAction(servers: Server[], url: string, extra: Partial<Api> = {}) {
  const watch = feed<WatchServersResponse>();
  watch.push(...servers.map(changed), snapshotComplete);
  return renderAt(url, {
    resources: places(),
    events: { listEvents: () => ({ events: [] }) },
    ...extra,
    servers: { watchServers: watch.stream, ...extra.servers },
  });
}

/** A planned change over alpha and bravo, in two waves, as the control plane returns it. */
function planned(summary: string) {
  const host = (scope: string) => ({ kind: "server.host", scope, name: "host" });
  const step = (scope: string) => ({
    resourceId: `res_${scope}`,
    resource: host(scope),
    action: PlanAction.UPDATE,
    effect: StepEffect.RESTART,
  });
  return create(ChangeSchema, {
    id: "chg_fleet",
    summary,
    state: ChangeState.PLANNED,
    proposedVia: Surface.PANEL,
    plan: {
      fingerprint: "1a2b3c4d5e6f708192a3b4c5d6e7f809",
      resources: ["srv_a", "srv_b"].map((s) => ({
        id: `res_${s}`,
        resource: host(s),
        action: PlanAction.UPDATE,
        servers: [s],
      })),
      servers: [
        { serverId: "srv_a", serverName: "alpha", steps: [step("srv_a")] },
        { serverId: "srv_b", serverName: "bravo", steps: [step("srv_b")] },
      ],
      rollout: {
        waves: [
          { serverIds: ["srv_a"], serverNames: ["alpha"] },
          { serverIds: ["srv_b"], serverNames: ["bravo"] },
        ],
        pause: { seconds: 300n },
      },
      notes: [
        {
          reason: "servers_unchanged",
          names: ["charlie"],
          named: true,
          message: "charlie needs nothing, so it takes no step",
        },
      ],
    },
  });
}

describe("rollout", () => {
  it("splits servers into waves as the control plane does", () => {
    expect(waveSizes(7, true, 0)).toEqual([1, 2, 2, 2]);
    expect(waveSizes(7, false, 0)).toEqual([2, 2, 2, 1]);
    expect(waveSizes(7, true, 3)).toEqual([1, 3, 3]);
    expect(waveSizes(1, true, 0)).toEqual([]);
    // The control server goes last, in a wave of its own, as the plan has it.
    expect(waveSizes(3, false, 3, true)).toEqual([2, 1]);
    expect(waveSizes(3, true, 0, true)).toEqual([1, 1, 1]);
  });

  it("upgrades agents to the control plane's version only when that's a release", () => {
    expect(agentRelease([control, alpha])).toBe("0.9.4");
    const dev = aServer({ ...control, agentBuild: build("v0.9.5-0.20261114083000-abcdef123456") });
    expect(agentRelease([dev, alpha])).toBeUndefined();
    expect(agentRelease([alpha])).toBeUndefined();
  });
});

describe("New fleet action", () => {
  it("counts each pool separately, preserving the canary and the control server", () => {
    const group = [alpha, bravo, charlie, delta, control];
    expect(poolWaves(group, false, 3, 1)).toEqual([[alpha, delta], [bravo], [charlie], [control]]);
    expect(poolWaves(group, true, 3, 2)).toEqual([[alpha], [bravo, charlie, delta], [control]]);
  });

  it.each([true, false])("offers moves only with spare placement capacity (%s)", async (canDrain) => {
    const user = userEvent.setup();
    const calls: PlanDockerUpgradeRequest[] = [];
    renderFleetAction([alpha, bravo, delta], "/fleet-actions?servers=srv_a,srv_b&action=docker", {
      docker: {
        getDockerOverview: () => ({
          serverSummaries: [alpha, bravo].map((s) => ({
            serverId: s.id,
            install: { kind: "docker-ce", version: "27.5.0", versions: ["27.5.1"], newestTested: 28 },
          })),
        }),
      },
      changes: {
        planDockerUpgrade(req) {
          calls.push(req);
          return req.checkDrain ? { canDrain } : { change: planned("Upgrade Docker") };
        },
      },
    });
    await waitFor(() => expect(calls[0]?.checkDrain).toBe(true));
    const move = { name: /Move replicas off first/ };
    if (canDrain) {
      const toggle = await screen.findByRole("switch", move);
      expect(toggle).not.toBeChecked();
      await user.click(toggle);
    } else {
      expect(screen.queryByRole("switch", move)).toBeNull();
    }
    const limit = screen.getByLabelText("Servers per pool per wave");
    expect(limit).toHaveValue("1");
    await user.clear(limit);
    expect(screen.getByRole("button", { name: "Review plan" })).toBeDisabled();
    expect(screen.getByText(/Enter at least 1 server per pool to review the plan/)).toBeVisible();
    await user.type(limit, "2");
    await user.click(screen.getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(calls.at(-1)).toMatchObject({ checkDrain: false, drain: canDrain, rollout: { perPool: 2 } }),
    );
  });

  it("explains why a requested move is unavailable and allows a plan without it", async () => {
    const user = userEvent.setup();
    renderFleetAction([alpha], "/fleet-actions?servers=srv_a&action=docker&drain=true", {
      docker: {
        getDockerOverview: () => ({
          serverSummaries: [
            {
              serverId: alpha.id,
              install: { kind: "docker-ce", version: "27.5.0", versions: ["27.5.1"], newestTested: 28 },
            },
          ],
        }),
      },
      changes: { planDockerUpgrade: () => ({ canDrain: false }) },
    });
    expect(await screen.findByText("No scheduled replica can move to a server outside this upgrade")).toBeVisible();
    const review = screen.getByRole("button", { name: "Review plan" });
    expect(review).toBeDisabled();
    await user.click(screen.getByRole("button", { name: "Plan without moving replicas" }));
    expect(review).toBeEnabled();
  });

  it("previews the pool limit for updates and Docker service restarts", async () => {
    const user = userEvent.setup();
    renderFleetAction([alpha, bravo, charlie], "/fleet-actions?selector=pool%3Aweb");
    await user.type(await screen.findByLabelText("Servers in each wave"), "2");
    const waves = screen.getByRole("list", { name: "Waves" });
    expect(within(waves).getAllByRole("listitem")).toHaveLength(3);
    await user.clear(screen.getByLabelText("Servers per pool per wave"));
    await user.type(screen.getByLabelText("Servers per pool per wave"), "2");
    expect(within(waves).getAllByRole("listitem")).toHaveLength(2);
    await user.click(screen.getByRole("radio", { name: /Act on a system service/ }));
    expect(screen.queryByLabelText("Servers per pool per wave")).toBeNull();
    await user.type(screen.getByRole("textbox", { name: "System service" }), "docker.service");
    expect(screen.getByLabelText("Servers per pool per wave")).toHaveValue("2");
  });

  it("reads package versions only for Upgrade Docker and explains unavailable servers", async () => {
    const user = userEvent.setup();
    const reads: boolean[] = [];
    renderFleetAction([control, alpha], "/fleet-actions?servers=srv_a", {
      docker: {
        getDockerOverview(req) {
          reads.push(req.upgradeVersions);
          return {
            serverSummaries: [
              {
                serverId: "srv_a",
                install: {
                  refusal:
                    "the Docker engine is static or not owned by a supported package. Install Docker from an apt repository and plan again",
                },
              },
            ],
          };
        },
      },
    });
    const action = await screen.findByRole("radio", { name: /Upgrade Docker/ });
    expect(reads).toEqual([]);
    await user.click(screen.getByRole("switch", { name: /A step fails/ }));
    await user.click(action);
    expect(screen.queryByRole("switch", { name: /A step fails/ })).not.toBeInTheDocument();
    expect(screen.getByText("On the first step that fails")).toBeInTheDocument();
    expect(await screen.findByText(/1 can't: static or unsupported install/)).toBeInTheDocument();
    expect(reads).toEqual([true]);
  });

  it("targets servers by a selector, draws the waves, and plans the action with the rollout", async () => {
    const user = userEvent.setup();
    const asked: PlanSystemServiceActionRequest[] = [];
    const change = planned("Restart nginx.service on alpha, bravo and charlie");
    const { container } = renderFleetAction(
      [control, alpha, bravo, charlie, delta],
      "/fleet-actions?selector=pool%3Aweb",
      {
        changes: {
          planSystemServiceAction: (req: PlanSystemServiceActionRequest) => {
            asked.push(req);
            return { change };
          },
          getChange: () => ({ change }),
          watchChange: feed<WatchChangeResponse>().stream,
        },
      },
    );

    const target = await screen.findByRole("region", { name: "Target" });
    expect(within(target).getByText("3 servers match")).toBeVisible();
    // A handful of servers reads by name (#800).
    const named = within(target).getByRole("list", { name: "Servers targeted" });
    expect(
      within(named)
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["Healthy: alpha", "Healthy: bravo", "Healthy: charlie"]);

    await user.click(screen.getByRole("radio", { name: /Act on a system service/ }));
    const review = screen.getByRole("button", { name: "Review plan" });
    expect(review).toBeDisabled();
    await user.type(screen.getByRole("textbox", { name: "System service" }), "nginx.service");
    // A canary, then a quarter of three rounded up: one each.
    const waves = screen.getByRole("list", { name: "Waves" });
    expect(
      within(waves)
        .getAllByRole("listitem")
        .map((w) => w.textContent),
    ).toEqual(["Wave 1alpha", "Wave 2bravo", "Wave 3charlie"]);
    await user.type(screen.getByRole("textbox", { name: "Servers in each wave" }), "2");
    await user.type(screen.getByRole("textbox", { name: "Minutes between waves" }), "5");
    await user.click(screen.getByRole("switch", { name: /A step fails/ }));
    const summary = screen.getByRole("complementary", { name: "Summary" });
    expect(summary).toHaveTextContent("3 servers in 2 waves");
    expect(summary).toHaveTextContent("Restart nginx.service");
    // Every wave names its servers (#1049, F1).
    expect(
      within(within(summary).getByRole("list"))
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["alpha", "bravo and charlie"]);
    expect(summary).toHaveTextContent("5 min between waves");
    expect(summary).toHaveTextContent("Never; fails at the end if any step did");
    await expectAccessible(container);

    await user.click(review);
    await waitFor(() => expect(asked).toHaveLength(1));
    expect(asked[0]).toMatchObject({
      selector: "pool:web",
      serverIds: [],
      name: "nginx.service",
      action: SystemServiceAction.RESTART,
      rollout: { noCanary: false, batchSize: 2, keepGoing: true, pause: { seconds: 300n } },
    });
    // The plan sheet has its steps wave by wave, with what the rollout does between them.
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(within(sheet).getByText("Steps by wave")).toBeVisible();
    expect(sheet).toHaveTextContent("2 waves, 5 min apart");
    expect(sheet).toHaveTextContent("Wave 1alpha");
    expect(sheet).toHaveTextContent("Wave 2bravo");
    expect(sheet).toHaveTextContent("charlie needs nothing, so it takes no step");
  });

  it("asks which updates inside its card, says it one way, and lists the fleet actions run lately", async () => {
    const user = userEvent.setup();
    const fleet = (id: string, summary: string, state: ChangeState) =>
      create(ChangeSchema, {
        id,
        summary,
        plan: planned(summary).plan,
        state,
        appliedBy: { name: "Mira Chen" },
        applyTime: { seconds: 1_763_000_000n },
      });
    renderFleetAction([control, alpha, bravo], "/fleet-actions?new=true", {
      changes: {
        // The control plane picks the fleet actions that started, as the box asks it to (ADR 0130).
        listChanges: (req: { fleetActions: boolean; started: boolean; pageSize: number }) =>
          req.fleetActions && req.started && req.pageSize === 5
            ? {
                changes: [
                  fleet("chg_1", "Reboot alpha and bravo", ChangeState.APPLIED),
                  fleet("chg_4", "Upgrade the agents", ChangeState.FAILED),
                ],
              }
            : { changes: [] },
      },
    });
    const card = (await screen.findByRole("radio", { name: /Apply OS updates/ })).closest(".fleet-action-card");
    expect(card).not.toBeNull();
    const which = within(card as HTMLElement).getByRole("radiogroup", { name: "Which updates" });
    await user.click(within(which).getByRole("radio", { name: "Every update" }));
    expect(screen.getByRole("complementary", { name: "Summary" })).toHaveTextContent("Apply every OS update");
    // Another action picked, the choice goes with its card.
    await user.click(screen.getByRole("radio", { name: /Reboot servers/ }));
    expect(screen.queryByRole("radiogroup", { name: "Which updates" })).toBeNull();

    const recent = await screen.findByRole("region", { name: "Recent fleet actions" });
    const items = within(recent).getAllByRole("listitem");
    expect(items.map((li) => li.querySelector(".fleet-recent-summary")?.textContent)).toEqual([
      "Reboot alpha and bravo",
      "Upgrade the agents",
    ]);
    expect(items[0]).toHaveTextContent("Mira Chen · 2 servers");
    expect(items[1]).toHaveTextContent("failed");
    expect(within(recent).getByRole("link", { name: "Reboot alpha and bravo" })).toHaveAttribute(
      "href",
      "/changes/chg_1",
    );
  });

  it("asks the control plane for the fleet actions alone, in one read (#1049)", async () => {
    const asked: { fleetActions: boolean; pageToken: string }[] = [];
    renderFleetAction([control, alpha, bravo], "/fleet-actions?new=true", {
      changes: {
        listChanges: (req: { fleetActions: boolean; pageToken: string }) => {
          asked.push(req);
          return {
            changes: [
              create(ChangeSchema, {
                id: "chg_old",
                summary: "Reboot alpha and bravo",
                plan: planned("Reboot alpha and bravo").plan,
                state: ChangeState.APPLIED,
              }),
            ],
            nextPageToken: "p2",
          };
        },
      },
    });
    const recent = await screen.findByRole("region", { name: "Recent fleet actions" });
    expect(within(recent).getByRole("link", { name: "Reboot alpha and bravo" })).toBeVisible();
    expect(within(recent).getByRole("link", { name: "All fleet actions" })).toHaveAttribute("href", "/fleet-actions");
    // The command bar's reads are its own.
    expect(asked.filter((r) => r.fleetActions)).toHaveLength(1);
  });

  it("reads its recent actions once for a few minutes, not again on a remount (#858's N3)", async () => {
    const asked: boolean[] = [];
    const { router } = renderFleetAction([control, alpha, bravo], "/fleet-actions?new=true", {
      changes: {
        listChanges: (req: { fleetActions: boolean }) => {
          asked.push(req.fleetActions);
          return {
            changes: [
              create(ChangeSchema, {
                id: "chg_1",
                summary: "Reboot alpha and bravo",
                plan: planned("Reboot alpha and bravo").plan,
                state: ChangeState.APPLIED,
              }),
            ],
          };
        },
      },
    });
    await screen.findByRole("region", { name: "Recent fleet actions" });
    await router.navigate({ to: "/servers" });
    await router.navigate({ to: "/fleet-actions", search: { new: true } });
    await screen.findByRole("region", { name: "Recent fleet actions" });
    // The command bar's reads are its own.
    expect(asked.filter(Boolean)).toHaveLength(1);
  });

  it("matches nothing while the selector has a term it can't read", async () => {
    renderFleetAction([control, alpha, bravo], "/fleet-actions?selector=pool%3Aweb+bad%21term");
    expect(await screen.findByText("No server matches while the selector has a term it can't read")).toBeVisible();
    expect(screen.getByRole("button", { name: "Review plan" })).toBeDisabled();
  });

  it("takes the servers picked on Servers, and says what an upgrade leaves out", async () => {
    const user = userEvent.setup();
    const asked: PlanAgentUpgradeRequest[] = [];
    const away = aServer({ ...delta, connection: Connection.UNREACHABLE });
    const change = planned("Upgrade the agents on alpha and bravo to 0.9.4");
    renderFleetAction([control, alpha, bravo, charlie, away], "/fleet-actions?servers=srv_a,srv_b,srv_c,srv_d,srv_e", {
      changes: {
        planAgentUpgrade: (req: PlanAgentUpgradeRequest) => {
          asked.push(req);
          return { change };
        },
        getChange: () => ({ change }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    expect(await screen.findByText("5 servers picked")).toBeVisible();
    await user.click(screen.getByRole("radio", { name: /Upgrade the agent/ }));
    const target = screen.getByRole("region", { name: "Target" });
    expect(target).toHaveTextContent("delta is down, so it isn't in this change");
    expect(target).toHaveTextContent("control is the control server, which upgrades by the install script on it");
    expect(target).toHaveTextContent("charlie runs 0.9.4 already");
    expect(screen.getByRole("complementary", { name: "Summary" })).toHaveTextContent("2 servers in 2 waves");
    await user.click(screen.getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(asked).toHaveLength(1));
    expect(asked[0]).toMatchObject({ serverIds: ["srv_a", "srv_b", "srv_c", "srv_d", "srv_e"], selector: "" });

    // A selector instead.
    await user.click(screen.getByRole("button", { name: "Pick by labels instead" }));
    expect(await screen.findByRole("combobox", { name: "Add a label to the selector" })).toBeVisible();
  });

  it("offers no agent upgrade from a development build", async () => {
    const dev = aServer({ ...control, agentBuild: build("v0.9.5-0.20261114083000-abcdef123456") });
    renderFleetAction([dev, alpha, bravo], "/fleet-actions?new=true");
    const upgrade = await screen.findByRole("radio", { name: /Upgrade the agent/ });
    expect(upgrade).toBeDisabled();
    expect(
      screen.getByText("The control plane is a development build, so it has no release to upgrade agents to"),
    ).toBeVisible();
  });
});

describe("New fleet action, as Upgrade agent opens it (#1049)", () => {
  const down = aServer({ ...bravo, connection: Connection.UNREACHABLE });

  it("starts with the action the link names, the picked servers by name, and what it leaves out with why", async () => {
    renderFleetAction([control, alpha, down, delta], "/fleet-actions?servers=srv_e,srv_b,srv_a&action=upgrade");

    expect(await screen.findByRole("radio", { name: /Upgrade the agent/ })).toBeChecked();
    const summary = screen.getByRole("complementary", { name: "Summary" });
    // By name, not by pick order, and only the servers the plan takes; bravo is said apart, in Servers' word.
    expect(summary).toHaveTextContent("Targetalpha, delta");
    expect(summary).toHaveTextContent("bravo left out: down");
    expect(summary).toHaveTextContent("Upgrade the agent to 0.9.4");
  });

  it("says a plan's refusal in words, with the server's name and never its ID or resource kind", async () => {
    const user = userEvent.setup();
    renderFleetAction([control, alpha], "/fleet-actions?servers=srv_a&action=upgrade", {
      changes: {
        planAgentUpgrade: () => {
          throw new ConnectError(
            "can't plan on alpha: can't plan server.host host in srv_a: the package manager is busy",
            Code.FailedPrecondition,
          );
        },
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    await user.click(await screen.findByRole("button", { name: "Review plan" }));
    const sheet = await screen.findByRole("dialog");
    expect(
      await within(sheet).findByText(/Can't plan the agent's upgrade on alpha: the package manager is busy/),
    ).toBeVisible();
    expect(sheet).not.toHaveTextContent("srv_a");
    expect(sheet).not.toHaveTextContent("server.host");
  });

  it("offers the system services every targeted server has, and takes any other name typed", async () => {
    const user = userEvent.setup();
    const lists: Record<string, string[]> = {
      srv_a: ["cron.service", "nginx.service", "ssh.service"],
      srv_e: ["nginx.service", "postgresql.service", "ssh.service"],
    };
    renderFleetAction([control, alpha, delta], "/fleet-actions?servers=srv_a,srv_e", {
      servers: {
        watchSystemServices: async function* (req: { serverId: string }) {
          yield { list: { services: (lists[req.serverId] ?? []).map((name) => ({ name })) } };
        },
      },
    });
    await user.click(await screen.findByRole("radio", { name: /Act on a system service/ }));
    const field = screen.getByRole("combobox", { name: "System service" });
    await waitFor(() => expect(field).toHaveAttribute("list"));
    const options = [...(document.getElementById(field.getAttribute("list") ?? "")?.querySelectorAll("option") ?? [])];
    expect(options.map((o) => o.value)).toEqual(["nginx.service", "ssh.service"]);
    await user.type(field, "redis.service");
    expect(screen.getByRole("complementary", { name: "Summary" })).toHaveTextContent("Restart redis.service");
  });

  it("keeps Review plan in reach on a phone, in a foot of its own", async () => {
    onPhone();
    renderFleetAction([control, alpha, bravo], "/fleet-actions?servers=srv_a,srv_b");
    const foot = (await screen.findByRole("button", { name: "Review plan" })).closest(".fleet-action-foot");
    expect(foot).not.toBeNull();
    expect(screen.getAllByRole("button", { name: "Review plan" })).toHaveLength(1);
  });
});

describe("fleetPlanError", () => {
  it("words a server's refusal with what was planned and the server's name, and leaves any other error be", () => {
    const err = fleetPlanError(
      new ConnectError("can't plan on web-2: can't plan server.host host in srv_01ABC: apt is locked", Code.Internal),
      "OS updates",
    ) as ConnectError;
    expect(err.rawMessage).toBe("Can't plan OS updates on web-2: apt is locked");
    expect(err.code).toBe(Code.Internal);
    const other = new ConnectError("permission denied", Code.PermissionDenied);
    expect(fleetPlanError(other, "OS updates")).toBe(other);
  });

  it("splits the servers into the waves the rollout has, in order", () => {
    expect(splitWaves([alpha, bravo, charlie], [1, 2]).map((w) => w.map((s) => s.name))).toEqual([
      ["alpha"],
      ["bravo", "charlie"],
    ]);
    expect(splitWaves([alpha], []).map((w) => w.map((s) => s.name))).toEqual([["alpha"]]);
  });
});

describe("New fleet action, in the fleet's words (#1049's review)", () => {
  it("says a picked server down, or waiting for its agent, apart, as every fleet screen does (M3)", async () => {
    const waiting = aServer({ ...bravo, connection: Connection.PENDING });
    const away = aServer({ ...delta, connection: Connection.UNREACHABLE });
    renderFleetAction([control, alpha, waiting, away], "/fleet-actions?servers=srv_a,srv_b,srv_e");
    const target = await screen.findByRole("region", { name: "Target" });
    expect(await within(target).findByText("delta is down, so it isn't in this change")).toBeVisible();
    expect(within(target).getByText("bravo is waiting for its agent, so it isn't in this change")).toBeVisible();
    const summary = screen.getByRole("complementary", { name: "Summary" });
    expect(summary).toHaveTextContent("bravo left out: waiting for its agent");
    expect(summary).toHaveTextContent("delta left out: down");
  });

  it("says every server has a service only once it read every one (L4)", async () => {
    const user = userEvent.setup();
    const many = Array.from({ length: 5 }, (_, i) =>
      aServer({ id: `srv_m${i}`, name: `m-${i}`, agentBuild: build("v0.9.3") }),
    );
    renderFleetAction([control, ...many], `/fleet-actions?servers=${many.map((s) => s.id).join(",")}`, {
      servers: {
        watchSystemServices: async function* () {
          yield { list: { services: [{ name: "nginx.service" }] } };
        },
      },
    });
    await user.click(await screen.findByRole("radio", { name: /Act on a system service/ }));
    expect(await screen.findByText("Pick a service these servers run, or type another")).toBeVisible();
    expect(screen.queryByText(/every server here has/)).toBeNull();
  });
});

it("keeps eligible SSH accounts available if one server cannot list keys and requires a removal canary", async () => {
  const user = userEvent.setup();
  const calls: PlanSshKeyRotationRequest[] = [];
  renderFleetAction(
    [alpha, bravo, charlie],
    "/fleet-actions?servers=srv_a,srv_b,srv_d&action=ssh&remove=old&keep=kept&noCanary=true",
    {
      firewall: {
        listServerSshKeys(req) {
          if (req.serverId === "srv_d") throw new ConnectError("offline", Code.Unavailable);
          return req.account
            ? {
                keys: [
                  { fingerprint: "old", comment: "old laptop" },
                  { fingerprint: "kept", comment: "current laptop" },
                ],
              }
            : { accounts: req.serverId === "srv_a" ? ["root", "deploy", "other"] : ["root", "deploy"] };
        },
      },
      changes: {
        planSshKeyRotation(req) {
          calls.push(req);
          return { change: planned("Remove an SSH key") };
        },
      },
    },
  );
  await screen.findByRole("option", { name: /deploy.*on 2 of 3/ });
  expect(screen.getByRole("combobox", { name: "Account" })).toHaveValue("deploy");
  expect(await screen.findByRole("option", { name: /old laptop.*on 2 of 3/ })).toBeInTheDocument();
  expect(screen.queryByRole("switch", { name: "One server first, on its own" })).toBeNull();
  expect(screen.queryByRole("switch", { name: "Verify password sign-in instead" })).toBeNull();
  await user.click(screen.getByRole("button", { name: "Review plan" }));
  await waitFor(() =>
    expect(calls[0]).toMatchObject({ account: "deploy", remove: "old", keep: "kept", rollout: { noCanary: false } }),
  );
});
