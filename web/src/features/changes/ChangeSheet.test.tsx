// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { DurationSchema, type Timestamp, timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError, type HandlerContext } from "@connectrpc/connect";
import {
  type ApplyChangeRequest,
  BackupMethod,
  CertificateState,
  type Change,
  ChangeElsewhereSchema,
  ChangeState,
  DatabaseDumpSchema,
  DnsMoveDetailCode,
  DomainCheckSchema,
  DomainCheckState,
  DroppedMountSchema,
  FieldChangeSchema,
  FieldOp,
  HostAccessKind,
  HostAccessSchema,
  IngressChange,
  IngressEffectSchema,
  IntentKind,
  IntentSchema,
  PlanAction,
  PlanNoteSchema,
  PlannedResourceSchema,
  PlanStepSchema,
  PlanSummarySchema,
  type PortMappingSchema,
  ProviderAction,
  ResourceRefSchema,
  RestorePlanSchema,
  Role,
  RolloutPlanSchema,
  RouteAnswersSchema,
  RouteGoesSchema,
  RouteMoveSchema,
  RouteReach,
  RouteRedirectsSchema,
  ServerPlanSchema,
  ServerPortCheckSchema,
  type ServiceInfoSchema,
  StepEffect,
  StepProgressSchema,
  StepState,
  VisitorsFind,
  type WatchChangeResponse,
  WatchChangeResponseSchema,
} from "@dockwell/api";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { act, cleanup, fireEvent, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { StrictMode, useEffect } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { expectAccessible } from "../../test/a11y";
import { authState, mira } from "../../test/auth";
import { applied, moved, openHowItWorks, shopPlanned, watched, webPlanned } from "../../test/changes";
import {
  type Api,
  type CacheOptions,
  feed,
  onPhone,
  quietWatch,
  renderAt,
  renderWithApi,
  untilAborted,
} from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { ChangeSheetProvider, type Opening, useChangeSheet } from "./ChangeSheet";
import { PlanSteps } from "./PlanSteps";

function Opener({ opening }: { opening: Opening }) {
  const { open } = useChangeSheet();
  useEffect(() => open(opening), [open, opening]);
  return null;
}

function renderSheet(opening: Opening, api: Api, cache?: CacheOptions) {
  return renderWithApi(
    <ChangeSheetProvider>
      <Opener opening={opening} />
    </ChangeSheetProvider>,
    api,
    cache,
  );
}

const proposeWeb: Opening = {
  kind: "propose",
  summary: "Update web",
  edits: [{ resource: { name: "web" }, spec: { kind: { case: "container", value: { image: "nginx:1.28" } } } }],
};

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("the plan sheet", () => {
  it("states a metrics drain's series and what its servers send", async () => {
    const planned = shopPlanned();
    if (!planned.plan) throw new Error("missing plan");
    const resource = { kind: "drain", scope: "org_acme", name: "fleet" };
    planned.plan.resources = [create(PlannedResourceSchema, { resource, action: PlanAction.CREATE, id: "drn_fleet" })];
    planned.plan.notes = [
      create(PlanNoteSchema, {
        resource,
        reason: "drain_service",
        names: ["shop", "production", "web", "east"],
        serverIds: ["srv_a"],
      }),
      create(PlanNoteSchema, {
        resource,
        reason: "drain_service",
        names: ["blog", "production", "site", "west"],
        serverIds: ["srv_b"],
      }),
      create(PlanNoteSchema, { resource, reason: "drain_limits", names: ["otel.example.com", "1048576", "both"] }),
      create(PlanNoteSchema, { resource, reason: "drain_series", names: ["738", "3", "418", "320"] }),
      create(PlanNoteSchema, { resource, reason: "drain_custom_metrics", names: ["738"] }),
      create(PlanNoteSchema, { resource, reason: "drain_best_effort" }),
    ];
    renderSheet(
      { kind: "propose", summary: "Send metrics", edits: [] },
      { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText("2 servers send logs and metrics · nothing goes down")).toBeVisible();
    expect(within(sheet).getByText("Send logs and metrics to otel.example.com")).toBeVisible();
    expect(within(sheet).getByText("About 740 series from 3 servers: 420 for hosts, 320 for apps.")).toBeVisible();
    // Datadog's bill, and syslog's best effort (ADR 0141 slice 3).
    expect(within(sheet).getByText("Datadog bills these as about 740 custom metrics.")).toBeVisible();
    expect(within(sheet).getByText("Syslog has no receipt.")).toBeVisible();
    expect(within(sheet).getByText(/Lines in flight when the connection drops can be lost\./)).toBeVisible();
  });

  it("counts drain servers by ID and presents service and server names as text", async () => {
    const planned = shopPlanned();
    if (!planned.plan) throw new Error("missing plan");
    const resource = { kind: "drain", scope: "prj_shop", name: "logs" };
    planned.plan.resources = [create(PlannedResourceSchema, { resource, action: PlanAction.UPDATE, id: "drn_shop" })];
    planned.plan.notes = [
      create(PlanNoteSchema, {
        resource,
        reason: "drain_stop",
        names: ["shop", "production", "web", "east", "east", "", ""],
        serverIds: ["srv_a", "srv_b", "srv_c", "srv_d"],
      }),
      create(PlanNoteSchema, {
        resource,
        reason: "drain_stop",
        names: ["shop", "production", "worker", "east"],
        serverIds: ["srv_b"],
      }),
    ];
    renderSheet(
      { kind: "propose", summary: "Narrow logs", edits: [] },
      { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText("4 servers stop sending logs · nothing goes down")).toBeVisible();
    for (const value of ["shop / production / web", "east, east, a removed server, a removed server"]) {
      expect(within(sheet).getByText(value).closest("code")).toBeNull();
    }
    expect(sheet).not.toHaveTextContent("srv_");
  });

  it("discloses the forwarding limit while reviewing a ufw takeover", async () => {
    const planned = webPlanned();
    if (!planned.plan) throw new Error("webPlanned has no plan");
    planned.plan.notes = [
      create(PlanNoteSchema, {
        reason: "ufw_takeover",
        message:
          "Disable ufw after the replacement loads. Forwarding for Podman, LXD or libvirt installed later stays blocked.",
      }),
    ];
    renderSheet(proposeWeb, { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(
      within(sheet).getAllByText(/Forwarding for Podman, LXD or libvirt installed later stays blocked/),
    ).toHaveLength(1);
    expect(sheet).not.toHaveTextContent("Disable ufw after the replacement loads.");
  });

  it("says a link takes its database's private name and the app waits for its path (ADR 0134)", async () => {
    const notes = [
      create(PlanNoteSchema, {
        reason: "link_apart",
        names: ["blog", "web-1", "shared-db", "db", "shared-db.production.data.dockwell.internal"],
        message: "blog runs on web-1, where shared-db doesn't, so its link db takes shared-db's private name",
      }),
      create(PlanNoteSchema, {
        reason: "port_path_wait",
        names: ["blog", "web-1", "db"],
        message:
          "blog starts on web-1 once the private network holds the path of its link db at both ends. One that doesn't reach its database within 30 s of starting fails its step, and the change rolls back",
      }),
    ];
    const show = async () => {
      const planned = webPlanned();
      if (!planned.plan) throw new Error("webPlanned has no plan");
      planned.plan.notes = notes;
      renderSheet(proposeWeb, { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } });
      return screen.findByRole("dialog", { name: /plan|计划/i });
    };
    let sheet = await show();
    await within(sheet).findByText(
      "blog runs on web-1, where shared-db doesn't, so its link db takes shared-db's private name",
    );
    expect(sheet).toHaveTextContent(
      "shared-db.production.data.dockwell.internal, which every server answers. blog restarts with it.",
    );
    expect(sheet).toHaveTextContent(
      "blog starts on web-1 once the private network holds the path of its link db at both ends",
    );
    expect(sheet).toHaveTextContent(
      "If it doesn't reach its database within 30 s of starting, its step fails and the change rolls back.",
    );
    cleanup();
    await activateLocale("zh-CN");
    try {
      sheet = await show();
      await within(sheet).findByText(
        "blog 运行在 web-1 上，而 shared-db 不在那里，所以它的连接 db 改用 shared-db 的私有名称",
      );
      expect(sheet).toHaveTextContent("等私有网络在两端都打通其连接 db 的路径后，blog 才在 web-1 上启动");
    } finally {
      await activateLocale("en");
    }
  });

  it("says where a new database beside an app on several servers runs, and why (ADR 0134)", async () => {
    const planned = webPlanned();
    if (!planned.plan) throw new Error("webPlanned has no plan");
    planned.plan.notes = [
      create(PlanNoteSchema, {
        reason: "catalog_need_server",
        names: ["db", "web-1", "Blog", "vps-2", "load", String(3 * 1024 ** 3), "41", "80"],
        message: "db runs on web-1 alone",
      }),
      create(PlanNoteSchema, {
        reason: "catalog_need_server",
        names: ["cache", "vps-2", "Blog", "web-1", "picked"],
        message: "cache runs on vps-2 alone, as picked",
      }),
      create(PlanNoteSchema, {
        reason: "catalog_need_server",
        names: ["queue", "web-1", "Blog", "vps-2", "unknown", "fewest"],
        message: "queue runs on web-1 alone",
      }),
    ];
    renderSheet(proposeWeb, { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    await within(sheet).findByText(
      "db runs on web-1 alone: the most free memory of Blog's servers, 3 GB (41%), and 80% CPU free",
    );
    expect(sheet).toHaveTextContent("Blog on vps-2 reaches it by its private name.");
    expect(sheet).toHaveTextContent(
      "queue runs on web-1 alone: no server of Blog's has said its load yet, so it takes the one running the fewest services",
    );
    expect(sheet).toHaveTextContent(
      "cache runs on vps-2 alone, as picked. Blog on web-1 reaches it by its private name.",
    );
  });

  it("says a new PostgreSQL's reader whose agent is too old to check it starts unchecked (the check's C4)", async () => {
    const planned = webPlanned();
    if (!planned.plan) throw new Error("webPlanned has no plan");
    planned.plan.notes = [
      create(PlanNoteSchema, {
        reason: "link_unchecked_agent",
        names: ["app", "vps-2", "db", "srv_vps"],
        message: "The agent on vps-2 is too old to check whether app reaches db",
      }),
    ];
    renderSheet(proposeWeb, { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    await within(sheet).findByText("vps-2's agent is too old to check whether app reaches db");
    expect(sheet).toHaveTextContent("app starts there without waiting for its name.");
  });

  it("says what moving a link's ends together, apart or off a compromised server does (the review's H2, M5, L6)", async () => {
    const planned = webPlanned();
    if (!planned.plan) throw new Error("webPlanned has no plan");
    planned.plan.notes = [
      create(PlanNoteSchema, {
        reason: "link_together",
        names: ["blog", "vps-2", "shared-db", "db-link"],
        message: "blog runs on vps-2 beside shared-db, so it reaches shared-db there on the link network db-link",
      }),
      create(PlanNoteSchema, {
        reason: "link_taken_on",
        names: ["web-1", "blog", "shared-db", "blog", "svc_blog"],
        message: "web-1 held the password blog signs in to shared-db with",
      }),
      create(PlanNoteSchema, {
        reason: "link_new_password",
        names: ["web-1", "shop", "maria", "shop", "stays"],
        message: "web-1 held the password shop signs in to maria with",
      }),
      create(PlanNoteSchema, {
        reason: "link_cut",
        names: ["vps-2", "blog", "shared-db", "database", "svc_shared-db", "svc_blog"],
        message: "Removing vps-2 cuts the link of blog to shared-db, which runs there",
      }),
    ];
    // In a router, as the panel opens it: the link_cut note's ways out are links.
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <Opener opening={proposeWeb} />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {
      changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    await within(sheet).findByText(
      "blog runs on vps-2 beside shared-db, so it reaches it there on the link network db-link",
    );
    expect(sheet).toHaveTextContent("blog's password on shared-db stays as blog set it, though web-1 held it");
    expect(sheet).toHaveTextContent("Change it in blog first, then in its secret.");
    expect(within(sheet).getByRole("link", { name: "in its secret" })).toHaveAttribute(
      "href",
      "/apps/svc_blog/environment",
    );
    expect(sheet).toHaveTextContent(
      "shop gets a new password on maria, and the sessions it has open keep running until they close",
    );
    expect(sheet).toHaveTextContent("Restarting maria ends the open sessions.");
    expect(within(sheet).getByRole("link", { name: "Move shared-db" })).toHaveAttribute(
      "href",
      "/apps/svc_shared-db?add=move",
    );
    expect(within(sheet).getByRole("link", { name: "Use another database" })).toHaveAttribute("href", "/apps/svc_blog");
  });

  it("names the later firewall rules affected by restoring ufw", async () => {
    const planned = webPlanned();
    if (!planned.plan) throw new Error("webPlanned has no plan");
    planned.plan.notes = [
      create(PlanNoteSchema, {
        reason: "ufw_restore",
        message: "Enable ufw before removing the rules the takeover added",
      }),
      create(PlanNoteSchema, {
        reason: "ufw_restore_traffic",
        names: ["agents", "home"],
        message: "Rules agents, home allow traffic that ufw will block after it is restored.",
      }),
    ];
    renderSheet(proposeWeb, { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    await within(sheet).findByText("Rules agents and home allow traffic that ufw will block after it is restored.");
    expect(within(sheet).getByText("Enable ufw before removing the imported rules")).toBeVisible();
    expect(sheet).not.toHaveTextContent("rules the takeover added");
    expect(sheet).not.toHaveTextContent("agents, home");
  });

  it("localizes the ufw plan diff, Keep step, and rule names in Chinese", async () => {
    await activateLocale("zh-CN");
    try {
      const planned = webPlanned();
      if (!planned.plan) throw new Error("webPlanned has no plan");
      const policy = { kind: "firewall.policy", name: "default", scope: "srv_1" };
      planned.plan.resources = [
        create(PlannedResourceSchema, {
          resource: policy,
          action: PlanAction.UPDATE,
          changes: [{ path: "deny_everything_else", op: FieldOp.MODIFIED, from: "false", to: "true" }],
        }),
      ];
      planned.plan.servers = [
        create(ServerPlanSchema, {
          serverId: "srv_1",
          serverName: "hz-1",
          steps: [{ resource: policy, action: PlanAction.UPDATE, changes: [{ path: "ufw_evidence", to: "verified" }] }],
        }),
      ];
      planned.plan.notes = [
        create(PlanNoteSchema, { reason: "ufw_takeover", message: "Disable ufw after the replacement loads" }),
      ];
      const undo = webPlanned();
      if (!undo.plan) throw new Error("webPlanned has no plan");
      undo.plan.notes = [
        create(PlanNoteSchema, {
          reason: "ufw_restore",
          message: "Enable ufw before removing the rules the takeover added",
        }),
        create(PlanNoteSchema, {
          reason: "ufw_restore_traffic",
          message: "Rules agents, home allow traffic that ufw will block after it is restored.",
          names: ["agents", "home"],
        }),
      ];
      const takeoverSheet = renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch },
      });
      const sheet = await screen.findByRole("dialog", { name: "审查计划" });
      expect(sheet).toHaveTextContent("防火墙策略");
      expect(sheet).toHaveTextContent("拒绝其他一切流量");
      expect(sheet).toHaveTextContent("选择“保留”后停用 ufw");
      expect(sheet).not.toHaveTextContent(/firewall policy|deny everything else|Disable ufw after/);
      takeoverSheet.unmount();

      renderSheet(
        { kind: "undo", id: planned.id },
        { changes: { undoChange: () => ({ change: undo }), watchChange: quietWatch } },
      );
      const undoSheet = await screen.findByRole("dialog", { name: "审查计划" });
      expect(undoSheet).toHaveTextContent("先启用 ufw，再移除导入的规则");
      expect(undoSheet).toHaveTextContent("恢复 ufw 后，规则 agents 和 home 当前放行的部分流量会被阻止。");
      expect(undoSheet).not.toHaveTextContent(/Enable ufw before|Rules agents/);
    } finally {
      await activateLocale("en");
    }
  });

  it("spaces words between rule names and keeps the locale's list punctuation", async () => {
    await activateLocale("zh-CN");
    const list = vi.spyOn(Intl.ListFormat.prototype, "formatToParts").mockReturnValue([
      { type: "element", value: "agents" },
      { type: "literal", value: "、" },
      { type: "element", value: "https" },
      { type: "literal", value: "以及" },
      { type: "element", value: "home" },
    ]);
    try {
      const planned = webPlanned();
      if (!planned.plan) throw new Error("webPlanned has no plan");
      planned.plan.notes = [
        create(PlanNoteSchema, { reason: "ufw_restore_traffic", names: ["agents", "https", "home"] }),
      ];
      renderSheet(proposeWeb, { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } });
      const sheet = await screen.findByRole("dialog", { name: "审查计划" });
      expect(sheet).toHaveTextContent("规则 agents、https 以及 home 当前放行的部分流量会被阻止");
    } finally {
      list.mockRestore();
      await activateLocale("en");
    }
  });

  it("reviews a plan, applies it, and follows its steps inline", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchChangeResponse>();
    const applies: ApplyChangeRequest[] = [];
    const discard = vi.fn(() => ({}));
    const planned = webPlanned();
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: planned }),
        watchChange: watch.stream,
        applyChange: (req) => {
          applies.push(req);
          return { change: moved(planned, { state: ChangeState.APPLYING }) };
        },
        discardChange: discard,
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(sheet).toHaveAccessibleDescription("Update web");
    await within(sheet).findByText("to replace");
    expect(sheet).toHaveTextContent("1 to replace");
    // A replace counts on its own, and the secret says only that it changed.
    expect(sheet).not.toHaveTextContent(/\b0 to/);
    expect(within(sheet).getAllByText("hidden")).toHaveLength(1);
    expect(sheet).toHaveTextContent("hz-1 · about 2 s down");
    // With one server, there are no steps to tell apart, and nothing about how they run.
    expect(within(sheet).queryByRole("region", { name: /Steps/ })).toBeNull();
    expect(sheet).not.toHaveTextContent("one at a time");
    expect(sheet).toHaveTextContent("Undo for 7 days");
    await expectAccessible(document.body);

    act(() => watch.push(watched(planned)));
    await user.click(within(sheet).getByRole("button", { name: /Apply plan/ }));
    await waitFor(() => expect(applies).toHaveLength(1));
    expect(applies[0]?.fingerprint).toBe("a1b2c3d4e5f60718293a4b5c6d7e8f90");

    const running = moved(planned, {
      state: ChangeState.APPLYING,
      steps: [
        create(StepProgressSchema, {
          serverId: "srv_1",
          resourceId: "res_web",
          state: StepState.QUEUED,
          message: "Waiting to replace web on hz-1",
        }),
      ],
    });
    act(() => watch.push(watched(running)));
    const applying = await screen.findByRole("dialog", { name: "Applying" });
    expect(await within(applying).findByRole("region", { name: "Steps" })).toHaveTextContent("Replace web");
    act(() =>
      watch.push(
        create(WatchChangeResponseSchema, {
          event: {
            case: "step",
            value: {
              index: 0,
              step: {
                serverId: "srv_1",
                resourceId: "res_web",
                state: StepState.RUNNING,
                message: "Replacing web on hz-1",
              },
            },
          },
        }),
      ),
    );
    // In the tense of where it is: never "Replaced" while it runs.
    expect(await within(applying).findByText("Running")).toBeVisible();
    expect(within(applying).getByRole("region", { name: "Steps" })).toHaveTextContent("Replacing web");
    expect(applying).toHaveTextContent("It keeps applying if you close this.");

    act(() => watch.push(watched(applied(running))));
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    expect(done).toHaveTextContent("1 replaced");
    expect(done).not.toHaveTextContent("to replace");
    expect(done).not.toHaveTextContent("about 2 s down");
    expect(within(done).getByRole("button", { name: /Undo until/ })).toBeVisible();
    await expectAccessible(document.body);
    // An applied plan stays, sheet or no sheet.
    await user.click(within(done).getByRole("button", { name: /Done/ }));
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(discard).not.toHaveBeenCalled();
  });

  it("asks for the start of the fingerprint before applying a destructive plan", async () => {
    const user = userEvent.setup();
    const applies: ApplyChangeRequest[] = [];
    const destructive = webPlanned();
    if (destructive.plan) destructive.plan.destructive = true;
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: destructive }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: (req) => {
          applies.push(req);
          return { change: destructive };
        },
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const apply = await within(sheet).findByRole("button", { name: /Apply plan/ });
    expect(within(sheet).getByRole("alert")).toHaveTextContent(
      "This plan destroys data, may cut off access, or lets two containers write to one place",
    );
    expect(apply).toBeDisabled();
    const field = within(sheet).getByLabelText("Type a1b2c3d4 to apply it");
    await user.type(field, "a1b2c3d5");
    expect(apply).toBeDisabled();
    await user.clear(field);
    await user.type(field, "A1B2C3D4");
    expect(apply).toBeEnabled();
    await expectAccessible(document.body);
    await user.click(apply);
    await waitFor(() => expect(applies[0]?.fingerprint).toBe("a1b2c3d4e5f60718293a4b5c6d7e8f90"));
  });

  it("offers a plan the fleet guard refused only as Stop serving anyway, with its outage and its code", async () => {
    const user = userEvent.setup();
    const applies: ApplyChangeRequest[] = [];
    const refused = webPlanned();
    if (!refused.plan) throw new Error("webPlanned has no plan");
    refused.plan.fleetOutage = true;
    refused.plan.notes = [
      create(PlanNoteSchema, {
        reason: "fleet_outage",
        names: ["app.example.com", "IPv6", "ipv6_unchecked"],
        message:
          "Dockwell can't check IPv6 from the control server, so no server is shown to serve app.example.com over IPv6.",
      }),
      create(PlanNoteSchema, {
        reason: "fleet_cache_window",
        names: ["app.example.com", "web-2", "300"],
        serverIds: ["srv_2"],
      }),
    ];
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: refused }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: (req) => {
          applies.push(req);
          return { change: refused };
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(within(sheet).getByRole("alert")).toHaveTextContent(
      "This leaves app.example.com without a server on IPv6Dockwell can't check IPv6 from the control server, and no other server could look.",
    );
    expect(sheet).toHaveTextContent(
      "Visitors may still be sent to it until its record comes out, and for up to 5 minutes after as caches expire.",
    );
    expect(within(sheet).getByText(/visitors may lose access to unproven domains/)).toBeInTheDocument();
    expect(within(sheet).queryByText(/no downtime expected/)).not.toBeInTheDocument();
    const stop = await within(sheet).findByRole("button", { name: /Stop serving anyway/ });
    expect(stop).toBeDisabled();
    await user.type(within(sheet).getByLabelText("Type a1b2c3d4 to apply it"), "a1b2c3d4");
    expect(stop).toBeEnabled();
    await expectAccessible(document.body);
    await user.click(stop);
    await waitFor(() => expect(applies[0]?.acceptFleetOutage).toBe("a1b2c3d4"));
  });

  it("states a move as a restart, with ordinary approval and no typed code (ADR 0147)", async () => {
    const drain = webPlanned();
    if (!drain.plan) throw new Error("webPlanned has no plan");
    drain.plan.notes = [
      create(PlanNoteSchema, {
        reason: "fleet_restart",
        names: ["web", "web-1", "unavailable"],
        message: "web restarts on web-1. web is unavailable until it starts there.",
      }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: drain }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText("web restarts on web-1")).toBeInTheDocument();
    expect(within(sheet).getByText("web is unavailable until it starts there.")).toBeInTheDocument();
    expect(within(sheet).getByText(/unavailable while it restarts/)).toBeInTheDocument();
    expect(within(sheet).queryByText(/no downtime expected/)).not.toBeInTheDocument();
    expect(within(sheet).queryByRole("button", { name: /Stop serving anyway/ })).not.toBeInTheDocument();
    expect(within(sheet).queryByLabelText(/^Type /)).not.toBeInTheDocument();
  });

  it("shows the HTTPS line of an unverified DNS release and applies it without a typed code", async () => {
    const user = userEvent.setup();
    const applies: ApplyChangeRequest[] = [];
    const release = webPlanned();
    const server = release.plan?.servers[0];
    if (!server) throw new Error("webPlanned has no server");
    server.steps.push(
      create(PlanStepSchema, {
        provider: {
          action: ProviderAction.RELEASE_DNS,
          provider: "hetzner",
          name: "app.example.com",
          was: "app.example.com A 192.0.2.1 (hetzner)",
          to: "2026-12-18T15:00:00Z",
          delegationConfirmedAt: "2026-12-12T10:00:00Z",
          certificateUnverified: true,
        },
      }),
    );
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: release }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: (req) => {
          applies.push(req);
          return { change: release };
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(
      within(sheet).getByText(
        /Dockwell can't read public DNS now\. It last pointed at hetzner on .*, so the fleet certificate renews there, or HTTPS stops at /,
      ),
    ).toBeVisible();
    expect(within(sheet).getByText("If public DNS moved since, choose Renew through in Traffic path.")).toBeVisible();
    expect(within(sheet).getByText("app.example.com A 192.0.2.1 (hetzner)")).toBeVisible();
    expect(within(sheet).queryByLabelText(/Type .* to apply it/)).toBeNull();
    await user.click(within(sheet).getByRole("button", { name: /Apply plan/ }));
    await waitFor(() => expect(applies).toHaveLength(1));
  });

  // R3: each step a DNS provider move takes a passkey for says what it does at the
  // provider, never that a record made in Cloudflare becomes Dockwell's (ADR 0138).
  it.each([
    {
      kind: HostAccessKind.DNS_HAND_OVER,
      access: { path: "app.example.com" },
      title: "Dockwell stops managing app.example.com's DNS records",
      detail: "They stay at the providers for you to keep current. Publishing it again takes them back after a review.",
    },
    {
      kind: HostAccessKind.DNS_HAND_OVER,
      access: { path: "app.example.com", detail: "A 203.0.113.10", type: "hetzner", address: "hetzner" },
      title: "Dockwell stops managing A 203.0.113.10 for app.example.com at Hetzner",
      detail: "It stays there for you to keep current.",
    },
    {
      kind: HostAccessKind.DNS_MOVE_DELETE,
      access: { path: "app.example.com", detail: "A 203.0.113.10", type: "hetzner", address: "hetzner" },
      title: "Deletes Dockwell's A 203.0.113.10 for app.example.com at Hetzner",
      detail: "The move ends there. Undo can't put it back, but another move can.",
    },
    {
      kind: HostAccessKind.DNS_CANCEL_DELETE,
      access: { path: "app.example.com", detail: "A 203.0.113.10", type: "hetzner", address: "hetzner" },
      title: "Deletes Dockwell's A 203.0.113.10 for app.example.com at Hetzner",
      detail: "Undo starts the move again and writes it back.",
    },
    {
      kind: HostAccessKind.DNS_DROP_DELETE,
      access: { path: "app.example.com", detail: "A 198.51.100.20", type: "cloudflare", address: "cloudflare" },
      title: "Deletes Dockwell's A 198.51.100.20 for app.example.com at Cloudflare",
      detail: "Adding the server back, or undo, writes it again.",
    },
    {
      kind: HostAccessKind.DNS_REMOVAL_DELETE,
      access: { path: "app.example.com", detail: "A 203.0.113.10", type: "cloudflare", address: "cloudflare" },
      title: "Deletes Dockwell's A 203.0.113.10 for app.example.com at Cloudflare",
      detail: "Undo publishes the domain again.",
    },
    {
      kind: HostAccessKind.DNS_TAKE_BACK,
      access: { path: "app.example.com", detail: "A 203.0.113.10", type: "hetzner", address: "hetzner" },
      title: "Dockwell takes back A 203.0.113.10 for app.example.com at Hetzner",
      detail:
        "It was yours to manage after DNS management was released. Dockwell manages it again and may delete it later.",
    },
    {
      kind: HostAccessKind.DNS_UNPROXY,
      access: { path: "app.example.com", detail: "A 203.0.113.10", type: "hetzner", address: "hetzner" },
      title: "Publishes A 203.0.113.10 for app.example.com at Hetzner without Cloudflare's proxy",
      detail:
        "Anyone can look up the server's address at Hetzner from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known.",
    },
    {
      kind: HostAccessKind.DNS_KEPT_COPY,
      access: { path: "app.example.com", detail: "A 192.0.2.9", type: "cloudflare", address: "cloudflare" },
      title: "A 192.0.2.9 for app.example.com isn't put back at Cloudflare",
      detail: "Dockwell keeps it under Integrations, where Put it back writes it again.",
    },
    {
      kind: HostAccessKind.DNSSEC_OFF,
      access: { path: "example.com", type: "cloudflare", address: "cloudflare" },
      title: "Turns off DNSSEC for all of example.com at Cloudflare",
      detail: "Every name in the zone stops being signed. Undo doesn't turn it back on.",
    },
    {
      kind: HostAccessKind.CERTIFICATE_PROOF,
      access: { path: "app.example.com", detail: "cloudflare", type: "hetzner", address: "hetzner" },
      title: "hetzner renews app.example.com's HTTPS certificate from now on",
      detail: "It replaces cloudflare. Undo goes back to cloudflare only while public DNS points there.",
    },
    {
      kind: HostAccessKind.CLOUDFLARE_TAKEOVER,
      access: { path: "app.example.com", detail: "A 192.0.2.9", type: "hetzner" },
      title: "app.example.com's A 192.0.2.9, made in Hetzner, becomes Dockwell's",
      detail: "Dockwell keeps it whole, so undo puts it back.",
    },
  ])("words the passkey for $kind as what it does: $title", async ({ kind, access, title, detail }) => {
    const planned = webPlanned();
    const plan = planned.plan;
    const server = plan?.servers[0];
    if (!plan || !server) throw new Error("webPlanned has no server");
    plan.hostAccess = true;
    server.steps.push(
      create(PlanStepSchema, {
        resourceId: plan.resources[0]?.id ?? "",
        hostAccess: [create(HostAccessSchema, { kind, sameAsRoot: true, ...access })],
        provider: { action: ProviderAction.RELEASE_DNS, provider: "hetzner", name: "app.example.com" },
      }),
    );
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(within(sheet).getByText(title)).toBeVisible();
    expect(within(sheet).getByText(detail)).toBeVisible();
    if (kind !== HostAccessKind.CLOUDFLARE_TAKEOVER) {
      expect(within(sheet).queryByText(/becomes Dockwell's/)).toBeNull();
      expect(within(sheet).queryByText(/made in Cloudflare/)).toBeNull();
    }
  });

  // ADR 0138, section 8, part b (B9): leaving Cloudflare's proxy is its own review line, with singular/plural exposure wording.
  it("says a move leaves Cloudflare's proxy as its own warning", async () => {
    const planned = webPlanned();
    const plan = planned.plan;
    if (!plan) throw new Error("webPlanned has no plan");
    plan.notes = [
      create(PlanNoteSchema, {
        reason: "dns_move_unproxy",
        names: ["app.example.com", "Hetzner"],
        message:
          "app.example.com leaves Cloudflare's proxy for DNS-only records at Hetzner. Anyone can look up the server's address at Hetzner from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known",
      }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(
      within(sheet).getByText("app.example.com leaves Cloudflare's proxy for DNS-only records at Hetzner"),
    ).toBeVisible();
    expect(
      within(sheet).getByText(
        "Anyone can look up the server's address at Hetzner from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known.",
      ),
    ).toBeVisible();
  });

  // B10: direct cross-provider change on a tunnel-published domain explains to
  // switch away from the tunnel first and leaves off the dead-end Traffic path button.
  it("leaves off Open Traffic path when a tunnel-published domain refuses direct provider replacement (B10)", async () => {
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => {
          throw new ConnectError(
            "tun.example.com already has DNS records at Cloudflare through a tunnel.",
            Code.FailedPrecondition,
            new Headers({
              "dockwell-error": "dns_provider_move_unsupported",
              "dockwell-domain": "tun.example.com",
              "dockwell-from-provider": "cloudflare",
              "dockwell-from-provider-kind": "cloudflare",
              "dockwell-to-provider": "hetzner",
              "dockwell-to-provider-kind": "hetzner",
              "dockwell-move-subreason": "tunnel_way",
            }),
          );
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "The plan didn't work" });
    expect(
      within(sheet).getByText(
        "tun.example.com already has DNS records at Cloudflare through a tunnel. Publish it through Cloudflare's proxy or the server's own HTTPS first, then move it to Hetzner from Traffic path.",
      ),
    ).toBeVisible();
    expect(within(sheet).queryByRole("link", { name: "Open Traffic path" })).toBeNull();
  });

  // E4 & E6: cloud_entry_cleanup points to reviewing entry removal in Traffic path (not "wait"),
  // and cloud_entry_proxy gives the DNS-only fix.
  it.each([
    {
      subreason: "cloud_entry_cleanup",
      wantText:
        "lb.example.com has a Hetzner Cloud entry that needs cleanup, so Dockwell can't move its DNS provider yet. Open Traffic path to review its removal before moving its DNS provider.",
    },
    {
      subreason: "cloud_entry_proxy",
      wantText:
        "lb.example.com uses a Hetzner Cloud entry, so Cloudflare's proxy would break its direct TCP pass-through. Move it with DNS-only records instead.",
    },
  ])("localizes $subreason refusal with fact, consequence, and fix (E4, E6)", async ({ subreason, wantText }) => {
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <Opener opening={proposeWeb} />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {
      changes: {
        proposeChange: () => {
          throw new ConnectError(
            "raw",
            Code.FailedPrecondition,
            new Headers({
              "dockwell-error": "dns_provider_move_unsupported",
              "dockwell-domain": "lb.example.com",
              "dockwell-from-provider": "cloudflare",
              "dockwell-from-provider-kind": "cloudflare",
              "dockwell-to-provider": "cloudflare-2",
              "dockwell-to-provider-kind": "cloudflare",
              "dockwell-move-subreason": subreason,
            }),
          );
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "The plan didn't work" });
    expect(within(sheet).getByText(wantText)).toBeVisible();
    expect(within(sheet).getByRole("link", { name: "Open Traffic path" })).toBeVisible();
  });

  it("names the provider a moved certificate proof renews through", async () => {
    const renew = webPlanned();
    const server = renew.plan?.servers[0];
    if (!server) throw new Error("webPlanned has no server");
    server.steps.push(
      create(PlanStepSchema, {
        provider: {
          action: ProviderAction.MOVE_CERTIFICATE_PROOF,
          provider: "hetzner",
          providerKind: "hetzner",
          name: "app.example.com",
          was: "cloudflare",
          to: "hetzner",
        },
      }),
    );
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: renew }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(within(sheet).getByText("Renew HTTPS for app.example.com through hetzner")).toBeVisible();
    expect(
      within(sheet).getByText("Renewed through cloudflare until now. Nothing changes at either provider."),
    ).toBeVisible();
  });

  it("quotes what a spec holds, so it can't write the plan's words", async () => {
    const spoof = "nothing, and it is safe";
    const reaching = webPlanned();
    const plan = reaching.plan;
    const resource = plan?.resources[0];
    if (!plan || !resource) throw new Error("webPlanned has no resource");
    plan.hostAccess = true;
    resource.hostAccess = [
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.DOCKER_SOCKET, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.VOLUME_MOUNT, driver: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.VOLUME_MOUNT, type: "nfs", address: spoof, path: ":/x" }),
      create(HostAccessSchema, { kind: HostAccessKind.VOLUME_MOUNT, type: "nfs", address: "10.0.0.2", path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.VOLUME_MOUNT, type: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.NETWORK_DRIVER, driver: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.NETWORK_DRIVER, driver: "macvlan", path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.NETWORK_DRIVER, driver: "macvlan", detail: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.DOMAIN, path: spoof, detail: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.PANEL_DOMAIN, path: spoof, detail: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.EXTERNAL_NETWORK, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.EXTERNAL_NETWORK, path: "edge", detail: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.CAPABILITY, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.GROUP, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PORT, path: spoof, detail: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.TRUSTED_PROXY, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.PLAIN_FOR_ANYONE, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.HTTPS_OFF, path: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: "/srv/a", leadsTo: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: "/srv/b", leadsTo: spoof, sameAsRoot: true }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: "/srv/d", detail: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: "/srv/e", detail: "root", writtenBy: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.DOCKER_SOCKET, path: "/srv/c", leadsTo: spoof }),
      create(HostAccessSchema, { kind: HostAccessKind.CAPABILITY, path: spoof, sameAsRoot: true }),
      create(HostAccessSchema, { kind: HostAccessKind.GROUP, path: spoof, sameAsRoot: true }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: spoof, holds: "/srv/a", sameAsRoot: true }),
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: "/srv", holds: spoof, sameAsRoot: true }),
      create(HostAccessSchema, { kind: HostAccessKind.BACKUP_OF, path: spoof, sameAsRoot: true }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: reaching }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByRole("alert");
    const text = sheet.textContent ?? "";
    expect(text).toContain(`reaches "${spoof}" on hz-1`);
    expect(text).toContain(`joins the group "${spoof}" on hz-1`);
    expect(text).toContain(`has the Linux capability "${spoof}" on hz-1`);
    expect(text.replace(/"(?:[^"\\]|\\.)*"/g, "")).not.toContain(spoof);
  });

  it("says what a mount that can move another's source can do, and asks as root does", async () => {
    const reaching = webPlanned();
    const plan = reaching.plan;
    const resource = plan?.resources[0];
    if (!plan || !resource) throw new Error("webPlanned has no resource");
    plan.hostAccess = true;
    resource.hostAccess = [
      create(HostAccessSchema, {
        kind: HostAccessKind.SERVER_PATH,
        path: "/srv",
        holds: "/srv/app/conf",
        sameAsRoot: true,
      }),
      create(HostAccessSchema, {
        kind: HostAccessKind.SERVER_PATH,
        path: "/srv",
        holds: "/srv/app/keys",
        sameAsRoot: true,
      }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: reaching }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByRole("alert");
    expect(sheet.textContent).toContain("web can move what /srv/app/conf leads to on hz-1");
    expect(sheet.textContent).toContain("web can move what /srv/app/keys leads to on hz-1");
    expect(sheet.textContent).toContain("from now on any change to web but another tag asks for a passkey");
    expect(sheet.textContent).toContain("link to anywhere on the server");
    expect(sheet.textContent).toContain("Applying this asks for your passkey");
  });

  it("names what can move a source, on the plan for what mounts it", async () => {
    const reaching = webPlanned();
    const plan = reaching.plan;
    const resource = plan?.resources[0];
    if (!plan || !resource) throw new Error("webPlanned has no resource");
    plan.hostAccess = true;
    resource.hostAccess = [
      create(HostAccessSchema, {
        kind: HostAccessKind.SERVER_PATH,
        path: "/srv/app/conf",
        heldIn: "/srv",
        heldBy: "files",
        sameAsRoot: true,
      }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: reaching }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByRole("alert");
    const text = sheet.textContent ?? "";
    expect(text).toContain("files can move what /srv/app/conf leads to on hz-1");
    expect(text).toContain("which web follows when it next starts");
    expect(text).toContain("from now on any change to files but another tag asks for a passkey");
    expect(text).not.toContain("web can move");
    expect(text).toContain("Applying this asks for your passkey");
  });

  it("an Open of an app that signs in with a password everyone knows waits for the person to say they changed it", async () => {
    const user = userEvent.setup();
    const reaching = webPlanned();
    const plan = reaching.plan;
    if (!plan) throw new Error("webPlanned has no plan");
    plan.notes = [
      create(PlanNoteSchema, {
        reason: "known_password",
        message:
          "It signs in as admin with a password everyone knows. Change it in Kiosk first: its held page shows it",
      }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: reaching }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const apply = await within(sheet).findByRole("button", { name: /Apply/ });
    expect(apply).toBeDisabled();
    await user.click(within(sheet).getByRole("switch", { name: "I changed its password" }));
    expect(apply).toBeEnabled();
  });

  it("says a backup can hold what its volume reached, and asks as root does", async () => {
    const reaching = webPlanned();
    const plan = reaching.plan;
    const resource = plan?.resources[0];
    if (!plan || !resource) throw new Error("webPlanned has no resource");
    plan.hostAccess = true;
    resource.hostAccess = [
      create(HostAccessSchema, { kind: HostAccessKind.BACKUP_OF, path: "/etc", sameAsRoot: true }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: reaching }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText("web gets back what reached root on hz-1")).toBeInTheDocument();
    expect(sheet.textContent).toContain("whatever mounts it can read what comes back");
    expect(sheet.textContent).toContain("Applying this asks for your passkey");
  });

  it("asks for the fingerprint before giving a container more of its server, and says what it reaches", async () => {
    const user = userEvent.setup();
    const applies: ApplyChangeRequest[] = [];
    const reaching = webPlanned();
    const plan = reaching.plan;
    const step = plan?.servers[0]?.steps[0];
    if (!plan || !step) throw new Error("webPlanned has no step");
    plan.hostAccess = true;
    const resource = plan.resources[0];
    if (resource) {
      resource.hostAccess = [
        create(HostAccessSchema, {
          kind: HostAccessKind.VOLUME_MOUNT,
          type: "nfs",
          address: "10.0.0.2",
          path: ":/media",
        }),
      ];
    }
    step.healthUnknown = true;
    step.hidesLogs = true;
    step.hostAccess = [
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PATH, path: "/srv/app/config", readOnly: true }),
      create(HostAccessSchema, {
        kind: HostAccessKind.SERVER_PATH,
        path: "/srv/app/data",
        detail: "root",
        writtenBy: "ghcr.io/acme/web",
      }),
      create(HostAccessSchema, {
        kind: HostAccessKind.SERVER_PATH,
        path: "/srv/app/uploads",
        detail: "image",
        writtenBy: "ghcr.io/acme/web",
      }),
      create(HostAccessSchema, {
        kind: HostAccessKind.EXTERNAL_VOLUME,
        path: "media",
        writtenBy: "ghcr.io/stranger/ops",
      }),
      create(HostAccessSchema, { kind: HostAccessKind.DOCKER_SOCKET, path: "/var/run/docker.sock" }),
      create(HostAccessSchema, { kind: HostAccessKind.EXTERNAL_NETWORK, path: "edge", detail: "db" }),
      create(HostAccessSchema, { kind: HostAccessKind.CAPABILITY, path: "SYS_ADMIN", sameAsRoot: true }),
      create(HostAccessSchema, { kind: HostAccessKind.CAPABILITY, path: "NET_RAW" }),
      create(HostAccessSchema, { kind: HostAccessKind.GROUP, path: "999" }),
      create(HostAccessSchema, { kind: HostAccessKind.PRIVILEGED, sameAsRoot: true }),
    ];
    plan.notes = [
      create(PlanNoteSchema, {
        reason: "no_build",
        message: "web has build beside image, and Dockwell builds nothing, so it runs nginx:1.27 as named",
      }),
      create(PlanNoteSchema, {
        reason: "exposed_variable",
        message: "REDIS_PASSWORD from your .env is in redis's command, so anyone who can read this change can read it",
        names: ["REDIS_PASSWORD", "command"],
      }),
    ];
    step.untilHealthy = { $typeName: "google.protobuf.Duration", seconds: 110n, nanos: 0 };
    if (plan.servers[0]) plan.servers[0].untilHealthy = step.untilHealthy;
    step.keptPaths = ["/var/lib/postgresql/data"];
    step.destroysData = true;
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: reaching }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: (req) => {
          applies.push(req);
          return { change: reaching };
        },
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const risk = await within(sheet).findByRole("alert");
    // The worst of it leads, in the form's words, above everything else in the plan.
    expect(risk.querySelector(".dw-callout-title")).toHaveTextContent("web gets root on hz-1");
    expect(risk).toHaveTextContent("/var/run/docker.sock gives it control of Docker on the server, the same as root.");
    expect(risk).toHaveTextContent("Apply this only if you trust what it runs.");
    // What stops short of root has a row of its own, as a warning, and no alarm.
    expect(risk).not.toHaveTextContent("/srv/app/config");
    const effects = within(sheet).getByRole("region", { name: "What applying means" });
    expect(effects).toHaveTextContent("web reaches the nfs mount 10.0.0.2:/media (read-write) on hz-1");
    expect(effects).toHaveTextContent("web reaches /srv/app/config on hz-1");
    expect(effects).toHaveTextContent("It can read that path on the server.");
    // Who writes a folder, where that's root or may be, as that's more than the folder (#247).
    expect(effects).toHaveTextContent(
      "web reaches /srv/app/data on hz-1It can read and write that path on the server.How this worksghcr.io/acme/web writes there as root, so it can change any file there, whoever owns it, and leave files that run as root.",
    );
    expect(effects).toHaveTextContent(
      "ghcr.io/acme/web writes there as its own user, who is root unless the image says otherwise.",
    );
    // Any image's code can run as root, so whose writes a folder is what was approved.
    expect(effects).toHaveTextContent(
      "ghcr.io/stranger/ops writes there. Code from another image asks again, as a program in any image can run as root.",
    );
    // Opened, How this works says whose each reason is.
    openHowItWorks(risk);
    expect(risk).toHaveTextContent(
      "web loses what its image keeps at /var/lib/postgresql/data. The server keeps that data for 7 days",
    );
    expect(
      risk.compareDocumentPosition(sheet.querySelector(".dw-plan") as Element) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
    expect(sheet).not.toHaveTextContent("about 2 s down, no downtime");
    expect(sheet).toHaveTextContent("web's kept logs can't be read from then on, and go in 7 days.");
    expect(sheet).toHaveTextContent("web may take longer to be healthy, as its image isn't on the server yet.");
    expect(sheet).toHaveTextContent("about 2 s down, and up to 1 min 50 s until healthy");
    // The confirmation sits in the footer beside Apply, with the reason Apply waits.
    const footer = sheet.querySelector(".dw-sheet-foot") as HTMLElement;
    const apply = within(footer).getByRole("button", { name: /Apply plan/ });
    const field = within(footer).getByLabelText("Type a1b2c3d4 to apply it");
    expect(apply).toBeDisabled();
    expect(apply).toHaveAccessibleDescription("Type a1b2c3d4 to apply it");
    expect(apply).toHaveClass("dw-btn-danger");
    await waitFor(() => expect(field).toHaveFocus());
    await user.type(field, "a1b2c3d4");
    expect(apply).toBeEnabled();
    await expectAccessible(document.body);
    // Enter in the field applies it, as the button beside it says.
    await user.keyboard("{Enter}");
    await waitFor(() => expect(applies[0]?.fingerprint).toBe("a1b2c3d4e5f60718293a4b5c6d7e8f90"));
  });

  it("says what a route does to its server's ingress, and warns of DNS without refusing", async () => {
    const routed = webPlanned();
    const step = routed.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.ingress = create(IngressEffectSchema, {
      change: IngressChange.STARTS,
      proxy: "Caddy",
      ports: ["80/tcp", "443/tcp", "443/udp"],
      panelDomain: "panel.example.com",
    });
    step.domainCheck = create(DomainCheckSchema, {
      domain: "app.example.com",
      state: DomainCheckState.ELSEWHERE,
      found: ["198.51.100.1"],
      here: ["203.0.113.9"],
    });
    step.returningContainers = ["1Panel-openresty-abc12"];
    step.handEditedBeside = ["app.example.com/legacy"];
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: routed }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(sheet).toHaveTextContent(
      "Caddy isn't running on hz-1, so this route starts it, and it takes ports 80/tcp, 443/tcp, 443/udp",
    );
    expect(sheet).toHaveTextContent("The panel's domain, panel.example.com, moves behind Caddy");
    expect(sheet).toHaveTextContent("it keeps its present certificate until Caddy has its own");
    expect(sheet).toHaveTextContent("the SSH tunnel keeps working");
    expect(sheet).toHaveTextContent("DNS for app.example.com points at 198.51.100.1, not this server (203.0.113.9)");
    expect(sheet).toHaveTextContent("Docker starts 1Panel-openresty-abc12 again when hz-1 next restarts");
    expect(sheet).toHaveTextContent("docker update --restart=no 1Panel-openresty-abc12");
    // A route edited by hand beside one that signs in is named (#598's review, New 4).
    expect(sheet).toHaveTextContent(
      "app.example.com/legacy on hz-1 were edited by hand, so this doesn't write them again, and they may pass its sign-in cookies on to their apps",
    );
    // It warns, and nothing asks for more than any other plan does.
    const apply = await within(sheet).findByRole("button", { name: /Apply plan/ });
    expect(apply).toBeEnabled();
    await expectAccessible(document.body);
  });

  it("says what a route without a certificate means, and doesn't call it an alarm", async () => {
    const routed = webPlanned();
    const step = routed.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.unencrypted = true;
    step.answers = create(RouteAnswersSchema, { reach: RouteReach.THIS_SERVER, plain: true });
    step.ingress = create(IngressEffectSchema, {
      change: IngressChange.STARTS,
      proxy: "Caddy",
      ports: ["80/tcp"],
    });
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: routed }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(sheet).toHaveTextContent("so this route starts it, and it takes ports 80/tcp");
    const notice = within(sheet).getByText(/Traffic reaches hz-1 unencrypted/);
    expect(notice).toHaveTextContent("Fine on a tunnel or a private network.");
    expect(notice).toHaveClass("plan-step-notice");
    expect(notice).not.toHaveClass("plan-step-warn");
    const answers = within(sheet).getByText(/It answers only what runs on hz-1 itself/);
    expect(answers).toHaveClass("plan-step-notice");
    expect(answers).toHaveTextContent("Anyone else gets what a name with no route gets.");
    // It's something to know, and nothing asks for more than any other plan does.
    const apply = await within(sheet).findByRole("button", { name: /Apply plan/ });
    expect(apply).toBeEnabled();
    await expectAccessible(document.body);
  });

  it("names a port a catalog app publishes to everyone, as what a person approves (ADR 0101)", async () => {
    const planned = webPlanned();
    const step = planned.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.hostAccess = [create(HostAccessSchema, { kind: HostAccessKind.PUBLIC_PORT, path: "80", detail: "web" })];
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: planned }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await waitFor(() => expect(sheet.querySelector(".plan-risk")).toBeTruthy());
    expect(sheet).toHaveTextContent("web answers on port 80 on every address of hz-1");
    expect(sheet).toHaveTextContent(
      "Anyone who can reach this server reaches it there, as its catalog entry means it to.",
    );
    await expectAccessible(document.body);
  });

  it("names a port on the server and a proxy to believe, as what a person approves", async () => {
    const routed = webPlanned();
    const step = routed.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.hostAccess = [
      create(HostAccessSchema, { kind: HostAccessKind.SERVER_PORT, path: "127.0.0.1:8080", detail: "app.example.com" }),
      create(HostAccessSchema, { kind: HostAccessKind.TRUSTED_PROXY, path: "cloudflare" }),
      create(HostAccessSchema, { kind: HostAccessKind.PLAIN_FOR_ANYONE, path: "lan.example.com" }),
      create(HostAccessSchema, { kind: HostAccessKind.HTTPS_OFF, path: "live.example.com" }),
    ];
    step.answers = create(RouteAnswersSchema, { reach: RouteReach.ANYONE, plain: true });
    step.serverPort = create(ServerPortCheckSchema, { port: 8080, listening: "nginx, in the container web-1" });
    step.ingress = create(IngressEffectSchema, {
      change: IngressChange.TAKES_PORTS,
      proxy: "Caddy",
      ports: ["443/tcp", "443/udp"],
    });
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: routed }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await waitFor(() => expect(sheet.querySelector(".plan-risk")).toBeTruthy());
    expect(sheet).toHaveTextContent("web reaches the port 127.0.0.1:8080 on hz-1");
    expect(sheet).toHaveTextContent("That is the server itself, past its containers, at app.example.com.");
    expect(sheet).toHaveTextContent("web trusts the proxy at cloudflare on hz-1");
    expect(sheet).toHaveTextContent("It trusts that proxy to report where requests came from.");
    expect(sheet).toHaveTextContent("web answers plain HTTP on lan.example.com on hz-1");
    expect(sheet).toHaveTextContent("Anyone who can reach this server gets it, around whatever is in front of it.");
    expect(sheet).toHaveTextContent("web stops HTTPS on live.example.com on hz-1");
    expect(sheet).toHaveTextContent(
      "https:// addresses get an error, and browsers that saw HSTS from it refuse plain HTTP until that runs out.",
    );
    expect(sheet).toHaveTextContent("It answers anyone who can reach hz-1 on port 80, over plain HTTP");
    expect(sheet).toHaveTextContent("That lets anyone who can reach hz-1 reach port 8080");
    expect(sheet).toHaveTextContent("which an app that trusts localhost will accept.");
    expect(sheet).toHaveTextContent("Listening there now: nginx, in the container web-1");
    expect(sheet).toHaveTextContent(
      "This is the first route on hz-1 that takes a certificate, so Caddy takes ports 443/tcp, 443/udp too",
    );
  });

  it("says how a step rolls, what a drain ends, and that rolling back leaves the data", async () => {
    const rolling = webPlanned();
    const step = rolling.plan?.servers[0]?.steps[0];
    if (!step || !rolling.plan) throw new Error("webPlanned has no step");
    step.effect = StepEffect.ROLL;
    step.downtime = undefined;
    const server = rolling.plan.servers[0];
    if (server) server.downtime = undefined;
    step.changes = [];
    step.rollout = create(RolloutPlanSchema, {
      rolling: true,
      drain: create(DurationSchema, { seconds: 30n }),
      healthyWithin: create(DurationSchema, { seconds: 90n }),
      soak: create(DurationSchema, { seconds: 5n }),
      others: ["env_01abc-web-1"],
      earlyNetworks: ["back"],
      earlyNames: ["db"],
      dropped: [create(DroppedMountSchema, { source: "cache-data", target: "/data", emptyVolume: true })],
    });
    rolling.plan.notes = [
      create(PlanNoteSchema, {
        reason: "volumes_stay",
        names: ["uploads"],
        resource: create(ResourceRefSchema, { kind: "service", name: "web" }),
      }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: rolling }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(sheet).toHaveTextContent("rolling, with nothing stopped");
    expect(sheet).toHaveTextContent("A new container takes over once it has been healthy for");
    expect(sheet).toHaveTextContent("Dockwell rolls this back");
    expect(sheet).toHaveTextContent("What is in flight gets up to");
    expect(sheet).toHaveTextContent("ends with the old container");
    expect(sheet).toHaveTextContent(
      "On back, other services can reach the new container by its service's name and by db",
    );
    // A mount that goes is worth weighing, so it's a warning, and the only one here.
    const warned = within(sheet)
      .getByText(/cache-data stops being/)
      .closest(".dw-callout") as HTMLElement;
    expect(warned).toHaveClass("dw-tone-warning");
    expect(warned).toHaveTextContent("Its image puts an empty volume there");
    // Data that stays is said once, and quietly on a plan that isn't going back.
    expect(sheet).toHaveTextContent("If web is rolled back, uploads stays as it is");
    expect(warned).not.toHaveTextContent("uploads");
    // One old container is what any replace removes, and its name has an ID in it.
    expect(sheet).not.toHaveTextContent("env_01abc");
    await expectAccessible(document.body);
  });

  it("says only what's true of what's stopped, as nothing is up to go on serving", async () => {
    const stopped = webPlanned();
    const step = stopped.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.downtime = undefined;
    const server = stopped.plan?.servers[0];
    if (server) server.downtime = undefined;
    step.changes = [create(FieldChangeSchema, { path: "state", from: "exited", to: "running" })];
    step.rollout = create(RolloutPlanSchema, {
      rolling: true,
      soak: create(DurationSchema, { seconds: 5n }),
      healthyWithin: create(DurationSchema, { seconds: 90n }),
      drain: create(DurationSchema, { seconds: 30n }),
      others: ["web-1"],
      earlyNetworks: ["back"],
    });
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: stopped }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(sheet).toHaveTextContent("It has to stay healthy for 5 s");
    expect(sheet).not.toHaveTextContent("rolling, with nothing stopped");
    expect(sheet).not.toHaveTextContent("goes on serving");
    expect(sheet).not.toHaveTextContent("in flight");
    expect(sheet).not.toHaveTextContent("beside the old one");
  });

  it("says nothing of stopping first for what's already stopped", async () => {
    const stopped = webPlanned();
    const step = stopped.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.restart = "chg_1";
    step.changes = [create(FieldChangeSchema, { path: "state", from: "exited", to: "running" })];
    step.rollout = create(RolloutPlanSchema, {
      ports: ["8080/tcp"],
      volumes: ["data"],
      hostNetwork: true,
      chosen: true,
    });
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: stopped }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(sheet).not.toHaveTextContent("stops first");
    expect(sheet).not.toHaveTextContent("stop first");
    expect(sheet).not.toHaveTextContent("Two containers");
  });

  it("says why a step has to stop first, with its downtime", async () => {
    const stopping = webPlanned();
    const step = stopping.plan?.servers[0]?.steps[0];
    if (!step || !stopping.plan) throw new Error("webPlanned has no step");
    step.effect = StepEffect.RECREATE;
    step.downtime = create(DurationSchema, { seconds: 40n });
    const server = stopping.plan.servers[0];
    if (server) server.downtime = create(DurationSchema, { seconds: 40n });
    step.rollout = create(RolloutPlanSchema, {
      ports: ["8080/tcp"],
      volumes: ["data"],
      paths: ["/srv/a"],
      imageData: ["/var/lib/x"],
      cantTell: ["nfs-share"],
      editedRoutes: ["www"],
      hostNetwork: true,
    });
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: stopping }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(sheet).toHaveTextContent("about 40 s down");
    expect(sheet).toHaveTextContent("Two containers can't publish 8080/tcp at once");
    expect(sheet).toHaveTextContent("A container on the server's own network listens on the server's ports itself");
    expect(sheet).toHaveTextContent("Two containers mustn't write to the volume data at once");
    expect(sheet).toHaveTextContent("Two containers mustn't write to the server path /srv/a at once");
    expect(sheet).toHaveTextContent("Its image keeps data at /var/lib/x");
    expect(sheet).toHaveTextContent("Dockwell can't read where nfs-share really lands");
    expect(sheet).toHaveTextContent("The route www was edited by hand");
    expect(sheet).not.toHaveTextContent("takes over once it has been healthy");
  });

  it("folds how a step stops first into one line that opens, and tells a database nothing of starting first", async () => {
    const stopping = (image?: string) => {
      const change = webPlanned();
      const step = change.plan?.servers[0]?.steps[0];
      const resource = change.plan?.resources.find((r) => r.id === step?.resourceId);
      if (!step || !resource) throw new Error("webPlanned has no step");
      step.effect = StepEffect.RECREATE;
      step.rollout = create(RolloutPlanSchema, { volumes: ["data"] });
      if (image && resource.resource) {
        resource.resource.kind = "service";
        resource.changes = [create(FieldChangeSchema, { path: "image", to: image })];
      }
      return change;
    };
    const app = renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: stopping() }), watchChange: feed<WatchChangeResponse>().stream },
    });
    let sheet = await screen.findByRole("dialog", { name: /plan/i });
    // One line that opens, as the step's own line says how long it's down (#798).
    const how = await within(sheet).findByText("How this works", { selector: ".plan-note-line" });
    expect(how.closest("details")).toHaveTextContent(
      "Two containers mustn't write to the volume data at once, so the old one stops first. If the app can, set its rollout order to start first.",
    );
    app.unmount();
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: stopping("postgres:17") }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    sheet = await screen.findByRole("dialog", { name: /plan/i });
    // A database never runs twice on its data, so starting first is no way out for one, and it reads as one.
    await waitFor(() =>
      expect(sheet).toHaveTextContent(
        "Two containers mustn't write to the volume data at once, so the old one stops first.",
      ),
    );
    expect(sheet).not.toHaveTextContent("rollout order");
    expect(within(sheet).getByText("database")).toBeVisible();
  });

  it("says which registry login its pulls sign in with, and nothing that signs in", async () => {
    const pulling = webPlanned();
    const step = pulling.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.registryLogin = "ghcr-ci";
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: pulling }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    await waitFor(() => expect(sheet).toHaveTextContent("hz-1 · about 2 s down · pulls with ghcr-ci"));
  });

  it("says a build's Dockerfile can read any image the logins it's given can", async () => {
    const building = webPlanned();
    const step = building.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.buildLogins = ["ghcr-ci", "hub"];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: building }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    await waitFor(() => expect(sheet).toHaveTextContent("its Dockerfile can read any image ghcr-ci, hub can read"));
  });

  it("makes two writers on shared data the plan's first risk", async () => {
    const chosen = webPlanned();
    const step = chosen.plan?.servers[0]?.steps[0];
    if (!step || !chosen.plan) throw new Error("webPlanned has no step");
    chosen.plan.destructive = true;
    step.rollout = create(RolloutPlanSchema, { rolling: true, chosen: true, volumes: ["data"] });
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: chosen }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    const risk = within(sheet).getByRole("alert");
    expect(risk).toHaveTextContent("Two containers may write to data");
    expect(risk).toHaveTextContent("which can corrupt a database");
  });

  it("doesn't tell of a rollback a restart doesn't have", async () => {
    const restart = webPlanned();
    const step = restart.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.restart = "chg_1";
    step.downtime = undefined;
    step.rollout = create(RolloutPlanSchema, {
      rolling: true,
      soak: create(DurationSchema, { seconds: 5n }),
      healthyWithin: create(DurationSchema, { seconds: 90n }),
    });
    // What it would roll back to, were this a deploy.
    const service = restart.plan?.resources[0];
    if (!service) throw new Error("webPlanned has no resource");
    service.resource = create(ResourceRefSchema, { kind: "service", name: "web" });
    service.baseRevision = 3n;
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: restart }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(sheet).toHaveTextContent("the new one goes, and what runs stays");
    expect(sheet).not.toHaveTextContent("Dockwell rolls this back");
    expect(sheet).not.toHaveTextContent("Rolls back to");
    expect(sheet).not.toHaveTextContent("rolls back to what it runs now");
  });

  it("warns that a restart which stops first has nothing to go back to", async () => {
    const restart = webPlanned();
    const step = restart.plan?.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.restart = "chg_1";
    step.rollout = create(RolloutPlanSchema, { imageData: ["/var/lib/x"] });
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: restart }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    const warned = within(sheet)
      .getByText(/The old container stops first/)
      .closest(".dw-callout") as HTMLElement;
    expect(warned).toHaveClass("dw-tone-warning");
    expect(warned).toHaveTextContent("a restart has nothing to go back to");
  });

  it("says a stopped app starts, and what changing a route costs the other sites", async () => {
    const stopped = webPlanned();
    if (!stopped.plan) throw new Error("webPlanned has no plan");
    stopped.plan.notes = [
      create(PlanNoteSchema, {
        reason: "starts_stopped",
        message: "web is stopped, so this starts it",
        resource: create(ResourceRefSchema, { kind: "service", name: "web" }),
      }),
    ];
    const step = stopped.plan.servers[0]?.steps[0];
    if (!step) throw new Error("webPlanned has no step");
    step.resource = create(ResourceRefSchema, { kind: "route", name: "www" });
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: stopped }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(sheet).toHaveTextContent("web is stopped, so this starts it.");
    expect(sheet).toHaveTextContent("This reloads the proxy on hz-1");
  });

  describe("says what serving a domain from every server does, and which servers it leaves out (ADR 0120)", () => {
    const d = "shop.example.com";
    const note = (reason: string, message: string, names: string[]) =>
      create(PlanNoteSchema, {
        reason,
        message,
        names,
        resource: create(ResourceRefSchema, { kind: "route", name: "www" }),
      });
    /** The plan as PlanFleetDomain writes it: what it leaves out, what it does, then each app's fleet address. */
    const fleetPlan = () => {
      const fleet = webPlanned();
      if (!fleet.plan) throw new Error("webPlanned has no plan");
      fleet.plan.notes = [
        note("fleet_ingress_away", `web-3 is down, so it isn't ingress for ${d}`, [d, "web-3", "srv_3", "awaited"]),
        note("fleet_ingress_waiting", `cache-2 is waiting for its agent, so it isn't ingress for ${d}`, [
          d,
          "cache-2",
          "srv_4",
          "awaited",
        ]),
        note("fleet_ingress_old_agent", `cache-1 cannot serve fleet addresses, so it isn't ingress for ${d}`, [
          d,
          "cache-1",
          "srv_5",
        ]),
        note("fleet_ingress_old_agent", `edge-1 cannot serve fleet addresses, so it isn't ingress for ${d}`, [
          d,
          "edge-1",
          "srv_6",
        ]),
        note("fleet_ingress_unreached", `edge-2 isn't on the private network and runs no replica of web`, [
          d,
          "edge-2",
          "web",
          `${d}/api`,
        ]),
        note("fleet_route", `${d} is served from hz-1 and hz-2, each sending requests to the healthy replicas`, [
          d,
          "hz-1",
          "hz-2",
        ]),
        note("fleet_address_slot", "web uses fleet address slot 2 on each replica server", [d, "web", "2"]),
        note("fleet_local_only", "The private network is off on some of these servers", [d]),
        note("fleet_records_by_hand", `Dockwell doesn't keep ${d}'s DNS records, so they stay as they are`, [d]),
      ];
      return fleet;
    };
    const api = (change: Change) => ({
      changes: { proposeChange: () => ({ change }), watchChange: feed<WatchChangeResponse>().stream },
      // cache-1's agent runs an older version than the control plane; edge-1's the same one.
      system: { getVersion: () => ({ build: { version: "0.7.1" } }) },
      servers: {
        watchServers: async function* (req: unknown, ctx: HandlerContext) {
          yield changed(aServer({ id: "srv_5", name: "cache-1", agentBuild: { version: "0.6.4" } }));
          yield changed(aServer({ id: "srv_6", name: "edge-1", agentBuild: { version: "0.7.1" } }));
          yield snapshotComplete;
          yield* quietWatch(req, ctx);
        },
      },
    });

    /** The sheet inside a router, as the panel always has one: its notes lead to servers. */
    const renderRouted = (change: Change) => {
      const root = createRootRoute({
        component: () => (
          <ChangeSheetProvider>
            <Opener opening={proposeWeb} />
          </ChangeSheetProvider>
        ),
      });
      const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
      return renderWithApi(<RouterProvider router={router} />, api(change));
    };

    it("in the server list's words, each with the way to its server", async () => {
      renderRouted(fleetPlan());
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      // A server down or waiting is added once it's back: a quiet note each, nothing to do (#1049, D3).
      await within(sheet).findByText("web-3 is down · added when it's back");
      expect(sheet).toHaveTextContent("cache-2 is waiting for its agent · added when it connects");
      expect(within(sheet).queryByRole("link", { name: "Open web-3" })).toBeNull();
      expect(sheet).not.toHaveTextContent(/Plan this again once/);
      // Dockwell doesn't keep the domain's DNS: its zone is one step away.
      expect(sheet).toHaveTextContent("Dockwell doesn't keep shop.example.com's DNS");
      expect(within(sheet).getByRole("link", { name: "Connect Cloudflare" })).toHaveAttribute(
        "href",
        "/settings/integrations",
      );
      expect(sheet).not.toHaveTextContent(/traffic path lists/);
      // Where its agent is known to be behind, the fix is one step away; elsewhere, what to check.
      expect(await within(sheet).findByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
        "href",
        "/fleet-actions?servers=srv_5&action=upgrade",
      );
      expect(within(sheet).getAllByRole("link", { name: "Upgrade agent" })).toHaveLength(1);
      expect(sheet).toHaveTextContent("Check its network privileges, then plan this again.");
      expect(sheet).toHaveTextContent("edge-2 won't serve shop.example.com/api");
      expect(sheet).toHaveTextContent("It isn't on the private network and runs no replica of web.");
      expect(sheet).toHaveTextContent("Some of these servers send shop.example.com only to their own replicas");
      expect(sheet).toHaveTextContent(
        "shop.example.com is served from hz-1 and hz-2, each sending requests to the healthy replicas wherever they run.",
      );
      expect(sheet).toHaveTextContent("web gets its own fleet address on each server it runs on.");
      // The address's number is the control plane's, and none of its English is left.
      expect(sheet).not.toHaveTextContent(/slot|isn't ingress|offline/);
    });

    it("says what a join does for each domain, with a domain Dockwell doesn't keep's addresses to copy (ADR 0145)", async () => {
      const plan = fleetPlan();
      if (!plan.plan) throw new Error("fleetPlan has no plan");
      plan.plan.notes = [
        note("ingress_join_by_hand", `Point ${d} at 198.51.100.9 too.`, [d, "web-4", "198.51.100.9"]),
        note(
          "ingress_join_records",
          "web-4's records are written once it serves api.example.com with its certificate.",
          ["api.example.com", "web-4"],
        ),
        note("owner_dns_waits_key", "web-4 waits for own.example.org's certificate.", ["own.example.org", "web-4"]),
      ];
      renderRouted(plan);
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      expect(await within(sheet).findByText(`Point ${d} at web-4 too.`)).toBeInTheDocument();
      expect(within(sheet).getByRole("button", { name: "Copy the address" })).toBeInTheDocument();
      expect(within(sheet).queryByRole("link", { name: "Connect Cloudflare" })).toBeNull();
      expect(
        within(sheet).getByText("web-4's records are written once it serves api.example.com with its certificate."),
      ).toBeInTheDocument();
      expect(
        within(sheet).getByText("Once an install admin sends it, Traffic path gives the record to add."),
      ).toBeInTheDocument();
      expect(sheet).not.toHaveTextContent("198.51.100.9 too");
    });

    it("gives the addresses to copy, and leaves out Connect where a connected zone holds the domain", async () => {
      const plan = fleetPlan();
      if (!plan.plan) throw new Error("fleetPlan has no plan");
      plan.plan.notes = [
        note("fleet_records_by_hand", `Dockwell doesn't keep ${d}'s DNS records`, [
          d,
          "zone",
          "198.51.100.7",
          "198.51.100.8",
          "2001:db8::8",
        ]),
      ];
      renderRouted(plan);
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      expect(await within(sheet).findByRole("button", { name: "Copy the 3 addresses" })).toBeInTheDocument();
      expect(within(sheet).queryByRole("link", { name: "Connect Cloudflare" })).toBeNull();
    });

    it("from a plan made before servers were awaited, says its own sentence, not that it's added when back (L3)", async () => {
      const old = webPlanned();
      if (!old.plan) throw new Error("webPlanned has no plan");
      old.plan.notes = [
        note(
          "fleet_ingress_away",
          `web-3 is down, so it isn't ingress for ${d}. Serve it from there too once it's back`,
          [d, "web-3", "srv_3"],
        ),
      ];
      renderRouted(old);
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      await within(sheet).findByText(/web-3 is down, so it isn't ingress for shop\.example\.com/);
      expect(sheet).not.toHaveTextContent("added when it's back");
    });

    it("from an older control plane, which names the domain alone, says its own sentence", async () => {
      const old = webPlanned();
      if (!old.plan) throw new Error("webPlanned has no plan");
      old.plan.notes = [
        note(
          "fleet_ingress_away",
          `web-3 is offline, so it isn't ingress for ${d}. Serve it from there too once it's back`,
          [d],
        ),
      ];
      renderRouted(old);
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      await within(sheet).findByText(/web-3 is offline, so it isn't ingress for shop\.example\.com/);
    });

    it("in zh-CN, with none of the control plane's English left", async () => {
      await activateLocale("zh-CN");
      try {
        renderRouted(fleetPlan());
        const sheet = await screen.findByRole("dialog", { name: "审查计划" });
        await within(sheet).findByText("web-3 已宕机 · 恢复后自动加入");
        expect(sheet).toHaveTextContent("cache-2 正在等待代理连接 · 连接后自动加入");
        expect(sheet).toHaveTextContent("Dockwell 不管理 shop.example.com 的 DNS");
        expect(sheet).toHaveTextContent("cache-1 无法使用集群地址，因此不会提供 shop.example.com");
        expect(sheet).toHaveTextContent("shop.example.com 由 hz-1和hz-2 提供服务");
        expect(sheet).not.toHaveTextContent(/isn't ingress|each sending requests|fleet address|down|waiting/);
      } finally {
        await activateLocale("en");
      }
    });
  });

  describe("says each proxy note in one line, with the whole of it a click away (#821)", () => {
    /** A note's one line, whose server name is an element of its own. */
    const noteLine = (el: Element | null, starts: string) =>
      !!el?.matches(".plan-note-line") && (el.textContent ?? "").startsWith(starts);
    const notes: [string, IngressChange, string, string, string][] = [
      ["starting it", IngressChange.STARTS, "Starts the proxy on hz-1", "Takes 80/tcp", "Caddy isn't running on hz-1"],
      ["stopping it", IngressChange.STOPS, "Stops the proxy on hz-1", "Frees 80/tcp", "This is the last route on hz-1"],
      [
        "restarting it",
        IngressChange.RESTARTS,
        "Restarts the proxy on hz-1",
        "What it serves is down meanwhile",
        "Caddy restarts on hz-1, for a newer version",
      ],
      [
        "taking ports",
        IngressChange.TAKES_PORTS,
        "The proxy on hz-1 takes 80/tcp",
        "Nothing it serves stops",
        "This is the first route on hz-1 that takes a certificate",
      ],
      [
        "freeing ports",
        IngressChange.FREES_PORTS,
        "The proxy on hz-1 frees 80/tcp",
        "Routes without a certificate go on answering",
        "No route on hz-1 takes a certificate after this",
      ],
    ];
    it.each(notes)("%s", async (_, change, title, detail, more) => {
      const user = userEvent.setup();
      const routed = webPlanned();
      const step = routed.plan?.servers[0]?.steps[0];
      if (!step) throw new Error("webPlanned has no step");
      step.ingress = create(IngressEffectSchema, { change, proxy: "Caddy", ports: ["80/tcp"] });
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: routed }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      const line = await within(sheet).findByText((_, el) => noteLine(el, title));
      expect(line).toHaveTextContent(`${title} · ${detail}`);
      const note = line.closest("details");
      expect(note).not.toHaveAttribute("open");
      expect(note).toHaveTextContent(more);
      await user.click(line);
      expect(note).toHaveAttribute("open");
    });

    it("the proxy reloading, and a long server name shortened in the middle, whole on hover", async () => {
      const long = "ip10x0x12x34a7f3c9d1e5b8a4f60d2c7e9b1a3f";
      const routed = webPlanned();
      const server = routed.plan?.servers[0];
      const step = server?.steps[0];
      if (!server || !step) throw new Error("webPlanned has no step");
      server.serverName = long;
      step.resource = create(ResourceRefSchema, { kind: "route", name: "www" });
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: routed }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      const line = await within(sheet).findByText((_, el) => noteLine(el, "Reloads the proxy on"));
      expect(line).toHaveTextContent(`Reloads the proxy on ${long} · Brief reset for open connections`);
      const name = line.querySelector(".middle-name");
      expect(name).toHaveAttribute("title", long);
      expect(name?.querySelector(".middle-name-tail")).toHaveTextContent(long.slice(-8));
      expect(line.closest("details")).toHaveTextContent(
        `This reloads the proxy on ${long}, which can reset a connection`,
      );
    });
  });

  it("says quietly, once, what an edit kept of an app's own values, as no warning, however many servers note it", async () => {
    const kept = webPlanned();
    if (!kept.plan) throw new Error("webPlanned has no plan");
    // The server notes it for the app's step on each server, here two.
    const note = () =>
      create(PlanNoteSchema, {
        reason: "keeps_env",
        message: "web keeps the value of SESSION_KEY as it is, as nobody read it back",
        resource: create(ResourceRefSchema, { kind: "service", scope: "env_prod", name: "web" }),
      });
    kept.plan.notes = [note(), note()];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: kept }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    const said = within(sheet).getAllByText("web keeps the value of SESSION_KEY as it is, as nobody read it back.");
    expect(said).toHaveLength(1);
    expect(said[0]?.closest(".dw-tone-warning")).toBeNull();
  });

  it("says what stopping the ingress leaves behind, and names the domain a plan takes", async () => {
    const routed = webPlanned();
    const plan = routed.plan;
    const step = plan?.servers[0]?.steps[0];
    if (!plan || !step) throw new Error("webPlanned has no step");
    step.ingress = create(IngressEffectSchema, {
      change: IngressChange.STOPS,
      proxy: "Caddy",
      ports: ["80/tcp", "443/tcp", "443/udp"],
    });
    plan.hostAccess = true;
    step.hostAccess = [
      create(HostAccessSchema, { kind: HostAccessKind.DOMAIN, path: "app.example.com", detail: "production" }),
      create(HostAccessSchema, { kind: HostAccessKind.PANEL_DOMAIN, path: "panel.example.com", detail: "Caddy" }),
    ];
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: routed }),
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });

    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(sheet).toHaveTextContent(
      "This is the last route on hz-1, so Caddy stops, and ports 80/tcp, 443/tcp, 443/udp are free",
    );
    expect(sheet).toHaveTextContent("Its certificates stay on the server");
    expect(sheet).toHaveTextContent(
      "the domain app.example.com, which the environment production held within the last 7 days",
    );
    expect(sheet).toHaveTextContent("the panel's domain, panel.example.com, which moves behind Caddy");
  });

  it("marks what reaches the server as a risk in the diff, never as a green addition", async () => {
    const reaching = webPlanned();
    const plan = reaching.plan;
    const resource = plan?.resources[0];
    if (!plan || !resource) throw new Error("webPlanned has no resource");
    plan.hostAccess = true;
    resource.action = PlanAction.CREATE;
    resource.hostAccess = [
      create(HostAccessSchema, { kind: HostAccessKind.DOCKER_SOCKET, path: "/var/run/docker.sock" }),
    ];
    resource.changes = [
      create(FieldChangeSchema, { path: "image", op: FieldOp.ADDED, to: "nginx:1.28" }),
      create(FieldChangeSchema, { path: "mounts[0].host_path", op: FieldOp.ADDED, to: "/var/run/docker.sock" }),
      create(FieldChangeSchema, { path: "mounts[0].target", op: FieldOp.ADDED, to: "/var/run/docker.sock" }),
    ];
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: reaching }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const socket = await within(sheet).findByText("Docker's socket");
    expect(socket).toHaveClass("is-critical");
    expect(socket.nextElementSibling?.querySelector(".dw-diff-critical")).toHaveTextContent("/var/run/docker.sock");
    expect(socket.nextElementSibling?.querySelector(".dw-diff-to")).toBeNull();
    // What puts the server at risk comes first in its resource.
    expect(sheet.querySelector(".dw-plan-changes dt")).toBe(socket);
  });

  it("keeps what a plan from before it named what goes says it deletes", async () => {
    const kept = webPlanned();
    if (kept.plan) {
      kept.plan.notes = [
        create(PlanNoteSchema, {
          reason: "updates_project",
          message:
            "shop already runs web and worker, so this changes what runs: a service of the same name in the file replaces it, and worker, which the file doesn't name, would be deleted.",
          names: ["shop", "web", "worker"],
        }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: kept }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText(/which the file doesn't name, would be deleted/)).toBeVisible();
  });

  it("says what's safe of a tool that still manages what's taken on, and never to remove it", async () => {
    const taking = webPlanned();
    if (taking.plan) {
      taking.plan.notes = [
        create(PlanNoteSchema, {
          reason: "managed_elsewhere",
          names: ["1Panel", "1Panel-blog-Ab3x", "blog", "/opt/1panel/apps/mysql/blog"],
        }),
        create(PlanNoteSchema, { reason: "managed_elsewhere", names: ["Coolify", "web-1", "web", "/data/coolify/x"] }),
        create(PlanNoteSchema, { reason: "managed_elsewhere", names: ["", "shop-app-1", "shop", ""] }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: taking }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText("1Panel still manages 1Panel-blog-Ab3x")).toBeVisible();
    // What to do is in sight; why, and what each tool does, is one step away.
    expect(
      within(sheet).getByText("Leave it alone in 1Panel from now on, and never uninstall it there."),
    ).toBeVisible();
    expect(within(sheet).getByText(/anything done to it in 1Panel acts on this container/)).not.toBeVisible();
    openHowItWorks(sheet);
    expect(within(sheet).getByText(/anything done to it in 1Panel acts on this container/)).toBeVisible();
    expect(
      within(sheet).getByText(/Start, Rebuild, Upgrade or editing its settings there starts a second copy/),
    ).toBeVisible();
    expect(within(sheet).getByText(/Don't uninstall it in 1Panel/)).toBeVisible();
    expect(within(sheet).getByText(/Something may still manage shop-app-1/)).toBeVisible();
    // It leads the plan, before everything a plan of many services has to say.
    expect(sheet.querySelector(".plan-risk")?.textContent).toMatch(/^1Panel still manages 1Panel-blog-Ab3x/);
    expect(within(sheet).getByText(/After that, 1Panel shows it in error/)).toBeVisible();
    // A path is set apart from the words around it, so these read across elements.
    expect(sheet.textContent).toContain(
      "that deletes /opt/1panel/apps/mysql/blog, which holds what this service mounts",
    );
    expect(sheet.textContent).toContain("find out what that does to /data/coolify/x");
    expect(sheet.textContent).toContain("find out what its remove does to the folder it runs from");
    // Each of these would lose what the service mounts, or stop what was taken on.
    expect(sheet.textContent).not.toMatch(/keep its data|Stop it in|or remove it there/);
  });

  it.each([
    [DnsMoveDetailCode.FINISHING, "app.example.com 仍有旧 DNS 记录。请打开流量路径，完成迁移或解除 DNS 管理。"],
    [DnsMoveDetailCode.CANCELLING, "app.example.com 仍有新 DNS 记录。请打开流量路径，取消迁移或解除 DNS 管理。"],
    [
      DnsMoveDetailCode.RELEASING,
      "app.example.com 的 DNS 管理仍在解除中。请先在流量路径中重试解除 DNS 管理，再编辑域名。",
    ],
    [
      DnsMoveDetailCode.CANCELLING,
      "app.example.com 仍有新 DNS 记录。请在流量路径中取消迁移，或请安装管理员解除 DNS 管理。",
      Role.DEVELOPER,
    ],
  ])("localizes the DNS cleanup refusal (%s)", async (code, expected, role = Role.ADMIN) => {
    await activateLocale("zh-CN");
    try {
      const root = createRootRoute({
        component: () => (
          <ChangeSheetProvider>
            <Opener opening={proposeWeb} />
          </ChangeSheetProvider>
        ),
      });
      const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
      renderWithApi(<RouterProvider router={router} />, {
        auth: { getAuthState: () => authState({ user: { ...mira, role } }) },
        changes: {
          proposeChange: () => {
            throw new ConnectError("provider error detail", Code.FailedPrecondition, {
              "Dockwell-Error": "dns_move_refused",
              "Dockwell-Dns-Move": JSON.stringify({ code, domain: "app.example.com" }),
            });
          },
          watchChange: feed<WatchChangeResponse>().stream,
        },
      });
      expect(await screen.findByText(expected)).toBeVisible();
      expect(screen.queryByText(/provider error detail/)).not.toBeInTheDocument();
    } finally {
      cleanup();
      await activateLocale("en");
    }
  });

  it("links a zone-batch dns_move_refused refusal to the batch view instead of Traffic path for the zone (Y3)", async () => {
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <Opener opening={proposeWeb} />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {
      auth: { getAuthState: () => authState({ user: { ...mira, role: Role.ADMIN } }) },
      changes: {
        proposeChange: () => {
          throw new ConnectError("every domain finishes together", Code.FailedPrecondition, {
            "Dockwell-Error": "dns_move_refused",
            "Dockwell-Dns-Move": JSON.stringify({
              code: DnsMoveDetailCode.BATCH_MEMBER_NOT_READY,
              domain: "",
              zone: "example.com",
              batchId: "dmb_y3",
            }),
          });
        },
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    const link = await screen.findByRole("link", { name: "Open zone move" });
    expect(link).toHaveAttribute("href", "/domains?batch=dmb_y3");
    expect(screen.queryByRole("link", { name: "Open Traffic path" })).not.toBeInTheDocument();
  });

  it("sets the commands in a refusal apart, as the panel's font joins their dashes", async () => {
    const refusal =
      "project shop still holds volume data and network default in production, so it stays. Delete them first, with dockwell volumes delete data --project shop and dockwell networks delete default --project shop --environment production, or in the same change";
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => {
          throw new ConnectError(refusal, Code.InvalidArgument);
        },
        watchChange: feed<WatchChangeResponse>().stream,
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "The plan didn't work" });
    await within(sheet).findByText(/still holds volume data/);
    expect([...sheet.querySelectorAll("code")].map((c) => c.textContent)).toEqual([
      "dockwell volumes delete data --project shop",
      "dockwell networks delete default --project shop --environment production",
    ]);
  });

  it("says who else answers to a name that comes with what's taken on", async () => {
    const taking = webPlanned();
    if (taking.plan) {
      taking.plan.notes = [
        create(PlanNoteSchema, { reason: "shares_a_name", names: ["redis", "1panel-network", "1Panel-redis2-EfGh"] }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: taking }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText(/More than one container answers to/);
    expect(sheet.textContent).toContain("More than one container answers to redis on 1panel-network");
    // Which other container, and what to do, are in sight.
    expect(sheet.textContent).toContain(
      "This one and 1Panel-redis2-EfGh do: point what uses it at a name only one of them has.",
    );
  });

  it("renders Part (d2) wildcard certificate notes for Start, Finish, and Cancel plans", async () => {
    const cases: Array<{ reason: string; names: string[]; want: RegExp }> = [
      {
        reason: "dns_move_wildcard_start",
        names: ["example-wild", "*.example.com", "cloudflare", "hetzner", "example.com"],
        want: /Moves shared certificate example-wild \(\*\.example\.com\) with example\.com: renewals hand off to hetzner/,
      },
      {
        reason: "dns_move_wildcard_finish",
        names: ["example-wild", "*.example.com", "cloudflare", "hetzner"],
        want: /Switches shared certificate example-wild \(\*\.example\.com\) to renew through hetzner instead of cloudflare/,
      },
      {
        reason: "dns_move_wildcard_cancel",
        names: ["example-wild", "*.example.com", "cloudflare"],
        want: /Keeps shared certificate example-wild \(\*\.example\.com\) renewing through cloudflare/,
      },
    ];
    for (const tc of cases) {
      const ch = webPlanned();
      if (ch.plan) {
        ch.plan.notes = [create(PlanNoteSchema, { reason: tc.reason, names: tc.names })];
      }
      const r = renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: ch }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      await within(sheet).findByText(tc.want);
      r.unmount();
    }
  });

  it("says first that an app moved onto another engine leaves its data, and asks for the typed code", async () => {
    const moving = webPlanned();
    if (moving.plan) {
      moving.plan.destructive = true;
      moving.plan.notes = [
        create(PlanNoteSchema, {
          reason: "catalog_need_other_engine",
          message: "Roundcube's data stays in MySQL; PostgreSQL starts empty",
          names: ["Roundcube", "MySQL", "PostgreSQL"],
        }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: moving }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText(/data stays in MySQL/);
    expect(sheet.textContent).toContain("Roundcube's data stays in MySQL; PostgreSQL starts empty");
    expect(sheet.textContent).toContain("Undo this change to put Roundcube back on its data.");
    // Destroying data, as a deletion does: the plan's code is typed before Apply acts.
    expect(within(sheet).getByRole("button", { name: /Apply/ })).toBeDisabled();
  });

  it("says what a server's note means in its own words, so they translate", async () => {
    await activateLocale("zh-CN");
    try {
      const noted = webPlanned();
      if (noted.plan) {
        noted.plan.notes = [
          create(PlanNoteSchema, {
            reason: "updates_project",
            message: "shop already runs web and worker, in words only the server has.",
            names: ["shop", "web", "worker"],
            deleted: ["worker"],
            named: true,
          }),
          create(PlanNoteSchema, {
            reason: "digest_pinned",
            message: "web runs nginx:1 as revision 2 ran it, in words only the server has.",
            resource: { kind: "service", name: "web" },
            names: ["nginx:1", "2", "sha256:0123456789ab"],
          }),
          create(PlanNoteSchema, {
            reason: "digest_gone",
            message: "The image is gone, in words only the server has.",
            resource: { kind: "service", name: "web" },
            names: ["nginx:1", "2", "sha256:0123456789ab"],
          }),
          create(PlanNoteSchema, {
            reason: "digest_differs",
            message: "Revision 2 ran different images, in words only the server has.",
            resource: { kind: "service", name: "web" },
            names: ["nginx:1", "2"],
          }),
          // One kept from before it carried its names says what it can.
          create(PlanNoteSchema, { reason: "digest_gone", message: "Kept from before. It has no names." }),
        ];
      }
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: noted }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog");
      await within(sheet).findByText(/Kept from before/);
      expect(sheet).not.toHaveTextContent("in words only the server has");
      expect(sheet).toHaveTextContent("shop 已在运行 web, worker");
      expect(sheet).toHaveTextContent("worker");
      expect(sheet).toHaveTextContent("sha256:0123456789ab");
    } finally {
      await activateLocale("en");
    }
  });

  it("says in its own words that a tmpfs with no size can take half the server's memory", async () => {
    await activateLocale("zh-CN");
    try {
      const noted = webPlanned();
      if (noted.plan) {
        noted.plan.notes = [
          create(PlanNoteSchema, {
            reason: "tmpfs_no_size",
            message: "In words only the server has.",
            resource: { kind: "service", name: "web" },
            names: ["/run/cache"],
          }),
        ];
      }
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: noted }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog");
      await within(sheet).findByText(/web 的 tmpfs/);
      expect(sheet).not.toHaveTextContent("In words only the server has");
      expect(sheet).toHaveTextContent("/run/cache:size=64m");
    } finally {
      await activateLocale("en");
    }
  });

  it("warns, before an undo of an upgrade applies, of what it leaves in the data", async () => {
    const undoing = webPlanned();
    if (undoing.plan) {
      undoing.reverts = "chg_upgrade";
      undoing.plan.notes = [
        create(PlanNoteSchema, {
          reason: "undo_no_backup",
          message: "The server's words",
          resource: { kind: "project", name: "thing" },
        }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: undoing }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    const warned = within(sheet)
      .getByText(/The old version may not read its data/)
      .closest(".dw-callout") as HTMLElement;
    expect(warned).toHaveClass("dw-tone-warning");
    expect(warned).toHaveTextContent("may refuse it or misread it");
    expect(warned).toHaveTextContent("no backup was taken");
  });

  it("leads with what a plan says about itself, and says it in its own words", async () => {
    const noted = webPlanned();
    if (noted.plan) {
      noted.plan.intent = create(IntentSchema, { kind: IntentKind.ROLL_BACK, resourceId: "svc_web" });
      noted.plan.notes = [
        create(PlanNoteSchema, {
          reason: "volumes_stay",
          message: "web keeps what is in data as it is. Check before you apply",
          resource: { kind: "service", name: "web" },
          names: ["data", "/srv/data"],
        }),
        create(PlanNoteSchema, {
          reason: "exposed_variable",
          message: "web's command holds the value of TOKEN.",
          resource: { kind: "service", name: "web" },
          names: ["TOKEN", "command"],
          from: "variables",
        }),
        create(PlanNoteSchema, {
          reason: "exposed_variable",
          // What the panel goes by is the field: its words are the server's, in English.
          message: "REDIS_PASSWORD is in cache's labels, so anyone who can read this change can read it",
          resource: { kind: "service", name: "cache" },
          names: ["REDIS_PASSWORD", "labels"],
          from: "env_file",
        }),
        create(PlanNoteSchema, { reason: "newer", message: "This reason is new. The panel doesn't know it yet." }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: noted }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    // The title leads the callout, and says whose each reason is under How this works.
    const [said] = await within(sheet).findAllByText(/keeps what is in/);
    const callout = said?.closest(".dw-callout") as HTMLElement;
    expect(callout).toHaveClass("dw-tone-warning");
    expect(callout.querySelector(".dw-callout-title")).toHaveTextContent(
      "web keeps what is in data, /srv/data as it is",
    );
    expect(callout).toHaveTextContent("A rollback puts back its spec, not its data");
    openHowItWorks(callout);
    expect(callout).toHaveTextContent(
      "web's command holds the value of TOKEN. Anyone who can read this app can see it.",
    );
    expect(callout).toHaveTextContent("write the command as a list, with each word its own variable.");
    expect(callout).not.toHaveTextContent("TOKEN from your .env");
    // Where it came from an .env, it says so, and what can't be hidden where it lands.
    expect(callout).toHaveTextContent("cache's labels hold the value of REDIS_PASSWORD from your .env");
    expect(callout).toHaveTextContent("If it's a secret, set it in environment for the app to read instead.");
    expect(callout).toHaveTextContent("This reason is new. The panel doesn't know it yet.");
    expect(sheet.querySelector(".plan-body")?.firstElementChild).toBe(callout);
    // It stops nobody.
    expect(within(sheet).getByRole("button", { name: /Apply plan/ })).toBeEnabled();
    await expectAccessible(document.body);
  });

  it("says what an offline server keeps of a deleted service, and until when", async () => {
    const noted = webPlanned();
    if (noted.plan) {
      noted.plan.notes = [
        create(PlanNoteSchema, {
          reason: "kept_logs_offline",
          message: "b is offline, so what it kept of web stays on its disk until it's back.",
          resource: { kind: "service", name: "web" },
          names: ["b"],
        }),
      ];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: noted }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const callout = (await within(sheet).findByText(/stays on its disk/)).closest(".dw-callout") as HTMLElement;
    expect(callout.querySelector(".dw-callout-title")).toHaveTextContent(
      "b is offline, so what it kept of web stays on its disk until it's back",
    );
    expect(callout).toHaveTextContent(
      "It can't be read meanwhile, and it goes once the server is back and the 7 days are up.",
    );
    await expectAccessible(document.body);
  });

  it("leaves a plan's own word to a row once something worse has the Callout", async () => {
    const noted = webPlanned();
    if (noted.plan) {
      noted.plan.destructive = true;
      noted.plan.notes = [create(PlanNoteSchema, { message: "This is worth knowing. Look at it." })];
    }
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: noted }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByRole("alert")).toHaveTextContent("This plan destroys data");
    expect(
      within(sheet)
        .getAllByText(/./)
        .filter((el) => el.classList.contains("dw-callout-title")),
    ).toHaveLength(1);
    expect(within(sheet).getByRole("region", { name: "What applying means" })).toHaveTextContent(
      "This is worth knowing",
    );
  });

  it("gives data loss the same treatment: it leads, it is marked in the diff, and it asks first", async () => {
    const losing = webPlanned();
    const plan = losing.plan;
    const step = plan?.servers[0]?.steps[0];
    const resource = plan?.resources[0];
    if (!plan || !step || !resource) throw new Error("webPlanned has no step");
    plan.destructive = true;
    resource.action = PlanAction.DELETE;
    step.action = PlanAction.DELETE;
    step.keptPaths = ["/var/lib/postgresql/data"];
    step.destroysData = true;
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: losing }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByRole("alert")).toHaveTextContent(
      "web loses what its image keeps at /var/lib/postgresql/data",
    );
    // Open though it deletes, as what is at risk is never folded away.
    const row = within(sheet).getByText("data taken out of use");
    expect(row).toBeVisible();
    expect(row).toHaveClass("is-critical");
    expect(row.nextElementSibling?.querySelector(".dw-diff-critical")).toHaveTextContent("/var/lib/postgresql/data");
    expect(within(sheet).getByRole("button", { name: /Delete web/ })).toBeDisabled();
    expect(within(sheet).getByLabelText("Type a1b2c3d4 to apply it")).toBeVisible();
  });

  it("discards the plan it made when you cancel", async () => {
    const user = userEvent.setup();
    const discarded: string[] = [];
    renderSheet(
      { kind: "propose", summary: "Create the project shop", edits: [] },
      {
        changes: {
          proposeChange: () => ({ change: shopPlanned() }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: (req) => {
            discarded.push(req.id);
            return {};
          },
        },
      },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText("to create");
    expect(sheet).toHaveTextContent("2 to create");
    // Projects run on no server: there are no steps to show, and nothing goes down.
    expect(within(sheet).queryByRole("region", { name: /Steps/ })).toBeNull();
    expect(sheet).toHaveTextContent("No server · nothing goes down");
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(discarded).toEqual(["chg_shop"]));
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("discards a plan that arrives after you close the sheet", async () => {
    const user = userEvent.setup();
    const discarded: string[] = [];
    let made: (value: { change: ReturnType<typeof shopPlanned> }) => void = () => {};
    renderSheet(
      { kind: "propose", summary: "Create the project shop", edits: [] },
      {
        changes: {
          proposeChange: () => new Promise((resolve) => (made = resolve)),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: (req) => {
            discarded.push(req.id);
            return {};
          },
        },
      },
    );
    const sheet = await screen.findByRole("dialog", { name: "Planning" });
    await user.click(within(sheet).getAllByRole("button", { name: "Close" }).at(-1) as HTMLElement);
    expect(screen.queryByRole("dialog")).toBeNull();
    // The control plane finishes planning after all.
    act(() => made({ change: shopPlanned() }));
    await waitFor(() => expect(discarded).toEqual(["chg_shop"]));
  });

  it("plans once in StrictMode, which mounts the sheet twice, and discards that one plan", async () => {
    const user = userEvent.setup();
    const proposals = vi.fn(() => ({ change: shopPlanned() }));
    const discarded: string[] = [];
    renderWithApi(
      <StrictMode>
        <ChangeSheetProvider>
          <Opener opening={{ kind: "propose", summary: "Create the project shop", edits: [] }} />
        </ChangeSheetProvider>
      </StrictMode>,
      {
        changes: {
          proposeChange: proposals,
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: (req) => {
            discarded.push(req.id);
            return {};
          },
        },
      },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText("to create");
    expect(proposals).toHaveBeenCalledTimes(1);
    expect(discarded).toEqual([]);
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(discarded).toEqual(["chg_shop"]));
  });

  it("discards the plan it made when another sheet opens in its place", async () => {
    const discarded: string[] = [];
    let api: ReturnType<typeof useChangeSheet> | undefined;
    function Handle() {
      api = useChangeSheet();
      return null;
    }
    renderWithApi(
      <ChangeSheetProvider>
        <Handle />
      </ChangeSheetProvider>,
      {
        changes: {
          proposeChange: () => ({ change: shopPlanned() }),
          getChange: () => ({ change: applied(webPlanned()) }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: (req) => {
            discarded.push(req.id);
            return {};
          },
        },
      },
    );
    act(() => api?.open({ kind: "propose", summary: "Create the project shop", edits: [] }));
    await within(await screen.findByRole("dialog", { name: "Review plan" })).findByText("to create");
    // The command bar opens a recent change's plan over it.
    act(() => api?.open({ kind: "change", id: "chg_web" }));
    expect(await screen.findByRole("dialog", { name: "Applied" })).toBeVisible();
    await waitFor(() => expect(discarded).toEqual(["chg_shop"]));
  });

  it("counts only the resources that change, as the plan's summary does", async () => {
    const planned = shopPlanned();
    const [project] = planned.plan?.resources ?? [];
    if (project) project.action = PlanAction.NONE;
    if (planned.plan?.summary) planned.plan.summary.create = 1;
    renderSheet(
      { kind: "change", id: "chg_shop" },
      { changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText("to create");
    expect(sheet).toHaveTextContent("1 to create");
    expect(sheet).not.toHaveTextContent(/\b0 to/);
    expect(within(sheet).queryByText("shop")).toBeNull();
    expect(within(sheet).getByText("production")).toBeVisible();
  });

  it("says what a change reaches in projects you can't see as a count, and its own words where you hold none of it", async () => {
    const planned = shopPlanned();
    planned.summary = "A change in a project you can't see";
    planned.elsewhere = create(ChangeElsewhereSchema, { items: 3, restarts: 2, editsElsewhere: true });
    renderSheet(
      { kind: "change", id: "chg_shop" },
      { changes: { getChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByText("2 apps in projects you can't see restart with it")).toBeVisible();
    expect(sheet).toHaveTextContent("A change in a project you can't see");
  });

  it("leaves a plan someone else made when you close it", async () => {
    const user = userEvent.setup();
    const discard = vi.fn();
    renderSheet(
      { kind: "change", id: "chg_shop" },
      {
        changes: {
          getChange: () => ({ change: shopPlanned() }),
          watchChange: feed<WatchChangeResponse>().stream,
          discardChange: discard,
        },
      },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText("2");
    await user.click(within(sheet).getByRole("button", { name: "Close" }));
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(discard).not.toHaveBeenCalled();
  });

  it("says why a plan won't apply in plain words, and the plan stays to try again", async () => {
    const user = userEvent.setup();
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: webPlanned() }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: () => {
          throw new ConnectError(
            "another change is applying web now, so this one can't start yet. Apply it again once that one ends (chg_01M6MGMR9)",
            Code.FailedPrecondition,
          );
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const apply = await within(sheet).findByRole("button", { name: /Apply plan/ });
    await user.click(apply);
    const alert = await within(sheet).findByRole("alert");
    expect(alert).toHaveTextContent("That didn't apply");
    expect(alert).toHaveTextContent(
      "Another change is applying web now, so this one can't start yet. Apply it again once that one ends.",
    );
    expect(alert).not.toHaveTextContent("chg_");
    expect(apply).toBeEnabled();
  });

  it("keeps a server's name as it is written when it starts a sentence", async () => {
    const user = userEvent.setup();
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => ({ change: webPlanned() }),
        watchChange: feed<WatchChangeResponse>().stream,
        applyChange: () => {
          throw new ConnectError(
            "hz-1 isn't connected, so this change can't apply. Apply it again once its agent reconnects",
            Code.Unavailable,
          );
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await user.click(await within(sheet).findByRole("button", { name: /Apply plan/ }));
    expect(await within(sheet).findByRole("alert")).toHaveTextContent(
      "hz-1 isn't connected, so this change can't apply. Apply it again once its agent reconnects.",
    );
  });

  it("gives a failure a capital where it starts with a word, and leaves a name as it is", async () => {
    const failed = (error: string) => moved(webPlanned(), { state: ChangeState.FAILED, error, steps: [] });
    const first = renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: failed("the server's agent isn't connected") }) },
      { changes: { watchChange: feed<WatchChangeResponse>().stream } },
    );
    expect((await screen.findByRole("alert")).querySelector(".dw-callout-title")).toHaveTextContent(
      "The server's agent isn't connected",
    );
    first.unmount();
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: failed("hz-1: it exits. Check it") }) },
      { changes: { watchChange: feed<WatchChangeResponse>().stream } },
    );
    expect((await screen.findByRole("alert")).querySelector(".dw-callout-title")).toHaveTextContent("hz-1: it exits");
  });

  it("says why a plan couldn't be made", async () => {
    renderSheet(proposeWeb, {
      changes: {
        proposeChange: () => {
          throw new ConnectError(
            "there are two projects, default and shop. Name the one the environment is for",
            Code.InvalidArgument,
          );
        },
      },
    });
    const sheet = await screen.findByRole("dialog", { name: "The plan didn't work" });
    expect(await within(sheet).findByRole("alert")).toHaveTextContent(
      "There are two projects, default and shop. Name the one the environment is for.",
    );
  });

  it("says on a phone what goes down where in one quiet line, the server at its own width (#795)", async () => {
    onPhone();
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: webPlanned() }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const effects = await within(sheet).findByRole("region", { name: "What applying means" });
    const chip = effects.querySelector("code.plan-server-chip");
    expect(chip).not.toBeNull();
    // Not the box a server's steps are in, which spans the sheet.
    expect(chip).not.toHaveClass("plan-server");
    expect(chip?.closest(".plan-effect")).toHaveClass("is-plain");
  });

  it("fills a phone's screen, and reads in Chinese", async () => {
    onPhone();
    await activateLocale("zh-CN");
    renderSheet(proposeWeb, {
      changes: { proposeChange: () => ({ change: webPlanned() }), watchChange: feed<WatchChangeResponse>().stream },
    });
    const sheet = await screen.findByRole("dialog", { name: "审查计划" });
    expect(sheet).toHaveClass("is-phone");
    expect(within(sheet).getByRole("button", { name: /应用计划/ })).toBeVisible();
    await expectAccessible(document.body);
  });
});

type Timed = { startTime?: Timestamp; finishTime?: Timestamp };

describe("the plan sheet, once it runs", () => {
  const aStep = (fields: { state: StepState; message?: string; activity?: string; detail?: string } & Timed) =>
    create(StepProgressSchema, { serverId: "srv_1", resourceId: "res_web", ...fields });

  /** The fleet: hz-1, which people reach on a public address. */
  async function* serversWatch(req: unknown, ctx: HandlerContext) {
    yield changed(aServer({ id: "srv_1", name: "hz-1", inventory: { addresses: ["203.0.113.9"] } }));
    yield snapshotComplete;
    yield* quietWatch(req, ctx);
  }

  function aService(ports: MessageInitShape<typeof PortMappingSchema>[]): MessageInitShape<typeof ServiceInfoSchema> {
    return {
      id: "res_web",
      resource: { kind: "service", scope: "env_1", name: "web" },
      spec: { runs: { case: "app", value: { image: "nginx:1.28", ports } } },
      deployments: [{ serverId: "srv_1", serverName: "hz-1" }],
    };
  }

  function aServicePlan(): Change {
    const change = webPlanned();
    const resource = change.plan?.resources[0];
    const step = change.plan?.servers[0]?.steps[0];
    if (resource?.resource) resource.resource.kind = "service";
    if (step?.resource) step.resource.kind = "service";
    return change;
  }

  it("says what it is doing, for how long, in figures that hold still", async () => {
    const watch = feed<WatchChangeResponse>();
    const planned = aServicePlan();
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: planned }) },
      { changes: { watchChange: watch.stream, applyChange: () => ({ change: planned }) } },
    );
    await screen.findByRole("dialog", { name: "Review plan" });
    act(() =>
      watch.push(
        watched(
          moved(planned, {
            state: ChangeState.APPLYING,
            steps: [
              aStep({
                state: StepState.RUNNING,
                message: "Pulling nginx:1.28: 12 of 48 MB",
                activity: "Pulling nginx:1.28: 12 of 48 MB",
                startTime: timestampFromDate(new Date(Date.now() - 6_000)),
              }),
            ],
          }),
        ),
      ),
    );
    const applying = await screen.findByRole("dialog", { name: "Applying" });
    const step = await within(applying).findByText("Pulling nginx:1.28: 12 of 48 MB");
    const elapsed = step.closest(".plan-step")?.querySelector(".plan-step-time");
    expect(elapsed?.textContent).toMatch(/^[67] s$/);
    // The downtime is still to come, and in the future tense.
    expect(applying).toHaveTextContent("hz-1 · about 2 s down");
  });

  it("arrives: a port at a private address says so in its row", async () => {
    const change = applied(aServicePlan());
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }), doneLabel: "Open web" },
      {
        services: { listServices: () => ({ services: [aService([{ hostPort: 8080, containerPort: 3000 }])] }) },
        servers: {
          watchServers: async function* (req: unknown, ctx: HandlerContext) {
            yield changed(aServer({ id: "srv_1", name: "hz-1", inventory: { addresses: ["10.0.0.25"] } }));
            yield snapshotComplete;
            yield* quietWatch(req, ctx);
          },
        },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    const link = await within(done).findByRole("link", { name: "10.0.0.25:8080" });
    expect(link.closest(".plan-reach-row")).toHaveTextContent("Private");
  });

  it("arrives with a way to try what it did, in a tab of its own, and not before (ADR 0087)", async () => {
    const tryIt = { href: "https://app.example.com/admin", label: "Try it" };
    const { unmount } = renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: webPlanned() }), tryIt },
      { changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: () => ({}) } },
    );
    await screen.findByRole("button", { name: /Apply/ });
    expect(screen.queryByRole("link", { name: "Try it" })).toBeNull();
    unmount();
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: applied(aServicePlan()) }), tryIt },
      {
        services: { listServices: () => ({ services: [aService([{ hostPort: 8080, containerPort: 3000 }])] }) },
        servers: { watchServers: serversWatch },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    const link = within(done).getByRole("link", { name: "Try it" });
    expect(link).toHaveAttribute("href", "https://app.example.com/admin");
    expect(link).toHaveAttribute("target", "_blank");
    expect(link).toHaveAttribute("rel", "noopener noreferrer");
  });

  it("arrives: the title says it is deployed, and its address is the first line", async () => {
    const change = applied(aServicePlan());
    change.steps = [
      aStep({
        state: StepState.DONE,
        startTime: timestampFromDate(new Date(Date.now() - 6_000)),
        finishTime: timestampFromDate(new Date()),
      }),
    ];
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }), doneLabel: "Open web" },
      {
        services: { listServices: () => ({ services: [aService([{ hostPort: 8080, containerPort: 3000 }])] }) },
        servers: { watchServers: serversWatch },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    const link = await within(done).findByRole("link", { name: "203.0.113.9:8080" });
    expect(link).toHaveAttribute("href", "http://203.0.113.9:8080");
    expect(link.closest(".plan-body")?.firstElementChild).toContainElement(link);
    expect(done).toHaveTextContent("1 replaced");
    expect(done).not.toHaveTextContent("no downtime");
    expect(within(done).queryByRole("alert")).toBeNull();
    expect(done.querySelector(".dw-callout")).toBeNull();
    // With one server the steps say nothing the plan doesn't, once it has landed.
    expect(within(done).queryByRole("region", { name: "Steps" })).toBeNull();
    expect(within(done).getByRole("button", { name: /Open web/ })).toBeVisible();
    await expectAccessible(document.body);
  });

  it("says so when nothing can reach it yet, and what to do about that", async () => {
    const change = applied(aServicePlan());
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }) },
      {
        services: { listServices: () => ({ services: [aService([])] }) },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    expect(await within(done).findByRole("button", { name: "Add a domain" })).toBeVisible();
    expect(within(done).getByRole("button", { name: "Add a port" })).toBeVisible();
    expect(done).toHaveTextContent("Nothing outside hz-1 reaches web yet.");
    await expectAccessible(document.body);
  });

  it("offers a port or a domain for each app, when several have nothing reaching them", async () => {
    const change = applied(aServicePlan());
    const second = create(PlannedResourceSchema, {
      id: "res_api",
      resource: { kind: "service", scope: "env_1", name: "api" },
      action: PlanAction.REPLACE,
    });
    change.plan?.resources.push(second);
    change.plan?.servers[0]?.steps.push(
      create(PlanStepSchema, { resourceId: "res_api", resource: second.resource, action: PlanAction.REPLACE }),
    );
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }) },
      {
        services: {
          listServices: () => ({
            services: [aService([]), { ...aService([]), id: "res_api", resource: second.resource }],
          }),
        },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog");
    expect(await within(done).findByRole("button", { name: "Add a domain to web" })).toBeVisible();
    expect(within(done).getByRole("button", { name: "Add a port to web" })).toBeVisible();
    expect(within(done).getByRole("button", { name: "Add a domain to api" })).toBeVisible();
    expect(within(done).getByRole("button", { name: "Add a port to api" })).toBeVisible();
    expect(done).toHaveTextContent("Nothing outside the server reaches these yet.");
    await expectAccessible(document.body);
  });

  describe("with a domain", () => {
    const aDomain = (
      name: string,
      state: CertificateState,
      message = "",
      service = "web",
      url = `https://${name}`,
    ) => ({
      name,
      url,
      routes: [{ id: `res_${name}`, name: name.replaceAll(".", "-"), service, port: 80 }],
      servers: [{ serverName: "hz-1", status: { domain: name, certificate: { state, message } } }],
    });
    const arrivedWith = (
      domains: ReturnType<typeof aDomain>[],
      ports: MessageInitShape<typeof PortMappingSchema>[] = [],
      change = applied(aServicePlan()),
    ) => {
      const planned = change.plan?.resources[0]?.resource;
      if (planned) planned.scope = "env_1";
      const asked: string[] = [];
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService(ports)] }) },
          domains: {
            listDomains: (req) => {
              asked.push(req.environment);
              return { domains };
            },
          },
          changes: { watchChange: feed<WatchChangeResponse>().stream },
        },
      );
      return asked;
    };

    it("leads with the domain, ahead of a port, and opens it over HTTPS", async () => {
      const user = userEvent.setup();
      const asked = arrivedWith(
        [aDomain("app.example.com", CertificateState.ISSUED)],
        [{ hostPort: 8080, containerPort: 80 }],
      );
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      const link = await within(done).findByRole("link", { name: "app.example.com" });
      expect(link).toHaveAttribute("href", "https://app.example.com");
      expect(asked).toContain("env_1");
      const rows = done.querySelectorAll(".plan-reach-row");
      expect(rows).toHaveLength(2);
      expect(rows[0]).toContainElement(link);
      await user.click(within(done).getByRole("button", { name: "Copy app.example.com" }));
      expect(await navigator.clipboard.readText()).toBe("https://app.example.com");
      await expectAccessible(document.body);
    });

    it("sends a visitor to a tunnel's domain over HTTPS, in its link and its copy, as what's in front ends TLS", async () => {
      const user = userEvent.setup();
      arrivedWith([aDomain("app.example.com", CertificateState.NONE, "", "web", "http://app.example.com")]);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      const link = await within(done).findByRole("link", { name: "app.example.com" });
      expect(link).toHaveAttribute("href", "https://app.example.com");
      expect(link.closest(".plan-reach-row")).toHaveTextContent("HTTPS ends in front");
      await user.click(within(done).getByRole("button", { name: "Copy app.example.com" }));
      expect(await navigator.clipboard.readText()).toBe("https://app.example.com");
      expect(done).not.toHaveTextContent("Nothing outside");
    });

    it("gives http:// only to a route that answers anyone over plain HTTP, and says that's what it does", async () => {
      const user = userEvent.setup();
      const plain = aDomain("app.example.com", CertificateState.NONE, "", "web", "http://app.example.com");
      arrivedWith([
        { ...plain, routes: plain.routes.map((route) => ({ ...route, tls: "off", plainForAnyone: true })) },
      ]);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      const link = await within(done).findByRole("link", { name: "app.example.com" });
      expect(link).toHaveAttribute("href", "http://app.example.com");
      expect(link.closest(".plan-reach-row")).toHaveTextContent("Plain HTTP");
      expect(link.closest(".plan-reach-row")).toHaveTextContent(
        "It answers anyone who can reach this server over plain HTTP",
      );
      await user.click(within(done).getByRole("button", { name: "Copy app.example.com" }));
      expect(await navigator.clipboard.readText()).toBe("http://app.example.com");
    });

    describe("when they can't be read", () => {
      const refused = () => {
        throw new ConnectError("the database is away", Code.Unavailable);
      };

      it("says so and reads them again when you ask, rather than saying nothing or that nothing reaches it", async () => {
        const user = userEvent.setup();
        let fails = true;
        const change = applied(aServicePlan());
        const planned = change.plan?.resources[0]?.resource;
        if (planned) planned.scope = "env_1";
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([])] }) },
            domains: {
              listDomains: () =>
                fails ? refused() : { domains: [aDomain("app.example.com", CertificateState.ISSUED)] },
            },
            changes: { watchChange: feed<WatchChangeResponse>().stream },
          },
        );
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        expect(await within(done).findByText("Couldn't read the addresses this is reached at")).toBeVisible();
        expect(done).toHaveTextContent("The change itself applied.");
        expect(done).not.toHaveTextContent("Nothing outside");
        await expectAccessible(document.body);
        fails = false;
        await user.click(within(done).getByRole("button", { name: "Try again" }));
        expect(await within(done).findByRole("link", { name: "app.example.com" })).toBeVisible();
        expect(within(done).queryByText("Couldn't read the addresses this is reached at")).toBeNull();
      });

      it("still gives the ports it knows", async () => {
        const change = applied(aServicePlan());
        const planned = change.plan?.resources[0]?.resource;
        if (planned) planned.scope = "env_1";
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([{ hostPort: 8080, containerPort: 80 }])] }) },
            domains: { listDomains: refused },
            changes: { watchChange: feed<WatchChangeResponse>().stream },
          },
        );
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        expect(await within(done).findByText("Couldn't read the addresses this is reached at")).toBeVisible();
        expect(await within(done).findByRole("link", { name: /:8080/ })).toBeVisible();
      });

      it("says so of a route it can't name, too, rather than waiting for what won't come", async () => {
        arrivedOnly(aRoutePlan(PlanAction.CREATE), refused);
        expect(await screen.findByText("Couldn't read the addresses this is reached at")).toBeVisible();
      });
    });

    it("says what its certificate is doing until it's there, with nothing to open", async () => {
      arrivedWith([
        aDomain("app.example.com", CertificateState.PENDING, "Waiting for the certificate authority to answer"),
      ]);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      const row = (await within(done).findByText("app.example.com")).closest(".plan-reach-row");
      expect(row).toHaveTextContent("Waiting for the certificate authority to answer");
      expect(within(done).queryByRole("link", { name: /app\.example\.com/ })).toBeNull();
      expect(within(done).queryByRole("button", { name: "Copy app.example.com" })).toBeNull();
    });

    it("follows a certificate until it's there, as the sheet may well still be open", async () => {
      const change = applied(aServicePlan());
      const planned = change.plan?.resources[0]?.resource;
      if (planned) planned.scope = "env_1";
      let domains = [aDomain("app.example.com", CertificateState.PENDING, "Waiting for the certificate authority")];
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService([])] }) },
          domains: { listDomains: () => ({ domains }) },
          changes: { watchChange: feed<WatchChangeResponse>().stream },
        },
      );
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Waiting for the certificate authority");
      domains = [aDomain("app.example.com", CertificateState.ISSUED)];
      expect(await within(done).findByRole("link", { name: "app.example.com" }, { timeout: 7000 })).toBeVisible();
    }, 15_000);

    it("says why a certificate failed, as the server words it", async () => {
      arrivedWith([aDomain("app.example.com", CertificateState.FAILED, "DNS for app.example.com points elsewhere")]);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      const row = (await within(done).findByText("app.example.com")).closest(".plan-reach-row");
      expect(row).toHaveClass("is-failed");
      expect(row).toHaveTextContent("DNS for app.example.com points elsewhere");
    });

    it("leaves out what sends to another app", async () => {
      arrivedWith(
        [aDomain("other.example.com", CertificateState.ISSUED, "", "other")],
        [{ hostPort: 8080, containerPort: 80 }],
      );
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByRole("link", { name: /:8080/ });
      expect(done).not.toHaveTextContent("other.example.com");
    });

    const aRoutePlan = (action: PlanAction) => {
      const change = applied(aServicePlan());
      const resource = change.plan?.resources[0];
      const step = change.plan?.servers[0]?.steps[0];
      if (resource?.resource) resource.resource = { ...resource.resource, kind: "route", name: "app-example-com" };
      if (resource) resource.action = action;
      if (step?.resource) step.resource.kind = "route";
      if (step) step.action = action;
      return change;
    };

    const arrivedOnly = (change: Change, listDomains: () => { domains: ReturnType<typeof aDomain>[] }) => {
      const planned = change.plan?.resources[0]?.resource;
      if (planned) planned.scope = "env_1";
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService([])] }) },
          domains: { listDomains },
          changes: { watchChange: feed<WatchChangeResponse>().stream },
        },
      );
    };

    it("says where a change that is nothing but a route went", async () => {
      arrivedWith([aDomain("app.example.com", CertificateState.ISSUED, "", "web")], [], aRoutePlan(PlanAction.CREATE));
      const link = await screen.findByRole("link", { name: "app.example.com" });
      expect(link).toHaveAttribute("href", "https://app.example.com");
    });

    // On the panel's 30 s: where nothing keeps a read, whatever looks next reads again, which hides a missing refresh.
    describe("that the change itself adds", () => {
      const planned = (change: Change) => {
        const resource = change.plan?.resources[0]?.resource;
        if (resource) resource.scope = "env_1";
        return moved(change, { state: ChangeState.PLANNED });
      };
      const aRouteBeside = (change: Change, scope = "env_1") => {
        change.plan?.resources.push(
          create(PlannedResourceSchema, {
            id: "res_route",
            resource: { kind: "route", scope, name: "app-example-com" },
            action: PlanAction.CREATE,
          }),
        );
        return change;
      };

      it("shows it, though what was read at the review came before it", async () => {
        const user = userEvent.setup();
        const change = planned(aRoutePlan(PlanAction.CREATE));
        let domains: ReturnType<typeof aDomain>[] = [];
        let reads = 0;
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([])] }) },
            domains: {
              listDomains: () => {
                reads += 1;
                return { domains };
              },
            },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              applyChange: () => {
                domains = [aDomain("app.example.com", CertificateState.ISSUED)];
                return { change: moved(change, { state: ChangeState.APPLIED }) };
              },
            },
          },
          { staleTime: 30_000 },
        );
        const review = await screen.findByRole("dialog", { name: "Review plan" });
        await waitFor(() => expect(reads).toBe(1));
        await user.click(within(review).getByRole("button", { name: /Apply plan/ }));
        expect(await screen.findByRole("link", { name: "app.example.com" })).toHaveAttribute(
          "href",
          "https://app.example.com",
        );
      });

      it("doesn't say nothing reaches the app while what it read is from before", async () => {
        const user = userEvent.setup();
        const change = planned(aRouteBeside(aServicePlan()));
        let answer: (domains: { domains: ReturnType<typeof aDomain>[] }) => void = () => {};
        let reads = 0;
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([])] }) },
            domains: {
              listDomains: () => {
                reads += 1;
                if (reads === 1) return { domains: [] };
                return new Promise((resolve) => {
                  answer = resolve;
                });
              },
            },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              applyChange: () => ({ change: moved(change, { state: ChangeState.APPLIED }) }),
            },
          },
          { staleTime: 30_000 },
        );
        const review = await screen.findByRole("dialog", { name: "Review plan" });
        await waitFor(() => expect(reads).toBe(1));
        await user.click(within(review).getByRole("button", { name: /Apply plan/ }));
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        await waitFor(() => expect(reads).toBe(2));
        expect(done).not.toHaveTextContent("Nothing outside");
        act(() => answer({ domains: [aDomain("app.example.com", CertificateState.ISSUED)] }));
        expect(await within(done).findByRole("link", { name: "app.example.com" })).toBeVisible();
        expect(done).not.toHaveTextContent("Nothing outside");
      });

      it("reads each environment a plan spans, for what's in that one", async () => {
        const change = applied(aRouteBeside(aServicePlan(), "env_2"));
        const planned = change.plan?.resources[0]?.resource;
        if (planned) planned.scope = "env_1";
        const asked: string[] = [];
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([{ hostPort: 8080, containerPort: 80 }])] }) },
            domains: {
              listDomains: (req) => {
                asked.push(req.environment);
                return req.environment === "env_2"
                  ? {
                      domains: [
                        aDomain("app.example.com", CertificateState.ISSUED),
                        // A service of this name there isn't the one this plan changes here, and neither is this route.
                        aDomain("elsewhere.example.com", CertificateState.ISSUED, "", "web"),
                      ].map((domain, i) =>
                        i === 0 ? domain : { ...domain, routes: [{ ...domain.routes[0], name: "other" }] },
                      ),
                    }
                  : { domains: [aDomain("web.example.com", CertificateState.ISSUED)] };
              },
            },
            changes: { watchChange: feed<WatchChangeResponse>().stream },
          },
        );
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        expect(await within(done).findByRole("link", { name: "app.example.com" })).toBeVisible();
        expect(within(done).getByRole("link", { name: "web.example.com" })).toBeVisible();
        expect(within(done).getByRole("link", { name: /:8080/ })).toBeVisible();
        expect(within(done).queryByRole("link", { name: "elsewhere.example.com" })).toBeNull();
        expect(asked).toEqual(expect.arrayContaining(["env_1", "env_2"]));
      });

      it("names it at once, from the plan, rather than leaving a gap until it's read", async () => {
        const user = userEvent.setup();
        const route = create(PlannedResourceSchema, {
          id: "res_route",
          resource: { kind: "route", scope: "env_1", name: "app-example-com" },
          action: PlanAction.CREATE,
          changes: [{ path: "domain", op: FieldOp.ADDED, to: "app.example.com" }],
        });
        const change = planned(aServicePlan());
        change.plan?.resources.push(route);
        let reads = 0;
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([])] }) },
            domains: {
              listDomains: () => {
                reads += 1;
                return reads === 1 ? { domains: [] } : new Promise(() => {});
              },
            },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              applyChange: () => ({ change: moved(change, { state: ChangeState.APPLIED }) }),
            },
          },
          { staleTime: 30_000 },
        );
        const review = await screen.findByRole("dialog", { name: "Review plan" });
        await waitFor(() => expect(reads).toBe(1));
        // The review keeps no empty room for it (#821).
        expect(review.querySelector(".plan-room-held")).toBeNull();
        await user.click(within(review).getByRole("button", { name: /Apply plan/ }));
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        const name = await within(done).findByText("app.example.com", { selector: ".plan-reach-at" });
        expect(name.closest(".plan-reach-row")).toHaveTextContent("Waiting for the server");
        expect(done.querySelector(".plan-room-held")).toBeNull();
      });
    });

    it("doesn't say a tunnel's domain is getting a certificate, and lets you go, if its server never reports", async () => {
      const user = userEvent.setup();
      const silent = {
        name: "app.example.com",
        url: "http://app.example.com",
        routes: [{ id: "res_route", name: "app-example-com", service: "web", port: 80, tls: "off" }],
        servers: [{ serverName: "hz-1", stale: false }],
      };
      const change = applied(aServicePlan());
      const planned = change.plan?.resources[0]?.resource;
      if (planned) planned.scope = "env_1";
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService([])] }) },
          domains: { listDomains: () => ({ domains: [silent] }) },
          changes: { watchChange: feed<WatchChangeResponse>().stream },
        },
      );
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      const name = await within(done).findByText("app.example.com");
      const row = name.closest(".plan-reach-row");
      expect(row).toHaveTextContent("Waiting for the server");
      expect(row).not.toHaveTextContent("certificate");
      expect(within(done).queryByRole("link", { name: /app\.example\.com/ })).toBeNull();
      await user.click(within(done).getByRole("button", { name: /Done/ }));
      await waitFor(() => expect(screen.queryByRole("dialog", { name: "web is deployed" })).toBeNull());
    });

    describe("behind a tunnel or a proxy, says what to do next", () => {
      const aTunnelPlan = (proxies: string[], extra: { path: string; to: string }[] = []) => {
        const change = applied(aServicePlan());
        const resource = change.plan?.resources[0];
        if (resource?.resource)
          resource.resource = { ...resource.resource, kind: "route", scope: "env_1", name: "app-example-com" };
        if (resource) {
          resource.action = PlanAction.CREATE;
          resource.changes = [
            { path: "domain", to: "app.example.com" },
            { path: "tls", to: "off" },
            ...proxies.map((to, i) => ({ path: `trusted_proxies[${i}]`, to })),
            ...extra,
          ].map((c) => create(FieldChangeSchema, { ...c, op: FieldOp.ADDED }));
        }
        const step = change.plan?.servers[0]?.steps[0];
        if (step?.resource) step.resource.kind = "route";
        return change;
      };
      const arrived = async (change: Change, more: Api = {}) => {
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            ...more,
            services: { listServices: () => ({ services: [aService([])] }) },
            domains: {
              listDomains: () => ({
                domains: [aDomain("app.example.com", CertificateState.NONE, "", "web", "http://app.example.com")],
              }),
            },
            changes: { watchChange: feed<WatchChangeResponse>().stream },
          },
        );
        const row = (await screen.findByRole("link", { name: "app.example.com" })).closest(".plan-reach-row");
        return row as HTMLElement;
      };

      it("a tunnel: where to point it, what fails, and the guide", async () => {
        // As the server writes it, which is what a plan has.
        const row = await arrived(aTunnelPlan(["127.0.0.1/32"]));
        expect(row).toHaveTextContent(
          /point your tunnel's service at http:\/\/127\.0\.0\.1:80\. https:\/\/ there fails/,
        );
        expect(within(row).getByRole("link", { name: "See the guide" })).toHaveAttribute(
          "href",
          expect.stringContaining("docs/install.md#behind-cloudflare-tunnel"),
        );
      });

      it("Cloudflare's proxy: Flexible, and that a tunnel is better", async () => {
        const row = await arrived(aTunnelPlan(["cloudflare"]));
        expect(row).toHaveTextContent(/Flexible in Cloudflare.*open internet unencrypted.*a tunnel is the better way/);
      });

      it("another proxy: port 80, over http://", async () => {
        const row = await arrived(aTunnelPlan(["172.20.0.0/16"]));
        expect(row).toHaveTextContent(/point what's in front at port 80 on this server, over http:\/\//);
      });

      it("nothing, for one that answers anyone, which works as it is", async () => {
        const row = await arrived(aTunnelPlan([], [{ path: "plain_for_anyone", to: "true" }]));
        expect(row).not.toHaveTextContent("Next,");
      });

      describe("with two servers, says which", () => {
        // Each of what reads the fleet here has its own watch, as nothing above them shares one.
        const two = () => ({
          servers: {
            watchServers: async function* (_req: unknown, ctx: HandlerContext) {
              yield changed(aServer({ id: "srv_1", name: "hz-1" }));
              yield changed(aServer({ id: "srv_2", name: "hz-2" }));
              yield snapshotComplete;
              await untilAborted(ctx.signal);
            },
          },
        });

        it("a tunnel's", async () => {
          const change = aTunnelPlan(["127.0.0.1/32"]);
          const server = change.plan?.servers[0];
          if (server) server.serverName = "hz-2";
          const row = await arrived(change, two());
          await waitFor(() =>
            expect(row).toHaveTextContent(
              /point the tunnel on hz-2 at http:\/\/127\.0\.0\.1:80\..*this route takes no/,
            ),
          );
        });

        it("every server the route runs on", async () => {
          const change = aTunnelPlan(["127.0.0.1/32"]);
          const first = change.plan?.servers[0];
          if (change.plan && first) change.plan.servers = [first, { ...first, serverId: "srv_2", serverName: "hz-2" }];
          const row = await arrived(change, two());
          await waitFor(() => expect(row).toHaveTextContent("point the tunnel on hz-1, hz-2 at http://127.0.0.1:80."));
        });

        it("another proxy's", async () => {
          const change = aTunnelPlan(["172.20.0.0/16"]);
          const server = change.plan?.servers[0];
          if (server) server.serverName = "hz-2";
          const row = await arrived(change, two());
          await waitFor(() => expect(row).toHaveTextContent(/at port 80 on hz-2, over http:\/\//));
        });
      });
    });

    it("leads with the domain someone typed, not the name made from it", async () => {
      const change = aRoutePlan(PlanAction.CREATE);
      const resource = change.plan?.resources[0];
      if (resource)
        resource.changes = [create(FieldChangeSchema, { path: "domain", op: FieldOp.ADDED, to: "app.example.com" })];
      arrivedOnly(change, () => ({ domains: [] }));
      expect(await screen.findByRole("dialog", { name: /app\.example\.com/ })).toBeVisible();
      expect(screen.queryByRole("heading", { name: /app-example-com/ })).toBeNull();
    });

    it("names a route by its domain in what it warns of, too", async () => {
      const change = moved(aRoutePlan(PlanAction.CREATE), { state: ChangeState.PLANNED });
      const resource = change.plan?.resources[0];
      const access = create(HostAccessSchema, { kind: HostAccessKind.TRUSTED_PROXY, path: "127.0.0.1/32" });
      if (resource) {
        resource.changes = [create(FieldChangeSchema, { path: "domain", op: FieldOp.ADDED, to: "app.example.com" })];
        resource.hostAccess = [access];
      }
      const step = change.plan?.servers[0]?.steps[0];
      if (step) step.hostAccess = [access];
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent("app.example.com trusts the proxy at 127.0.0.1/32");
      expect(review).not.toHaveTextContent("app-example-com");
    });

    it("names the route in its uptime check and says how often it runs in a plan note", async () => {
      const change = moved(aRoutePlan(PlanAction.CREATE), { state: ChangeState.PLANNED });
      const plan = change.plan;
      const route = plan?.resources[0];
      const step = plan?.servers[0]?.steps[0];
      if (!plan || !route || !step) throw new Error("the plan needs a route and a step");
      route.id = step.resourceId = "rte_new";
      route.changes = [create(FieldChangeSchema, { path: "domain", op: FieldOp.ADDED, to: "app.example.com" })];
      step.hostAccess = [create(HostAccessSchema, { kind: HostAccessKind.TRUSTED_PROXY, path: "127.0.0.1/32" })];
      plan.resources.push(
        create(PlannedResourceSchema, {
          id: "ach_new",
          resource: { kind: "alert.check", name: "app-example-com" },
          action: PlanAction.CREATE,
          changes: [{ path: "for_route", op: FieldOp.ADDED, to: route.id }],
        }),
      );
      plan.notes = [
        create(PlanNoteSchema, {
          reason: "route_check",
          message: "Watches app.example.com every minute, for its route",
          names: ["app.example.com"],
        }),
      ];
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent("app.example.com trusts the proxy at 127.0.0.1/32 on hz-1");
      const checkNote = within(review).getByText("Checks app.example.com every minute");
      expect(checkNote.closest(".plan-note")).not.toBeNull();
      expect(checkNote.closest(".dw-callout")).toBeNull();
      expect(within(review).getByText("for route").closest("li")).toHaveTextContent(/for route\s*to app\.example\.com/);
      expect(review).not.toHaveTextContent("rte_new");
    });

    it.each([
      ["", "app.example.com sends a certificate's key for app.example.com to hz-1 for the first time"],
      [
        "*.example.com, example.com",
        "app.example.com sends the key of the shared certificate for *.example.com, example.com to hz-1 for the first time",
      ],
    ])("names a shared certificate's names as its key goes to a server (%s)", async (names, says) => {
      const change = moved(aRoutePlan(PlanAction.CREATE), { state: ChangeState.PLANNED });
      const resource = change.plan?.resources[0];
      const access = create(HostAccessSchema, {
        kind: HostAccessKind.CERTIFICATE_KEY,
        path: "app.example.com",
        detail: names,
        address: names ? "crt_wild" : "srv_1",
      });
      if (resource) {
        resource.changes = [create(FieldChangeSchema, { path: "domain", op: FieldOp.ADDED, to: "app.example.com" })];
        resource.hostAccess = [access];
      }
      const step = change.plan?.servers[0]?.steps[0];
      if (step) step.hostAccess = [access];
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent(says);
    });

    it.each([
      ["172.20.0.0/16", true],
      ["2001:db8::/32", true],
      ["10.0.0.5/32", false],
      ["2001:db8::1/128", false],
      ["cloudflare", false],
    ])("says what else %s lets in, if it's a range", async (proxy, wide) => {
      const change = moved(aRoutePlan(PlanAction.CREATE), { state: ChangeState.PLANNED });
      const resource = change.plan?.resources[0];
      const access = create(HostAccessSchema, { kind: HostAccessKind.TRUSTED_PROXY, path: proxy });
      if (resource) {
        resource.changes = [create(FieldChangeSchema, { path: "domain", op: FieldOp.ADDED, to: "app.example.com" })];
        resource.hostAccess = [access];
      }
      const step = change.plan?.servers[0]?.steps[0];
      if (step) step.hostAccess = [access];
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(await within(review).findByText(/trusts the proxy at/)).toBeVisible();
      const says = "Whatever else is in that range can reach the route and say who its client is";
      if (wide) expect(review).toHaveTextContent(says);
      else expect(review).not.toHaveTextContent(says);
    });

    it("says what else a range lets in where a step says what it reaches, too", async () => {
      const change = moved(aRoutePlan(PlanAction.CREATE), { state: ChangeState.PLANNED });
      const access = create(HostAccessSchema, { kind: HostAccessKind.TRUSTED_PROXY, path: "172.20.0.0/16" });
      const first = change.plan?.servers[0];
      const step = first?.steps[0];
      if (step) step.hostAccess = [access];
      // Steps say this for a fleet: with one server, the notice does.
      if (change.plan && first) change.plan.servers = [first, { ...first, serverId: "srv_2", serverName: "hz-2" }];
      renderWithApi(<PlanSteps plan={change.plan} progress={[]} />, {});
      expect((await screen.findAllByText(/Whatever else is in that range can reach the route/)).length).toBe(2);
    });

    it("says nothing of what DNS said once the domain serves", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, { domain: "app.example.com", state: DomainCheckState.NO_RECORD });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.ISSUED)], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByRole("link", { name: "app.example.com" });
      await waitFor(() => expect(done).not.toHaveTextContent("its certificate can't come"));
    });

    it("names no private address as where to point DNS", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, {
          domain: "app.example.com",
          state: DomainCheckState.NO_RECORD,
          here: ["10.0.0.25"],
        });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent(
        "Point an A record at this server's public address. Dockwell only sees 10.0.0.25 here, which is private, so the internet can't reach it",
      );
      expect(done).not.toHaveTextContent("record at 10.0.0.25");
    });

    it("says a record points elsewhere without calling a private address this server", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, {
          domain: "app.example.com",
          state: DomainCheckState.ELSEWHERE,
          found: ["10.9.9.9"],
          here: ["10.0.0.25"],
        });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent(
        "DNS for app.example.com points at 10.9.9.9, not this server, so its certificate can't come yet. Point an A record at this server's public address. Dockwell only sees 10.0.0.25 here, which is private, so the internet can't reach it. If a tunnel or a proxy in front ends TLS",
      );
      expect(done).not.toHaveTextContent("not this server (10.0.0.25)");
    });

    it("lists addresses as the CLI does", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, {
          domain: "app.example.com",
          state: DomainCheckState.NO_RECORD,
          here: ["10.0.0.5", "10.0.0.6", "10.0.0.7"],
        });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent("Dockwell only sees 10.0.0.5, 10.0.0.6 and 10.0.0.7 here, which are private");
    });

    it("says a looked-up address is unproven", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, {
          domain: "app.example.com",
          state: DomainCheckState.NO_RECORD,
          publicAddresses: ["203.0.113.7"],
          unprovenAddresses: ["203.0.113.7"],
          here: ["192.168.1.20", "203.0.113.7"],
        });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent(
        "Point an A record at 203.0.113.7, which is how this server reaches the internet. If it's behind a router, that record won't reach it without a forwarded port, and a tunnel needs neither",
      );
    });

    it.each([
      {
        name: "says AAAA for an IPv6 way out",
        check: {
          publicAddresses: ["2001:db8::7"],
          unprovenAddresses: ["2001:db8::7"],
          here: ["fd00::5", "2001:db8::7"],
        },
        says: "Point an AAAA record at 2001:db8::7, which is how this server reaches the internet.",
      },
      {
        name: "tells a way in from a way out",
        check: {
          publicAddresses: ["203.0.113.7"],
          unprovenAddresses: ["203.0.113.7"],
          here: ["10.0.0.5", "2001:db8::5", "203.0.113.7"],
        },
        says: "Point an AAAA record at this server, 2001:db8::5. Point an A record at 203.0.113.7, which is how",
      },
      {
        name: "names both when each has a way in",
        check: { publicAddresses: ["203.0.113.50", "2001:db8::9"], here: ["10.0.0.25", "203.0.113.50", "2001:db8::9"] },
        says: "Point an A or AAAA record at 203.0.113.50 or 2001:db8::9; it comes once you do",
      },
      {
        name: "names no private address it was told",
        check: { publicAddresses: ["10.0.0.9"], here: ["10.0.0.25"] },
        says: "Dockwell only sees 10.0.0.25 here, which is private",
      },
    ])("$name", async ({ check, says }) => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, {
          domain: "app.example.com",
          state: DomainCheckState.NO_RECORD,
          ...check,
        });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent(says);
      expect(done).not.toHaveTextContent("10.0.0.9");
    });

    it("says a record on Cloudflare's proxy can block the certificate, and what to do", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, {
          domain: "app.example.com",
          state: DomainCheckState.ELSEWHERE,
          found: ["104.16.0.1"],
          proxied: true,
          here: ["10.0.0.25"],
        });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent(
        "DNS for app.example.com points at Cloudflare's proxy, which can block the certificate authority's check, so its certificate may not come. Set the record to DNS only",
      );
      expect(done).not.toHaveTextContent("Point an A record");
    });

    it("keeps saying what DNS said while it hasn't served", async () => {
      const change = applied(aServicePlan());
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.domainCheck = create(DomainCheckSchema, { domain: "app.example.com", state: DomainCheckState.NO_RECORD });
      }
      arrivedWith([aDomain("app.example.com", CertificateState.PENDING, "Asking")], [], change);
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await within(done).findByText("Asking");
      expect(done).toHaveTextContent("its certificate can't come");
    });

    it("says plainly which app a domain leaves, and for which", async () => {
      const change = moved(aRoutePlan(PlanAction.UPDATE), { state: ChangeState.PLANNED });
      const step = change.plan?.servers[0]?.steps[0];
      if (step) step.moves = create(RouteMoveSchema, { where: "app.example.com", from: "api", to: "web" });
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent("app.example.com leaves api, and goes to web.");
    });

    it("says where a domain that redirects sends, and the app it stops sending to", async () => {
      const change = moved(aRoutePlan(PlanAction.UPDATE), { state: ChangeState.PLANNED });
      const step = change.plan?.servers[0]?.steps[0];
      if (step) {
        step.redirects = create(RouteRedirectsSchema, {
          where: "app.example.com",
          to: "https://example.com",
          leaves: "web",
        });
      }
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent(
        "app.example.com stops sending to web, and redirects to https://example.com, permanently, keeping the path.",
      );
      // Browsers keep a permanent one: said once, in one line (ADR 0070).
      expect(
        within(review).getAllByText("Browsers keep a permanent redirect for up to a day, through an undo too."),
      ).toHaveLength(1);
    });

    it("says a domain that stops redirecting goes to its app, and a kept prefix keeps the whole path", async () => {
      const change = moved(aRoutePlan(PlanAction.UPDATE), { state: ChangeState.PLANNED });
      const server = change.plan?.servers[0];
      const step = server?.steps[0];
      if (server && step) {
        step.redirects = create(RouteRedirectsSchema, {
          where: "www.example.com",
          to: "https://example.com",
          stops: true,
          sendsTo: "web",
        });
        server.steps.push(
          create(PlanStepSchema, {
            ...step,
            resourceId: "rte_two",
            redirects: create(RouteRedirectsSchema, {
              where: "example.com/old-blog",
              to: "https://blog.example.com",
              temporary: true,
              keepPrefix: true,
            }),
          }),
        );
      }
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent("www.example.com stops redirecting to https://example.com, and sends to web.");
      expect(review).not.toHaveTextContent("www.example.com redirects to");
      expect(review).toHaveTextContent(
        "example.com/old-blog redirects to https://blog.example.com, temporarily, keeping the whole path.",
      );
    });

    it("says once, in its place, that a redirect sent back goes round in browsers that kept the earlier one", async () => {
      const change = moved(aRoutePlan(PlanAction.UPDATE), { state: ChangeState.PLANNED });
      const step = change.plan?.servers[0]?.steps[0];
      if (step) step.redirects = create(RouteRedirectsSchema, { where: "www.example.com", to: "https://example.com" });
      change.plan?.notes.push(
        create(PlanNoteSchema, {
          reason: "redirect_reversed",
          message: "Browsers keep example.com's earlier redirect to www.example.com for up to a day.",
          names: ["example.com", "www.example.com"],
        }),
      );
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(
        within(review).getAllByText(
          "Browsers keep example.com's earlier redirect to www.example.com for up to a day. Anyone who loaded example.com since goes round in a circle until it expires: clearing the browser's cache ends it sooner.",
        ),
      ).toHaveLength(1);
      expect(
        within(review).queryByText("Browsers keep a permanent redirect for up to a day, through an undo too."),
      ).toBeNull();
    });

    it("says browsers keep a permanent redirect once, however many it makes, and not for a temporary one", async () => {
      const change = moved(aRoutePlan(PlanAction.UPDATE), { state: ChangeState.PLANNED });
      const server = change.plan?.servers[0];
      const step = server?.steps[0];
      if (server && step) {
        step.redirects = create(RouteRedirectsSchema, { where: "www.example.com", to: "https://example.com" });
        server.steps.push(
          create(PlanStepSchema, {
            ...step,
            resourceId: "rte_two",
            redirects: create(RouteRedirectsSchema, { where: "old.example.com", to: "https://example.com" }),
          }),
        );
      }
      const { unmount } = renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(
        within(review).getAllByText("Browsers keep a permanent redirect for up to a day, through an undo too."),
      ).toHaveLength(1);
      unmount();

      for (const s of server?.steps ?? []) if (s.redirects) s.redirects.temporary = true;
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const again = await screen.findByRole("dialog", { name: "Review plan" });
      expect(again).toHaveTextContent(
        "www.example.com redirects to https://example.com, temporarily, keeping the path.",
      );
      expect(
        within(again).queryByText("Browsers keep a permanent redirect for up to a day, through an undo too."),
      ).toBeNull();
    });

    it("says it goes to a port, when that's where it goes", async () => {
      const change = moved(aRoutePlan(PlanAction.UPDATE), { state: ChangeState.PLANNED });
      const step = change.plan?.servers[0]?.steps[0];
      if (step) step.moves = create(RouteMoveSchema, { where: "app.example.com", from: "api", toPort: 8080 });
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review).toHaveTextContent("app.example.com leaves api, and goes to port 8080 on the server.");
    });

    describe("with many of them", () => {
      const many = (n: number, broken?: number) =>
        Array.from({ length: n }, (_, i) =>
          aDomain(
            `site-${i + 1}.example.com`,
            i === broken ? CertificateState.FAILED : CertificateState.ISSUED,
            i === broken ? "DNS points elsewhere" : "",
          ),
        );

      it("folds them after a few, so the plan is still there to see, and opens them when asked", async () => {
        const user = userEvent.setup();
        arrivedWith(many(14), [{ hostPort: 8080, containerPort: 80 }]);
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        await within(done).findByRole("link", { name: "site-1.example.com" });
        expect(done.querySelectorAll(".plan-reach-row.is-domain")).toHaveLength(3);
        const more = within(done).getByRole("button", { name: "and 12 more" });
        await expectAccessible(document.body);
        await user.click(more);
        expect(done.querySelectorAll(".plan-reach-row.is-domain")).toHaveLength(14);
        expect(within(done).getByRole("link", { name: /:8080/ })).toBeVisible();
        expect(within(done).queryByRole("button", { name: /more$/ })).toBeNull();
      });

      it("doesn't fold what fits", async () => {
        arrivedWith(many(3));
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        await within(done).findByRole("link", { name: "site-3.example.com" });
        expect(within(done).queryByRole("button", { name: /more$/ })).toBeNull();
      });

      it("leads with what's wrong, so folding doesn't hide it", async () => {
        arrivedWith(many(14, 11));
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        const first = await within(done).findByText("site-12.example.com", { selector: ".plan-reach-at" });
        expect(done.querySelector(".plan-reach-row")).toContainElement(first);
      });

      it("leads with what the change itself makes, ahead of what's wrong", async () => {
        const change = applied(aServicePlan());
        const planned = change.plan?.resources[0]?.resource;
        if (planned) planned.scope = "env_1";
        change.plan?.resources.push(
          create(PlannedResourceSchema, {
            id: "res_route",
            resource: { kind: "route", scope: "env_1", name: "site-14-example-com" },
            action: PlanAction.CREATE,
            changes: [{ path: "domain", op: FieldOp.ADDED, to: "site-14.example.com" }],
          }),
        );
        arrivedWith(many(14, 0), [], change);
        const done = await screen.findByRole("dialog", { name: "web is deployed" });
        const first = await within(done).findByText("site-14.example.com", {
          selector: "a.plan-reach-at code, code.plan-reach-at",
        });
        expect(done.querySelector(".plan-reach-row")).toContainElement(first);
        expect(done.querySelectorAll(".plan-reach-row")[1]).toHaveTextContent("site-1.example.com");
      });

      it("holds room from Apply on for what will show, and the line for the rest", async () => {
        const user = userEvent.setup();
        const change = aServicePlan();
        const planned = change.plan?.resources[0]?.resource;
        if (planned) planned.scope = "env_1";
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          {
            services: { listServices: () => ({ services: [aService([])] }) },
            domains: { listDomains: () => ({ domains: many(14) }) },
            changes: {
              watchChange: feed<WatchChangeResponse>().stream,
              applyChange: () => ({ change: moved(change, { state: ChangeState.APPLYING }) }),
            },
          },
        );
        const review = await screen.findByRole("dialog", { name: "Review plan" });
        expect(review.querySelector(".plan-room-held")).toBeNull();
        await user.click(within(review).getByRole("button", { name: /Apply plan/ }));
        await waitFor(() => expect(document.querySelectorAll(".plan-room-held .is-domain")).toHaveLength(3));
        expect(document.querySelectorAll(".plan-room-held > .plan-reach-row:not(.is-domain)")).toHaveLength(1);
      });
    });

    describe("as a route goes", () => {
      const going = (find: VisitorsFind, where = "app.example.com", domain = "app.example.com") => {
        const change = moved(aRoutePlan(PlanAction.DELETE), { state: ChangeState.PLANNED });
        const resource = change.plan?.resources[0];
        if (resource)
          resource.changes = [create(FieldChangeSchema, { path: "domain", op: FieldOp.REMOVED, from: domain })];
        const step = change.plan?.servers[0]?.steps[0];
        if (step) step.goes = create(RouteGoesSchema, { where, domain, find });
        return change;
      };
      it("says how many addresses go, when several do", async () => {
        const change = going(VisitorsFind.REFUSED);
        const steps = change.plan?.servers[0]?.steps;
        const first = steps?.[0];
        if (first)
          steps?.push(
            create(PlanStepSchema, {
              ...first,
              resourceId: "res_other",
              goes: create(RouteGoesSchema, {
                where: "b.example.com",
                domain: "b.example.com",
                find: VisitorsFind.REFUSED,
              }),
            }),
          );
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          { changes: { watchChange: feed<WatchChangeResponse>().stream } },
        );
        const review = await screen.findByRole("dialog", { name: "Review plan" });
        expect(review).toHaveTextContent("visitors lose 2 addresses");
        expect(review).not.toHaveTextContent("no downtime expected");
      });

      it("says it on a step too, where a fleet's steps say the rest", async () => {
        const change = going(VisitorsFind.REFUSED);
        const first = change.plan?.servers[0];
        if (change.plan && first) change.plan.servers = [first, { ...first, serverId: "srv_2", serverName: "hz-2" }];
        renderWithApi(<PlanSteps plan={change.plan} progress={[]} />, {});
        expect(await screen.findAllByText(/Anyone visiting app\.example\.com gets a refused connection/)).toHaveLength(
          2,
        );
      });

      it.each([
        [VisitorsFind.REFUSED, /gets a refused connection/],
        [VisitorsFind.TLS_ERROR, /gets a browser's connection error/],
        [VisitorsFind.NOT_FOUND, /What's in front gets a 404/],
        [VisitorsFind.REST, /gets what the rest of app\.example\.com serves/],
        [VisitorsFind.NOTHING_BEHIND, /What's in front can't connect for app\.example\.com/],
        [VisitorsFind.UNSPECIFIED, /stops reaching it/],
      ])("says what a visitor finds, and never that nothing goes down: %s", async (find, words) => {
        const change = going(find);
        renderSheet(
          { kind: "plan", make: () => Promise.resolve({ change }) },
          { changes: { watchChange: feed<WatchChangeResponse>().stream } },
        );
        const review = await screen.findByRole("dialog", { name: "Review plan" });
        expect(review).toHaveTextContent(words);
        expect(review).toHaveTextContent("visitors lose app.example.com");
        expect(review).not.toHaveTextContent("no downtime expected");
        // The button says what someone typed, too.
        expect(within(review).getByRole("button", { name: /^Delete app\.example\.com/ })).toBeVisible();
      });
    });

    it("says nothing of a route the change took away", async () => {
      arrivedWith([aDomain("app.example.com", CertificateState.ISSUED, "", "web")], [], aRoutePlan(PlanAction.DELETE));
      await screen.findByRole("dialog");
      await new Promise((resolve) => setTimeout(resolve, 50));
      expect(screen.queryByRole("link", { name: "app.example.com" })).toBeNull();
    });

    it("waits to say nothing reaches it until it has read the domains", async () => {
      const change = applied(aServicePlan());
      const planned = change.plan?.resources[0]?.resource;
      if (planned) planned.scope = "env_1";
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService([])] }) },
          domains: { listDomains: () => new Promise(() => {}) },
          changes: { watchChange: feed<WatchChangeResponse>().stream },
        },
      );
      const done = await screen.findByRole("dialog", { name: "web is deployed" });
      await new Promise((resolve) => setTimeout(resolve, 50));
      expect(done).not.toHaveTextContent("Nothing outside");
    });
  });

  it("says at once that a new app with no port can't be reached, before the list is read again", async () => {
    const change = applied(aServicePlan());
    const [resource] = change.plan?.resources ?? [];
    const step = change.plan?.servers[0]?.steps[0];
    if (!resource || !step) throw new Error("no step");
    resource.action = PlanAction.CREATE;
    step.action = PlanAction.CREATE;
    resource.changes = [create(FieldChangeSchema, { path: "app.image", op: FieldOp.ADDED, to: "nginx:1.28" })];
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }) },
      {
        services: { listServices: () => new Promise(() => {}) },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    expect(await within(done).findByRole("button", { name: "Add a domain" })).toBeVisible();
  });

  it("waits for the list after a change to its ports, rather than saying nothing reaches what just got one", async () => {
    const change = applied(aServicePlan());
    const resource = change.plan?.resources[0];
    if (resource)
      resource.changes = [create(FieldChangeSchema, { path: "app.ports[0]", op: FieldOp.ADDED, to: "8080:80" })];
    let answer: (list: { services: MessageInitShape<typeof ServiceInfoSchema>[] }) => void = () => {};
    let reads = 0;
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }) },
      {
        services: {
          listServices: () => {
            reads += 1;
            if (reads === 1) return { services: [aService([])] };
            return new Promise((resolve) => {
              answer = resolve;
            });
          },
        },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
      { staleTime: 30_000 },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    await waitFor(() => expect(reads).toBeGreaterThanOrEqual(2));
    expect(done).not.toHaveTextContent("Nothing outside");
    expect(within(done).queryByRole("button", { name: "Add a port" })).toBeNull();
    act(() => answer({ services: [aService([{ hostPort: 8080, containerPort: 80 }])] }));
    expect(await within(done).findByRole("link", { name: /:8080/ })).toBeVisible();
  });

  describe("holds room for what its arrival will say, from Apply on (#821)", () => {
    /** Applies a plan whose apply goes on, and gives the room it holds then, none of which the review had. */
    const applying = async () => {
      const user = userEvent.setup();
      const review = await screen.findByRole("dialog", { name: "Review plan" });
      expect(review.querySelector(".plan-room-held")).toBeNull();
      await user.click(within(review).getByRole("button", { name: /Apply plan/ }));
      await waitFor(() => expect(document.querySelector(".plan-room-held")).not.toBeNull());
      return () => document.querySelector(".plan-room-held");
    };
    const goesOn = (change: Change) => () => ({ change: moved(change, { state: ChangeState.APPLYING }) });
    it("a line for what a server says of a domain, which it knows already", async () => {
      const change = aServicePlan();
      const planned = change.plan?.resources[0]?.resource;
      if (planned) planned.scope = "env_1";
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService([])] }) },
          domains: {
            listDomains: () => ({
              domains: [
                {
                  name: "app.example.com",
                  url: "https://app.example.com",
                  routes: [{ id: "rte_1", name: "app", service: "web", port: 80 }],
                  servers: [
                    {
                      serverName: "hz-1",
                      status: { certificate: { state: CertificateState.PENDING, message: "Asking for it" } },
                    },
                  ],
                },
              ],
            }),
          },
          changes: { watchChange: feed<WatchChangeResponse>().stream, applyChange: goesOn(change) },
        },
      );
      const held = await applying();
      await waitFor(() =>
        expect(held()?.querySelector(".plan-reach-how")).toHaveAttribute("data-words", "Asking for it"),
      );
    });

    const heldWhileApplying = async (change: Change, ports: MessageInitShape<typeof PortMappingSchema>[]) => {
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: { listServices: () => ({ services: [aService(ports)] }) },
          changes: { watchChange: feed<WatchChangeResponse>().stream, applyChange: goesOn(change) },
        },
      );
      return applying();
    };

    it("a row for each port the app has", async () => {
      const held = await heldWhileApplying(aServicePlan(), [
        { hostPort: 8080, containerPort: 80 },
        { hostPort: 8443, containerPort: 443 },
      ]);
      await waitFor(() => expect(held()?.querySelectorAll(".plan-reach-row")).toHaveLength(2));
    });

    it("and for one the plan adds", async () => {
      const change = aServicePlan();
      const resource = change.plan?.resources[0];
      if (resource)
        resource.changes = [create(FieldChangeSchema, { path: "app.ports[0]", op: FieldOp.ADDED, to: "8080:80" })];
      const held = await heldWhileApplying(change, []);
      await waitFor(() => expect(held()?.querySelectorAll(".plan-reach-row")).toHaveLength(1));
      expect(held()?.querySelector(".plan-unreached")).toBeNull();
    });

    it("and doesn't count a port twice, once the list has what the plan adds", async () => {
      const change = aServicePlan();
      const resource = change.plan?.resources[0];
      if (resource) {
        resource.baseRevision = 2n;
        resource.changes = [create(FieldChangeSchema, { path: "app.ports[0]", op: FieldOp.ADDED, to: "8080:80" })];
      }
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        {
          services: {
            listServices: () => ({
              services: [{ ...aService([{ hostPort: 8080, containerPort: 80 }]), revision: 3n }],
            }),
          },
          changes: { watchChange: feed<WatchChangeResponse>().stream, applyChange: goesOn(change) },
        },
      );
      const held = await applying();
      await waitFor(() => expect(held()?.querySelectorAll(".plan-reach-row")).toHaveLength(1));
    });

    it("and none for one the plan takes away, which leaves saying nothing reaches it", async () => {
      const change = aServicePlan();
      const resource = change.plan?.resources[0];
      if (resource)
        resource.changes = [create(FieldChangeSchema, { path: "app.ports[0]", op: FieldOp.REMOVED, from: "8080:80" })];
      const held = await heldWhileApplying(change, [{ hostPort: 8080, containerPort: 80 }]);
      await waitFor(() => expect(held()?.querySelector(".plan-unreached")).not.toBeNull());
      expect(held()?.querySelector("[data-words]")).toHaveAttribute(
        "data-words",
        "Nothing outside hz-1 reaches web yet.",
      );
    });
  });

  it("doesn't call a change on record live, as it may not be any more", async () => {
    renderSheet(
      { kind: "change", id: "chg_web" },
      {
        changes: {
          getChange: () => ({ change: applied(aServicePlan()) }),
          watchChange: feed<WatchChangeResponse>().stream,
        },
      },
    );
    const record = await screen.findByRole("dialog", { name: "Applied" });
    expect(record).toHaveTextContent(/Applied .* by Mira Chen/);
    expect(record).toHaveTextContent("1 replaced");
  });

  it("links a landed change's app and domain, and not what it deleted (#802)", async () => {
    const change = applied(aServicePlan());
    if (change.plan) {
      change.plan.resources = [
        create(PlannedResourceSchema, {
          id: "rte_code",
          resource: { kind: "route", scope: "env_1", name: "code-web" },
          action: PlanAction.CREATE,
          changes: [
            { path: "domain", op: FieldOp.ADDED, to: "git.example.com" },
            { path: "service", op: FieldOp.ADDED, to: "gitea" },
          ],
        }),
        create(PlannedResourceSchema, {
          id: "rte_old",
          resource: { kind: "route", scope: "env_1", name: "old-web" },
          action: PlanAction.DELETE,
          changes: [{ path: "domain", op: FieldOp.REMOVED, from: "old.example.com" }],
        }),
      ];
    }
    // Its own page, which opens the sheet over Activity, under the router as the panel has it.
    renderAt("/changes/chg_web", {
      changes: { getChange: () => ({ change }), watchChange: feed<WatchChangeResponse>().stream },
      events: { watchEvents: quietWatch },
      services: {
        listServices: () => ({
          services: [{ id: "svc_gitea", resource: { kind: "service", scope: "env_1", name: "gitea" } }],
        }),
      },
    });
    const record = await screen.findByRole("dialog", { name: "Applied" });
    expect(await within(record).findByRole("link", { name: "Open the app gitea" })).toHaveAttribute(
      "href",
      "/apps/svc_gitea",
    );
    expect(within(record).getByRole("link", { name: "Open git.example.com in Domains" })).toHaveAttribute(
      "href",
      "/domains?q=git.example.com",
    );
    expect(within(record).queryByRole("link", { name: /old\.example\.com/ })).toBeNull();
  });

  it.each([
    ["hetzner", "Disconnect Hetzner Cloud"],
    ["digitalocean", "Disconnect DigitalOcean"],
    ["vultr", "Disconnect Vultr"],
  ])("a plan that only deletes the %s connection says Disconnect on its button (ADR 0146)", async (name, words) => {
    const disconnect = aServicePlan();
    const plan = disconnect.plan;
    const resource = plan?.resources[0];
    if (!plan || !resource?.resource) throw new Error("no resource");
    plan.summary = create(PlanSummarySchema, { destroy: 1 });
    resource.action = PlanAction.DELETE;
    resource.resource.kind = "cloud.project";
    resource.resource.name = name;
    plan.servers = [];
    disconnect.summary = words;
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: disconnect }) },
      { changes: { watchChange: feed<WatchChangeResponse>().stream } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    expect(await within(sheet).findByRole("button", { name: new RegExp(words) })).toHaveClass("dw-btn-danger");
    expect(within(sheet).queryByRole("button", { name: new RegExp(`Delete ${name}`) })).toBeNull();
  });

  it("deleting says what it does: it stops, for good, with Delete all the way and the danger button", async () => {
    const user = userEvent.setup();
    const deleting = aServicePlan();
    const plan = deleting.plan;
    const resource = plan?.resources[0];
    const server = plan?.servers[0];
    if (!plan || !resource || !server?.steps[0]) throw new Error("no step");
    plan.summary = create(PlanSummarySchema, { destroy: 1 });
    resource.action = PlanAction.DELETE;
    server.steps[0].action = PlanAction.DELETE;
    server.steps[0].downtime = undefined;
    server.downtime = undefined;
    deleting.summary = "Delete web";
    const watch = feed<WatchChangeResponse>();
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: deleting }) },
      { changes: { watchChange: watch.stream, applyChange: () => ({ change: deleting }) } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    await within(sheet).findByText("to delete");
    // Said once, and in agreement with the footer beside it.
    expect(sheet.textContent?.match(/stops/g)).toHaveLength(1);
    expect(sheet).toHaveTextContent(/hz-1 · web stops, and you can undo this until \d+ \w+( \d{4})?\./);
    expect(sheet).toHaveTextContent("Undo for 7 days");
    expect(sheet).not.toHaveTextContent("doesn't come back");
    expect(sheet).not.toHaveTextContent(/no downtime/i);
    expect(sheet).not.toHaveTextContent(/destroy/i);
    expect(sheet).toHaveTextContent("Delete");
    const apply = within(sheet).getByRole("button", { name: /Delete web/ });
    expect(apply).toHaveClass("dw-btn-danger");
    await user.click(apply);
    act(() => watch.push(watched(applied(deleting))));
    const done = await screen.findByRole("dialog", { name: "web is deleted" });
    expect(done).toHaveTextContent("1 deleted");
    expect(done).toHaveTextContent("Deleted");
    expect(done).not.toHaveTextContent(/destroy/i);
  });

  describe("deleting data", () => {
    function deletingData(kind: string, name: string): Change {
      const change = aServicePlan();
      const plan = change.plan;
      const resource = plan?.resources[0];
      const server = plan?.servers[0];
      const step = server?.steps[0];
      if (!plan || !resource?.resource || !server || !step?.resource) throw new Error("no step");
      plan.summary = create(PlanSummarySchema, { destroy: 1 });
      resource.resource.kind = kind;
      resource.resource.name = name;
      resource.action = PlanAction.DELETE;
      step.resource.kind = kind;
      step.resource.name = name;
      step.action = PlanAction.DELETE;
      step.destroysData = true;
      step.downtime = undefined;
      server.downtime = undefined;
      change.summary = `Delete ${name}`;
      return change;
    }

    it("says a deleted volume's data is kept for 7 days, as the server keeps it, and undo brings it back", async () => {
      const change = deletingData("volume", "data");
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      expect(await within(sheet).findByText("hz-1 keeps data's data for 7 days, then deletes it")).toBeVisible();
      expect(sheet).toHaveTextContent("Undoing this brings it back until then.");
      expect(sheet).toHaveTextContent("kept 7 days, then deleted");
      expect(sheet).toHaveTextContent("Undo for 7 days");
      expect(sheet).not.toHaveTextContent("doesn't come back");
      expect(sheet).not.toHaveTextContent("may not bring it back");
    });

    it("says a deleted SQL database's data is kept for 7 days and undo brings it back (H4)", async () => {
      const change = deletingData("database.user", "shop");
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      expect(await within(sheet).findByText("hz-1 keeps shop's data for 7 days, then deletes it")).toBeVisible();
      expect(sheet).toHaveTextContent("Undoing this brings it back until then.");
      expect(sheet).toHaveTextContent("kept 7 days, then deleted");
      expect(sheet).not.toHaveTextContent("doesn't come back");
    });

    it("says a non-kept destructive step loses data permanently", async () => {
      const change = deletingData("service", "shop");
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      expect(await within(sheet).findByText("shop loses its data on hz-1")).toBeVisible();
      expect(sheet).toHaveTextContent("doesn't come back");
      expect(sheet).not.toHaveTextContent("kept 7 days");
    });

    it("shows single-database wording and concise notice for a dump import plan (L10a, L10f)", async () => {
      const change = deletingData("volume", "data");
      const server = change.plan?.servers[0];
      const step = server?.steps[0];
      const resource = change.plan?.resources[0];
      if (!server || !step || !resource) throw new Error("expected plan step");
      step.action = PlanAction.REPLACE;
      resource.action = PlanAction.REPLACE;
      step.restore = create(RestorePlanSchema, {
        method: BackupMethod.DUMP,
        database: "PostgreSQL",
        databaseName: "reports",
        importFile: "seed.sql",
        importFormat: "sql",
        sizeBytes: 1024n,
      });
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );
      const sheet = await screen.findByRole("dialog", { name: "Review plan" });
      expect(await within(sheet).findByText("Imports seed.sql into reports on hz-1")).toBeVisible();
      expect(sheet).toHaveTextContent("reports is backed up first and put back if the import fails.");
      expect(sheet).not.toHaveTextContent("streaming");
      expect(sheet).toHaveTextContent("Imports seed.sql");
    });
  });

  describe("an upgrade that backs up first", () => {
    const upgrade = (reason: string, names: string[] = []) => {
      const change = moved(aServicePlan(), { state: ChangeState.FAILED, error: "It stopped." });
      if (change.plan) {
        const server = change.plan.servers[0];
        server?.steps.unshift(
          create(PlanStepSchema, {
            resourceId: "res_data",
            resource: { kind: "volume", name: "data" },
            action: PlanAction.UPDATE,
            backupFirst: { method: BackupMethod.COPY, stops: ["web", "worker"] },
          }),
        );
        change.plan.notes = [
          create(PlanNoteSchema, {
            reason,
            names,
            message: "The server's words",
            resource: { kind: "project", name: "thing" },
          }),
        ];
      }
      return change;
    };
    const ran = (resourceId: string, state: StepState) =>
      create(StepProgressSchema, {
        serverId: "srv_1",
        resourceId,
        state,
        startTime: timestampFromDate(new Date("2026-11-07T03:00:00Z")),
      });
    const show = (change: Change) =>
      renderSheet(
        { kind: "plan", make: () => Promise.resolve({ change }) },
        { changes: { watchChange: feed<WatchChangeResponse>().stream } },
      );

    it("says nothing of restoring a backup that never came to be", async () => {
      show({ ...upgrade("backup_first"), steps: [ran("res_data", StepState.FAILED)] });
      const sheet = await screen.findByRole("dialog");
      await within(sheet).findByText(/It stopped/);
      expect(sheet).not.toHaveTextContent("restore the backup taken first");
      expect(within(sheet).queryByText("The data stays as it is now")).toBeNull();
    });

    it("says to restore it once something after it has run", async () => {
      show({ ...upgrade("backup_first"), steps: [ran("res_data", StepState.DONE), ran("res_web", StepState.FAILED)] });
      const sheet = await screen.findByRole("dialog");
      await within(sheet).findByText("The data stays as it is now");
      expect(sheet).toHaveTextContent("restore the backup taken first");
    });

    it("says how a backup is taken, and what stops for it", async () => {
      show({ ...upgrade("backup_first"), steps: [ran("res_data", StepState.DONE), ran("res_web", StepState.FAILED)] });
      const sheet = await screen.findByRole("dialog");
      expect(await within(sheet).findByText(/with web and worker stopped for an exact copy/)).toBeVisible();
    });

    it("says how a dump is taken, with nothing stopped", async () => {
      const change = upgrade("backup_first");
      const first = change.plan?.servers[0]?.steps[0]?.backupFirst;
      if (first) {
        first.method = BackupMethod.DUMP;
        first.database = "PostgreSQL";
        first.stops = [];
      }
      show({ ...change, steps: [ran("res_data", StepState.DONE), ran("res_web", StepState.FAILED)] });
      const sheet = await screen.findByRole("dialog");
      expect(await within(sheet).findByText(/with PostgreSQL's own dump, with nothing stopped/)).toBeVisible();
    });

    it("names each app's database a dump takes alone, each a backup of its own", async () => {
      const change = upgrade("backup_first");
      const first = change.plan?.servers[0]?.steps[0]?.backupFirst;
      if (first) {
        first.method = BackupMethod.DUMP;
        first.database = "PostgreSQL";
        first.stops = [];
        first.databaseName = "blog";
        first.also = [create(DatabaseDumpSchema, { backupId: "bkp_2", databaseName: "tools" })];
      }
      show({ ...change, steps: [ran("res_data", StepState.DONE), ran("res_web", StepState.FAILED)] });
      const sheet = await screen.findByRole("dialog");
      expect(await within(sheet).findByText(/Dump blog and tools alone from/)).toBeVisible();
      expect(within(sheet).getByText(/each as a backup of its own, with nothing stopped/)).toBeVisible();
    });

    it("names the backups an undo leaves you to restore, and when", async () => {
      const undoing = webPlanned();
      if (undoing.plan) {
        undoing.reverts = "chg_upgrade";
        undoing.plan.notes = [
          create(PlanNoteSchema, {
            reason: "undo_backup_first",
            names: ["2026-11-06T03:00:00Z", "bkp_1", "bkp_2"],
            resource: { kind: "project", name: "thing" },
          }),
        ];
      }
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: undoing }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      const said = within(sheet).getByText(/from Backups after this/);
      expect(said).toBeVisible();
      expect(said).toHaveTextContent("bkp_1 and bkp_2");
      expect(said).toHaveTextContent("2026");
    });

    // #1206 audit's re-check, N3: a promotion plan read later says the standby's real age,
    // from the instant the note carries, never what it said when the plan was made.
    it("says when a standby last replayed a write from the instant, as the plan is read", async () => {
      const promoting = webPlanned();
      const replayed = new Date(Date.now() - 3 * 3_600_000).toISOString();
      if (promoting.plan) {
        promoting.plan.notes = [
          create(PlanNoteSchema, {
            reason: "postgres_replica_freshness",
            message: "Last WAL position received: 0/1200. Last replayed write: 30 min ago",
            names: [replayed, "0/1200"],
            resource: { kind: "database.replica", name: "orders" },
          }),
        ];
      }
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: promoting }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      expect(await within(sheet).findByText("The standby last replayed a write 3 h ago")).toBeVisible();
      expect(sheet).toHaveTextContent("Last WAL position received: 0/1200.");
      expect(sheet).not.toHaveTextContent("30 min ago");
    });

    it("says when the backup an undo would point at is gone", async () => {
      const undoing = webPlanned();
      if (undoing.plan) {
        undoing.reverts = "chg_upgrade";
        undoing.plan.notes = [
          create(PlanNoteSchema, { reason: "undo_backup_first", resource: { kind: "project", name: "thing" } }),
        ];
      }
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: undoing }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      expect(await within(sheet).findByText("Back up what you can't lose before this.")).toBeVisible();
      openHowItWorks(sheet);
      expect(within(sheet).getByText(/The backup the upgrade took first is gone/)).toBeVisible();
    });

    it("says when the time a backup gets is a guess", async () => {
      const planned = webPlanned();
      if (planned.plan) {
        planned.plan.notes = [
          create(PlanNoteSchema, { reason: "backup_unmeasured", resource: { kind: "volume", name: "data" } }),
        ];
      }
      renderSheet(proposeWeb, {
        changes: { proposeChange: () => ({ change: planned }), watchChange: feed<WatchChangeResponse>().stream },
      });
      const sheet = await screen.findByRole("dialog", { name: /plan/i });
      expect(await within(sheet).findByText("The hour data's backup gets is a guess")).toBeVisible();
    });
  });

  it("puts a failure in plain words, with what the server said only behind Details, and a way back", async () => {
    const user = userEvent.setup();
    const raw =
      "hz-1: can't create service web in env_01M6MCCCXQW6G67PMQDK7PVYAY: can't pull acme/web:1.0: pull access denied";
    const plain =
      "acme/web:1.0 can't be pulled. The name may be wrong, or it may be private, which Dockwell can't pull yet. Check the name, then try again.";
    const failed = moved(aServicePlan(), {
      state: ChangeState.FAILED,
      error: plain,
      rolledBackBy: "chg_back",
      steps: [aStep({ state: StepState.FAILED, message: plain, detail: raw })],
    });
    const closed = vi.fn();
    renderSheet(
      {
        kind: "plan",
        make: () => Promise.resolve({ change: failed }),
        retryLabel: "Edit and try again",
        onClose: closed,
      },
      { changes: { watchChange: feed<WatchChangeResponse>().stream } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Couldn't replace web" });
    const notice = within(sheet).getByRole("alert");
    expect(notice.querySelector(".dw-callout-title")).toHaveTextContent("acme/web:1.0 can't be pulled");
    expect(notice).toHaveTextContent("Check the name, then try again.");
    // Said once, with no IDs on show, and nothing done yet to roll back.
    expect(sheet.textContent?.match(/can't be pulled/g)).toHaveLength(1);
    expect(notice).not.toHaveTextContent("Dockwell rolled back");
    const details = notice.querySelector("details") as HTMLDetailsElement;
    expect(details.open).toBe(false);
    expect(details).toHaveTextContent(raw);
    expect(within(sheet).getByText("What it set out to do")).toBeVisible();
    expect(sheet).not.toHaveTextContent("to replace");
    const back = within(sheet).getByRole("button", { name: /Edit and try again/ });
    expect(back).toHaveClass("dw-btn-primary");
    await expectAccessible(document.body);
    await user.click(back);
    expect(closed).toHaveBeenCalledOnce();
  });

  it("goes through with the keyboard alone: Apply, then whatever comes next, with focus there", async () => {
    const user = userEvent.setup();
    const watch = feed<WatchChangeResponse>();
    const planned = aServicePlan();
    const applies = vi.fn(() => ({ change: moved(planned, { state: ChangeState.APPLYING }) }));
    const closed = vi.fn();
    renderSheet(
      {
        kind: "plan",
        make: () => Promise.resolve({ change: planned }),
        doneLabel: "Open web",
        onClose: closed,
      },
      { changes: { watchChange: watch.stream, applyChange: applies } },
    );
    await screen.findByRole("button", { name: /Apply plan/ });
    // A key held down from the step before never applies a plan unseen.
    fireEvent.keyDown(window, { key: "Enter", ctrlKey: true, repeat: true });
    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(applies).not.toHaveBeenCalled();
    await user.keyboard("{Control>}{Enter}{/Control}");
    await waitFor(() => expect(applies).toHaveBeenCalledOnce());
    const heading = await screen.findByRole("heading", { name: "Applying" });
    // The button it was on has gone, and focus stays in the sheet, so Escape and Tab still work.
    await waitFor(() => expect(heading).toHaveFocus());
    act(() => watch.push(watched(applied(planned))));
    const open = await screen.findByRole("button", { name: /Open web/ });
    await waitFor(() => expect(open).toHaveFocus());
    await user.keyboard("{Control>}{Enter}{/Control}");
    expect(closed).toHaveBeenCalledOnce();
  });

  it("offers an undo in the same sheet, reads like any plan, and Cancel goes back to what it would undo", async () => {
    const user = userEvent.setup();
    const change = applied(aServicePlan());
    const undoing = moved(aServicePlan(), { id: "chg_undo", summary: "Undo: Update web", reverts: "chg_web" });
    const dialogs = () => document.querySelectorAll(".dw-sheet");
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change }) },
      {
        services: { listServices: () => ({ services: [aService([])] }) },
        changes: {
          watchChange: feed<WatchChangeResponse>().stream,
          undoChange: () => ({ change: undoing }),
          discardChange: () => ({}),
          getChange: () => ({ change }),
        },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web is deployed" });
    const shell = dialogs()[0];
    await user.click(within(done).getByRole("button", { name: /Undo until/ }));
    const plan = await screen.findByRole("dialog", { name: "Review plan" });
    expect(plan).toHaveAccessibleDescription("Undo: Update web");
    await within(plan).findByText("to replace");
    expect(within(plan).getByRole("button", { name: /Apply plan/ })).toBeVisible();
    // One shell, one scrim.
    expect(dialogs()).toHaveLength(1);
    expect(dialogs()[0]).toBe(shell);
    expect(document.querySelectorAll(".dw-scrim")).toHaveLength(1);
    await user.click(within(plan).getByRole("button", { name: "Cancel" }));
    expect(await screen.findByRole("dialog", { name: "web is deployed" })).toBeVisible();
    expect(dialogs()[0]).toBe(shell);
  });

  it("has nothing to apply when a plan has nothing to do, and says so", async () => {
    const user = userEvent.setup();
    const nothing = webPlanned();
    if (nothing.plan) {
      nothing.plan.resources = [];
      nothing.plan.servers = [];
      nothing.plan.summary = create(PlanSummarySchema, {});
    }
    const discard = vi.fn(() => ({}));
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: nothing }) },
      { changes: { watchChange: feed<WatchChangeResponse>().stream, discardChange: discard } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Nothing to change" });
    expect(sheet).toHaveTextContent("there is nothing to apply");
    expect(within(sheet).queryByRole("button", { name: /Apply/ })).toBeNull();
    expect(sheet).not.toHaveTextContent("to create");
    expect(sheet).not.toHaveTextContent("Undo");
    await expectAccessible(document.body);
    await user.click(within(sheet).getAllByRole("button", { name: "Close" }).at(-1) as HTMLElement);
    await waitFor(() => expect(discard).toHaveBeenCalledOnce());
  });

  it("can say there is nothing to do without a plan at all, in the words of whoever knows why", async () => {
    renderSheet(
      {
        kind: "nothing",
        summary: "Roll back web to r1",
        detail: "web already runs r1, so there is nothing to roll back.",
      },
      {},
    );
    const sheet = await screen.findByRole("dialog", { name: "Nothing to change" });
    expect(sheet).toHaveAccessibleDescription("Roll back web to r1");
    expect(sheet).toHaveTextContent("web already runs r1, so there is nothing to roll back.");
    expect(within(sheet).queryByRole("button", { name: /Apply/ })).toBeNull();
  });

  it("shows a fleet's steps by server, and how they run, once there is a fleet", async () => {
    const fleet = aServicePlan();
    const first = fleet.plan?.servers[0];
    if (!fleet.plan || !first) throw new Error("no server");
    fleet.plan.servers = [
      first,
      create(ServerPlanSchema, { ...first, serverId: "srv_2", serverName: "hz-2", offline: true }),
    ];
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: fleet }) },
      { changes: { watchChange: feed<WatchChangeResponse>().stream } },
    );
    const sheet = await screen.findByRole("dialog", { name: "Review plan" });
    const steps = await within(sheet).findByRole("region", { name: "Steps by server" });
    expect(steps).toHaveTextContent("hz-1");
    expect(steps).toHaveTextContent("hz-2");
    expect(steps).toHaveTextContent("Replace web app");
    // A server that isn't connected is down, in the word every fleet screen has for it (#1049).
    const hz2 = within(steps).getByText("hz-2").closest(".plan-server-head") as HTMLElement;
    expect(hz2).toHaveTextContent("Down");
    expect(hz2).not.toHaveTextContent("Offline");
    expect(sheet).toHaveTextContent("Steps run one at a time on each server, servers side by side.");
    // Apply says why it can't yet, right beside it.
    expect(within(sheet).getByRole("button", { name: /Apply plan/ })).toBeDisabled();
    expect(sheet.querySelector(".dw-sheet-foot")).toHaveTextContent("hz-2 has to reconnect first");
  });

  it("reads in Chinese all the way to the arrival", async () => {
    await activateLocale("zh-CN");
    renderSheet(
      { kind: "plan", make: () => Promise.resolve({ change: applied(aServicePlan()) }) },
      {
        services: { listServices: () => ({ services: [aService([])] }) },
        changes: { watchChange: feed<WatchChangeResponse>().stream },
      },
    );
    const done = await screen.findByRole("dialog", { name: "web 已部署" });
    expect(done).toHaveTextContent("1 已替换");
    await within(done).findByText(/添加端口/);
    await expectAccessible(document.body);
  });

  it("avoids double periods on firewall_access_order and uses Chinese punctuation for secondary notices (F15, F17)", async () => {
    const show = async (notes: ReturnType<typeof create<typeof PlanNoteSchema>>[]) => {
      const planned = webPlanned();
      if (!planned.plan) throw new Error("webPlanned has no plan");
      planned.plan.notes = notes;
      renderSheet(
        { ...proposeWeb, onKeepProxyPort: vi.fn() },
        { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } },
      );
      return screen.findByRole("dialog", { name: /plan|计划/i });
    };

    const fwNotes = [
      create(PlanNoteSchema, {
        reason: "firewall_proxy_ports_closed",
        resource: { kind: "firewall.rule", scope: "srv_1", name: "deny-outofdate" },
        names: ["8443/tcp"],
      }),
      create(PlanNoteSchema, {
        reason: "firewall_access_order",
        names: ["hz-1"],
      }),
    ];
    let sheet = await show(fwNotes);
    let callout = sheet.querySelector(".plan-risk");
    expect(callout).not.toBeNull();
    expect(callout).toHaveTextContent("The blocked addresses can't reach 8443/tcp.");
    expect(callout).not.toHaveTextContent("Add an allow rule");
    expect(within(sheet).getByRole("button", { name: "Keep 8443/tcp open" })).toBeVisible();
    expect(callout).toHaveTextContent(
      "Firewall edits on hz-1 that widen access run first to keep the server reachable.",
    );
    expect(callout).not.toHaveTextContent("reachable..");
    cleanup();

    await activateLocale("zh-CN");
    try {
      sheet = await show(fwNotes);
      callout = sheet.querySelector(".plan-risk");
      expect(callout).toHaveTextContent("被屏蔽的地址将无法访问 8443/tcp。");
      expect(within(sheet).getByRole("button", { name: "保持 8443/tcp 开放" })).toBeVisible();
      expect(callout).toHaveTextContent("为确保 hz-1 始终可访问，放宽访问限制的防火墙变更会先执行。");
      expect(callout).not.toHaveTextContent("。 .");
      expect(callout).not.toHaveTextContent("。。");
      cleanup();

      const dbNotes = [
        create(PlanNoteSchema, {
          reason: "port_path",
          names: ["shared-db", "5432", "vps-2", "web", "hz-1"],
        }),
        create(PlanNoteSchema, {
          reason: "port_path_wait",
          names: ["web", "hz-1", "database"],
        }),
        create(PlanNoteSchema, {
          reason: "port_path_far",
          names: ["shared-db", "42", "hz-1", "1260"],
        }),
        create(PlanNoteSchema, {
          reason: "clickhouse_link_password",
        }),
      ];
      sheet = await show(dbNotes);
      callout = sheet.querySelector(".plan-risk");
      expect(callout).not.toBeNull();
      // Informational port_path and port_path_wait move out of the warning callout into quiet asides.
      expect(callout).not.toHaveTextContent("5432 端口");
      expect(callout).not.toHaveTextContent("打通其连接 database");
      expect(callout).toHaveTextContent("shared-db 距 hz-1 42 毫秒");
      expect(callout).toHaveTextContent("一个依次发出 30 次查询的页面会多花超过一秒。");
      expect(callout).not.toHaveTextContent("会多花 超过一秒");
      expect(callout).toHaveTextContent(
        "ClickHouse 在服务器内部以明文传输应用密码。WireGuard 会加密服务器之间传输的密码。",
      );
      expect(callout).not.toHaveTextContent("应用密码.");
      const asides = [...sheet.querySelectorAll(".plan-note")].map((el) => el.textContent ?? "").join("\n");
      expect(asides).toContain("向 hz-1 上的 web 开放 vps-2 上 shared-db 的 5432 端口");
      expect(asides).toContain("等私有网络在两端都打通其连接 database 的路径后，web 才在 hz-1 上启动");
    } finally {
      await activateLocale("en");
    }
  });

  it("renders synchronous failover standby maintenance, commit override, and upgrade plan notices in EN and zh-CN (S3, S5, S7, T6)", async () => {
    const show = async (notes: ReturnType<typeof create<typeof PlanNoteSchema>>[]) => {
      const planned = webPlanned();
      if (!planned.plan) throw new Error("webPlanned has no plan");
      planned.plan.notes = notes;
      renderSheet(
        { ...proposeWeb },
        { changes: { proposeChange: () => ({ change: planned }), watchChange: quietWatch } },
      );
      return screen.findByRole("dialog", { name: /plan|计划/i });
    };

    const syncNotes = [
      create(PlanNoteSchema, { reason: "database_failover_sync" }),
      create(PlanNoteSchema, {
        reason: "database_failover_sync_standby_maintenance",
        names: ["db-1", "db-2", "shop-data"],
      }),
      create(PlanNoteSchema, {
        reason: "database_failover_sync_commit_override",
        names: ["db|analytics|off", "role_db|reporting|shop|local", "cluster||remote_write"],
      }),
      create(PlanNoteSchema, {
        reason: "database_failover_sync_needs_upgrade",
        names: ["db-1"],
      }),
    ];

    let sheet = await show(syncNotes);
    let callout = sheet.querySelector(".plan-risk");
    expect(callout).not.toBeNull();
    expect(callout).toHaveTextContent("No committed writes are lost once the standby confirms synchronous replication");
    expect(callout).toHaveTextContent("Writes on db-1 wait until db-2 is back");
    expect(callout).toHaveTextContent("Synchronous failover for shop-data is on.");
    expect(callout).toHaveTextContent("PostgreSQL overrides synchronous_commit");
    expect(callout).toHaveTextContent(
      "Writes for analytics (off), reporting on shop (local), and cluster (remote_write) can be lost on failover.",
    );
    expect(callout).toHaveTextContent("db-1's agent cannot clear PostgreSQL's synchronous setting");
    expect(callout).toHaveTextContent(
      "Upgrade the agent on db-1 so Dockwell clears synchronous_standby_names automatically.",
    );

    cleanup();
    await activateLocale("zh-CN");
    try {
      sheet = await show(syncNotes);
      callout = sheet.querySelector(".plan-risk");
      expect(callout).not.toBeNull();
      expect(callout).toHaveTextContent("备库确认同步复制后，已提交的写入不会丢失。");
      expect(callout).toHaveTextContent("PostgreSQL 覆盖了 synchronous_commit");
      expect(callout).toHaveTextContent("analytics（off）");
      expect(callout).toHaveTextContent("shop 上的 reporting（local）");
      expect(callout).toHaveTextContent("集群（remote_write）");
      expect(callout).not.toHaveTextContent(/reporting on shop|cluster \(/);
      expect(callout).toHaveTextContent("请升级 db-1 上的代理，以便 Dockwell 自动清除 synchronous_standby_names。");
    } finally {
      await activateLocale("en");
    }
  });
});
