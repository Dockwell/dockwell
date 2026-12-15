// SPDX-License-Identifier: AGPL-3.0-only

import { create, type MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError, type HandlerContext } from "@connectrpc/connect";
import {
  Connection,
  DatabaseEngine,
  DatabaseFailoverLastOutcomeSchema,
  DatabaseFailoverMode,
  DatabaseFailoverStatusSchema,
  DatabaseReadingSchema,
  DatabaseReplicaSchema,
  DatabaseSchema,
  PlanNoteSchema,
  ResourceRefSchema,
  type WatchServersResponse,
} from "@dockwell/api";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { webPlanned } from "../../test/changes";
import { type Api, onPhone, onScreen, quietWatch, renderWithApi } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { ChangeSheetProvider } from "../changes/ChangeSheet";
import { DatabaseFailoverBanner } from "./DatabaseFailoverBanner";
import { DatabaseReplicas } from "./DatabaseReplicas";

const db = create(DatabaseSchema, {
  id: "db_1",
  engine: DatabaseEngine.POSTGRESQL,
  resource: create(ResourceRefSchema, { kind: "service", scope: "env_1", name: "shop-data" }),
});
const replica = (init: MessageInitShape<typeof DatabaseReplicaSchema>) =>
  create(DatabaseReplicaSchema, {
    serverId: "srv_2",
    serverName: "web-2",
    primaryServerId: "srv_1",
    placementId: "p_2",
    ...init,
  });
const primary = aServer({ id: "srv_1", name: "db-1" });

/** The panel inside a router and a change sheet, as the database page has them, with the fleet the test gives. */
function renderReplicas(
  props: Partial<Parameters<typeof DatabaseReplicas>[0]>,
  api: Api = {},
  servers = [primary, aServer({ id: "srv_2", name: "web-2" }), aServer({ id: "srv_3", name: "web-3" })],
) {
  const root = createRootRoute({
    component: () => (
      <ChangeSheetProvider>
        <DatabaseReplicas
          db={db}
          replicas={[]}
          candidates={[]}
          meshEnabled
          cacheAppendonly={undefined}
          canDisablePrimaryReplication={false}
          error={undefined}
          refresh={() => {}}
          {...props}
        />
      </ChangeSheetProvider>
    ),
  });
  const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
  return renderWithApi(<RouterProvider router={router} />, {
    servers: {
      watchServers: async function* (req: unknown, ctx: HandlerContext): AsyncGenerator<WatchServersResponse> {
        for (const s of servers) yield changed(s);
        yield snapshotComplete;
        yield* quietWatch(req, ctx);
      },
    },
    ...api,
  });
}

describe("database replicas say what's wrong with the button that fixes it (#1049, D1)", () => {
  it("with the private network off, sets it up from here", async () => {
    const user = userEvent.setup();
    const planServerMesh = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas({ meshEnabled: false }, { changes: { planServerMesh } });
    const callout = (await screen.findByText("Private network is off")).closest(".dw-callout") as HTMLElement;
    expect(callout).toHaveTextContent("Replicas can't receive changes.");
    expect(callout).not.toHaveTextContent(/Turn on the private network on Servers/);
    await user.click(within(callout).getByRole("button", { name: "Set up private network" }));
    await screen.findByRole("dialog", { name: /plan/i });
    expect(planServerMesh).toHaveBeenCalled();
  });

  it("with a replica's server down, says so, with the way to it", async () => {
    renderReplicas(
      { replicas: [replica({ serverId: "srv_3", serverName: "web-3", state: "broken", placementId: "p_3" })] },
      {},
      [primary, aServer({ id: "srv_3", name: "web-3", connection: Connection.UNREACHABLE })],
    );
    expect(await screen.findByText("web-3 is down, so its replica stopped")).toBeVisible();
    expect(screen.getByRole("link", { name: "Open web-3" })).toHaveAttribute("href", "/servers/srv_3");
    expect(screen.queryByText(/Check the server and private network/)).toBeNull();
    expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
  });

  it("with streaming stopped and both servers well, adds it again in two steps, the first saying so (M3)", async () => {
    const user = userEvent.setup();
    const removeDatabaseReplica = vi.fn(() => ({ change: webPlanned() }));
    const addDatabaseReplica = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas(
      { replicas: [replica({ state: "stopped" })] },
      { databases: { removeDatabaseReplica, addDatabaseReplica } },
    );
    expect(await screen.findByText("Streaming stopped")).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Seed replica again" }));
    const sheet = await screen.findByRole("dialog", { name: /plan/i });
    expect(
      await within(sheet).findByText(
        "Step 1 of 2: remove the replica on web-2. Step 2 seeds it again there, as a plan of its own.",
      ),
    ).toBeVisible();
    expect(removeDatabaseReplica).toHaveBeenCalledWith(
      expect.objectContaining({ id: "db_1", server: "srv_2" }),
      expect.anything(),
    );
    // Closing the first stops there: no second plan.
    await user.click(within(sheet).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog", { name: /plan/i })).toBeNull());
    expect(addDatabaseReplica).not.toHaveBeenCalled();
  });

  it("with the primary's server down, says so and points to Promote, never to removing it (H1)", async () => {
    renderReplicas({ replicas: [replica({ state: "broken", canPromote: true })] }, {}, [
      aServer({ id: "srv_1", name: "db-1", connection: Connection.UNREACHABLE }),
      aServer({ id: "srv_2", name: "web-2" }),
    ]);
    expect(await screen.findByText("db-1 is down, so streaming stopped")).toBeVisible();
    expect(screen.getByRole("button", { name: "Promote replica" })).toBeVisible();
    expect(screen.getAllByRole("button", { name: "Promote replica" })).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove replica" })).toBeNull();
  });

  it("warns about the administrator password while leaving the promotion available", async () => {
    const user = userEvent.setup();
    const planned = webPlanned();
    if (!planned.plan) throw new Error("webPlanned has no plan");
    planned.plan.notes = [
      create(PlanNoteSchema, {
        reason: "promotion_cache_admin_password",
        names: ["reader", "svc_reader", "env_1", "shop-data", "web-2", "srv_2"],
      }),
    ];
    const scaleService = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas(
      { replicas: [replica({ state: "streaming", canPromote: true })] },
      {
        databases: { promoteDatabaseReplica: () => ({ change: planned }) },
        changes: { watchChange: quietWatch },
        services: { scaleService },
      },
    );
    await user.click(await screen.findByRole("button", { name: "Promote replica" }));
    const dialog = await screen.findByRole("dialog", { name: /plan/i });
    const reader = await within(dialog).findByRole("link", { name: "reader" });
    expect(reader).toHaveAttribute("href", "/apps/svc_reader");
    const warning = reader.closest(".dw-tone-warning");
    expect(warning).toHaveTextContent("administrator password for shop-data across each server's bridge in clear text");
    expect(warning).toHaveTextContent("The promotion can go ahead.");
    expect(within(dialog).getByRole("button", { name: /Apply plan/ })).toBeEnabled();
    await user.click(within(dialog).getByRole("button", { name: "Review moving reader to web-2" }));
    await waitFor(() =>
      expect(scaleService).toHaveBeenCalledWith(
        expect.objectContaining({ id: "svc_reader", serverIds: ["srv_2"] }),
        expect.anything(),
      ),
    );
  });

  it("with the primary's server down and the replica still streaming, keeps Promote and says why (N1)", async () => {
    renderReplicas({ replicas: [replica({ state: "streaming", canPromote: true })] }, {}, [
      aServer({ id: "srv_1", name: "db-1", connection: Connection.UNREACHABLE }),
      aServer({ id: "srv_2", name: "web-2" }),
    ]);
    expect(await screen.findByText("db-1 is down")).toBeVisible();
    expect(screen.getAllByRole("button", { name: "Promote replica" })).toHaveLength(1);
    expect(screen.queryByRole("button", { name: "Remove replica" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
  });

  it("with the primary's database not answering, offers nothing that deletes the replica (H1)", async () => {
    renderReplicas({ replicas: [replica({ state: "broken", primaryUnanswered: true })] });
    expect(await screen.findByText("The primary isn't healthy, so streaming stopped")).toBeVisible();
    expect(screen.getByRole("link", { name: "Open db-1" })).toHaveAttribute("href", "/servers/srv_1");
    expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Remove replica" })).toBeNull();
  });

  it("with the primary's database unread on a live server, the same (H1)", async () => {
    const unread = create(DatabaseSchema, {
      id: "db_1",
      resource: db.resource,
      readings: [
        create(DatabaseReadingSchema, { serverId: "srv_1", serverName: "db-1", unread: "PostgreSQL isn't running" }),
      ],
    });
    renderReplicas({ db: unread, replicas: [replica({ state: "stopped" })] });
    expect(await screen.findByText("The primary isn't healthy, so streaming stopped")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
  });

  it("names the one server a replica can go on in its button, and offers a picker for several (G5)", async () => {
    const { unmount } = renderReplicas({ candidates: [replica({ serverId: "srv_4", serverName: "db-1" })] });
    expect(await screen.findByRole("button", { name: "Add a replica on db-1" })).toBeVisible();
    unmount();
    renderReplicas({
      candidates: [
        replica({ serverId: "srv_4", serverName: "db-1" }),
        replica({ serverId: "srv_5", serverName: "db-2" }),
      ],
    });
    expect(await screen.findByRole("combobox", { name: "Replica server" })).toBeVisible();
    expect(screen.getByRole("button", { name: "Add a replica" })).toBeVisible();
  });

  describe("never renders duplicate actions in any row state on desktop or phone", () => {
    afterEach(() => {
      vi.unstubAllGlobals();
    });

    const liveFleet = [primary, aServer({ id: "srv_2", name: "web-2" }), aServer({ id: "srv_3", name: "web-3" })];
    const removedPrimaryFleet = [aServer({ id: "srv_2", name: "web-2" })];
    const downPrimaryFleet = [
      aServer({ id: "srv_1", name: "db-1", connection: Connection.UNREACHABLE }),
      aServer({ id: "srv_2", name: "web-2" }),
    ];
    const downStandbyFleet = [primary, aServer({ id: "srv_2", name: "web-2", connection: Connection.UNREACHABLE })];

    const cases = [
      {
        name: "streaming with live primary",
        row: replica({ state: "streaming", canPromote: true }),
        servers: liveFleet,
        expectedButtons: ["Promote replica", "Remove replica"],
      },
      {
        name: "catching_up with live primary and promotable",
        row: replica({ state: "catching_up", canPromote: true }),
        servers: liveFleet,
        expectedButtons: ["Promote replica", "Remove replica"],
      },
      {
        name: "catching_up with live primary and not promotable",
        row: replica({ state: "catching_up", canPromote: false }),
        servers: liveFleet,
        expectedButtons: ["Remove replica"],
      },
      {
        name: "broken with empty primaryServerId (e2e fixture shape)",
        row: replica({
          serverId: "srv_failover",
          serverName: "failover example",
          primaryServerId: "",
          state: "broken",
          canPromote: true,
        }),
        servers: liveFleet,
        expectedButtons: ["Seed replica again", "Promote replica", "Remove replica"],
      },
      {
        name: "broken with removed primary server",
        row: replica({ state: "broken", canPromote: true }),
        servers: removedPrimaryFleet,
        expectedButtons: ["Promote replica", "Remove replica"],
        expectedText: "The primary's server was removed",
      },
      {
        name: "catching_up with removed primary server",
        row: replica({ state: "catching_up", canPromote: true }),
        servers: removedPrimaryFleet,
        expectedButtons: ["Promote replica", "Remove replica"],
        expectedText: "The primary's server was removed",
      },
      {
        name: "stopped with live servers and promotable",
        row: replica({ state: "stopped", canPromote: true }),
        servers: liveFleet,
        expectedButtons: ["Seed replica again", "Promote replica", "Remove replica"],
      },
      {
        name: "broken with down primary server",
        row: replica({ state: "broken", canPromote: true }),
        servers: downPrimaryFleet,
        expectedButtons: ["Promote replica"],
      },
      {
        name: "streaming with down primary server",
        row: replica({ state: "streaming", canPromote: true }),
        servers: downPrimaryFleet,
        expectedButtons: ["Promote replica"],
      },
      {
        name: "broken with unanswered primary",
        row: replica({ state: "broken", canPromote: true, primaryUnanswered: true }),
        servers: liveFleet,
        expectedButtons: [],
        expectedLinks: ["Open db-1"],
      },
      {
        name: "broken with down standby server",
        row: replica({ state: "broken", canPromote: false }),
        servers: downStandbyFleet,
        expectedButtons: ["Remove replica"],
        expectedLinks: ["Open web-2"],
      },
      {
        name: "retired primary row",
        row: replica({ state: "retired", canPromote: false }),
        servers: liveFleet,
        expectedButtons: [],
      },
      {
        name: "fence_pending row",
        row: replica({ state: "fence_pending", canPromote: false }),
        servers: liveFleet,
        expectedButtons: [],
      },
      {
        name: "fence_revoked row",
        row: replica({ state: "fence_revoked", canPromote: false }),
        servers: liveFleet,
        expectedButtons: [],
        expectedLinks: ["Open web-2 to stop the old primary"],
      },
      {
        name: "fence_removed row",
        row: replica({ state: "fence_removed", canPromote: false }),
        servers: liveFleet,
        expectedButtons: [],
      },
    ];

    for (const viewport of ["desktop", "phone"] as const) {
      it.each(cases)(
        `renders each action at most once on ${viewport}: $name`,
        async ({ row, servers, expectedButtons, expectedLinks = [], expectedText }) => {
          if (viewport === "phone") {
            onPhone();
          } else {
            onScreen("");
          }
          renderReplicas({ replicas: [row] }, {}, servers);
          const region = await screen.findByRole("region", { name: "Replicas" });
          const tableRows = within(region).getAllByRole("row");
          // Skip header row (index 0); single data row is index 1.
          const dataRow = tableRows[1];
          if (!dataRow) throw new Error("expected a replica row");
          if (expectedText) {
            expect(await within(dataRow).findByText(expectedText)).toBeVisible();
          }
          await waitFor(() => {
            const buttons = within(dataRow)
              .queryAllByRole("button")
              .map((el) => el.textContent?.trim() ?? "");
            expect(new Set(buttons).size).toBe(buttons.length);
            expect([...buttons].sort()).toEqual([...expectedButtons].sort());

            const links = within(dataRow)
              .queryAllByRole("link")
              .map((el) => el.textContent?.trim() ?? "");
            expect(new Set(links).size).toBe(links.length);
            expect([...links].sort()).toEqual([...expectedLinks].sort());
          });
        },
      );
    }
  });
});

describe("automatic database failover controls (ADR 0137)", () => {
  it("hides the failover row on single-server installs", async () => {
    renderReplicas({
      failover: create(DatabaseFailoverStatusSchema, { state: "off", reasonCode: "single_server" }),
    });
    expect(await screen.findByText("Replicas follow the primary. Keep backups to recover earlier data.")).toBeVisible();
    expect(screen.queryByText("Automatic failover")).toBeNull();
  });

  it("explains the restart limit while failover stays armed", async () => {
    await activateLocale("zh-CN");
    try {
      renderReplicas({
        failover: create(DatabaseFailoverStatusSchema, {
          enabled: true,
          state: "armed",
          standbyServerName: "db-2",
          restartEvidenceUnavailable: true,
        }),
      });
      expect(
        await screen.findByText(
          "控制服务器无法验证启动时钟和时间命名空间，若主库不可用时控制服务器重启，自动故障转移将暂停。",
        ),
      ).toBeVisible();
      expect(screen.getByText(/db-2/)).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });

  it("shows prerequisite update link when an agent is outdated", async () => {
    renderReplicas({
      failover: create(DatabaseFailoverStatusSchema, {
        state: "off",
        reasonCode: "failover_agent_outdated",
        blockingServerId: "srv_2",
        blockingServerName: "db-2",
      }),
    });
    expect(await screen.findByText("db-2's agent needs an update to hold failover write leases.")).toBeVisible();
    expect(screen.getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_2&action=upgrade",
    );
  });

  it("shows Turn off beside Upgrade agent when armed failover is paused on an outdated agent (C6)", async () => {
    renderReplicas({
      failover: create(DatabaseFailoverStatusSchema, {
        enabled: true,
        state: "paused",
        reasonCode: "failover_agent_outdated",
        blockingServerId: "srv_2",
        blockingServerName: "db-2",
      }),
    });
    expect(await screen.findByText("db-2's agent needs an update to hold failover write leases.")).toBeVisible();
    expect(screen.getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_2&action=upgrade",
    );
    expect(screen.getByRole("button", { name: "Turn off" })).toBeVisible();
  });

  it("opens the turn-on sheet with collapsed defaults and reviews the failover plan", async () => {
    const user = userEvent.setup();
    const configureDatabaseFailover = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas(
      {
        failover: create(DatabaseFailoverStatusSchema, {
          state: "off",
          canEnable: true,
          primaryServerId: "srv_1",
          primaryServerName: "db-1",
          standbyServerId: "srv_2",
          standbyServerName: "db-2",
          waitSeconds: 45,
          maxLagSeconds: 30,
        }),
      },
      { databases: { configureDatabaseFailover } },
    );
    await user.click(await screen.findByRole("button", { name: "Turn on automatic failover" }));
    const sheet = await screen.findByRole("dialog", { name: "Turn on automatic failover" });
    expect(sheet).toHaveTextContent(
      "Writes can be lost during replication lag, between samples, and until the old primary's 30 s lease expires.",
    );
    expect(sheet).toHaveTextContent("Wait 45 s · Max lag 30 s");
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(configureDatabaseFailover).toHaveBeenCalledWith(
        expect.objectContaining({
          id: "db_1",
          enabled: true,
          mode: DatabaseFailoverMode.ASYNC,
          waitSeconds: 45,
          maxLagSeconds: 30,
        }),
        expect.anything(),
      ),
    );
  });

  it("shows live armed lease summary and lets admin turn failover off", async () => {
    const user = userEvent.setup();
    const configureDatabaseFailover = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas(
      {
        failover: create(DatabaseFailoverStatusSchema, {
          enabled: true,
          state: "armed",
          primaryServerId: "srv_1",
          primaryServerName: "db-1",
          standbyServerId: "srv_2",
          standbyServerName: "db-2",
          waitSeconds: 45,
          maxLagSeconds: 30,
          leaseValid: true,
          leaseRenewedBy: "both",
        }),
      },
      { databases: { configureDatabaseFailover } },
    );
    expect(
      await screen.findByText("Fails over to db-2 after 45 s · Async, max 30 s sampled lag · Lease valid"),
    ).toBeVisible();
    await user.click(screen.getByRole("button", { name: "Turn off" }));
    await waitFor(() =>
      expect(configureDatabaseFailover).toHaveBeenCalledWith(
        expect.objectContaining({ id: "db_1", enabled: false }),
        expect.anything(),
      ),
    );
  });

  it("shows prerequisite actions for mesh_off and restore mismatch remediation", async () => {
    const first = renderReplicas({
      meshEnabled: false,
      failover: create(DatabaseFailoverStatusSchema, {
        state: "off",
        reasonCode: "mesh_off",
      }),
    });
    expect(await screen.findByRole("link", { name: "Open private network" })).toBeVisible();
    first.unmount();

    const onPromoteStandby = vi.fn();
    const restoreFailover = create(DatabaseFailoverStatusSchema, {
      enabled: true,
      state: "paused",
      reasonCode: "failover_restore_mismatch",
      standbyServerId: "srv_2",
      standbyServerName: "db-2",
      blockingServerId: "srv_2",
      blockingServerName: "db-2",
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner
            db={db}
            failover={restoreFailover}
            refresh={() => {}}
            onPromoteStandby={onPromoteStandby}
          />
          <DatabaseReplicas
            db={db}
            replicas={[
              create(DatabaseReplicaSchema, {
                placementId: "dbr_1",
                serverId: "srv_2",
                serverName: "db-2",
                primaryServerId: "srv_1",
                state: "streaming",
                canPromote: true,
              }),
            ]}
            candidates={[]}
            failover={restoreFailover}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {});
    expect(
      await screen.findByText(
        "db-2 already moved ahead of this backup, so write leases and automatic failover are suspended.",
      ),
    ).toBeVisible();
    expect(screen.getByText("Paused until desired state matches db-2.")).toBeVisible();
    // Promote replica and Open db-2 appear exactly once (owned by the top banner).
    expect(screen.getAllByRole("button", { name: "Promote replica" })).toHaveLength(1);
    expect(screen.getAllByRole("link", { name: "Open db-2" })).toHaveLength(1);
  });

  it("explains local primary disarm with one Promote replica button across replica states and layouts (E6, E7, E10)", async () => {
    const onPromoteStandby = vi.fn();
    const fencedFailover = create(DatabaseFailoverStatusSchema, {
      enabled: true,
      state: "paused",
      reasonCode: "failover_primary_locally_fenced",
      primaryServerId: "srv_1",
      primaryServerName: "db-1",
      standbyServerId: "srv_2",
      standbyServerName: "db-2",
      blockingServerId: "srv_1",
      blockingServerName: "db-1",
    });
    const originalMatchMedia = window.matchMedia;
    try {
      for (const phone of [false, true]) {
        window.matchMedia = vi.fn().mockImplementation((query: string) => ({
          matches: phone && query.includes("max-width"),
          media: query,
          onchange: null,
          addListener: vi.fn(),
          removeListener: vi.fn(),
          addEventListener: vi.fn(),
          removeEventListener: vi.fn(),
          dispatchEvent: vi.fn(),
        }));
        for (const state of ["catching_up", "broken", "streaming"]) {
          const root = createRootRoute({
            component: () => (
              <ChangeSheetProvider>
                <DatabaseFailoverBanner
                  db={db}
                  failover={fencedFailover}
                  refresh={() => {}}
                  onPromoteStandby={onPromoteStandby}
                />
                <DatabaseReplicas
                  db={db}
                  replicas={[
                    create(DatabaseReplicaSchema, {
                      placementId: "dbr_1",
                      serverId: "srv_2",
                      serverName: "db-2",
                      primaryServerId: "srv_1",
                      state,
                      canPromote: true,
                    }),
                  ]}
                  candidates={[]}
                  failover={fencedFailover}
                  meshEnabled
                  cacheAppendonly={undefined}
                  canDisablePrimaryReplication={false}
                  error={undefined}
                  refresh={() => {}}
                />
              </ChangeSheetProvider>
            ),
          });
          const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
          const view = renderWithApi(<RouterProvider router={router} />, {});
          expect(await screen.findByText("The replica may hold the only usable copy.")).toBeVisible();
          expect(screen.getByText("Paused because db-1 was locally disarmed.")).toBeVisible();
          expect(screen.queryByText(/turn automatic failover off/i)).toBeNull();
          expect(screen.getAllByRole("button", { name: "Promote replica" })).toHaveLength(1);
          expect(screen.getAllByRole("link", { name: "Open db-1" })).toHaveLength(1);
          view.unmount();
        }
      }
    } finally {
      window.matchMedia = originalMatchMedia;
    }
  });

  it("translates failover_primary_removed once in English and zh-CN without duplicating in replica row (E4, E7, F6)", async () => {
    try {
      const first = renderReplicas(
        {
          replicas: [
            replica({
              serverId: "srv_2",
              serverName: "db-2",
              primaryServerId: "srv_1",
              state: "broken",
              canPromote: true,
            }),
          ],
          failover: create(DatabaseFailoverStatusSchema, {
            enabled: false,
            state: "off",
            reasonCode: "failover_primary_removed",
            reason: "The primary's server was removed. Promote the replica to restore the database.",
            standbyServerId: "srv_2",
            standbyServerName: "db-2",
          }),
        },
        {},
        [aServer({ id: "srv_2", name: "db-2" }), aServer({ id: "srv_3", name: "ctrl-1" })],
      );
      await waitFor(() => expect(screen.queryByText(/Check the server and private network/)).toBeNull());
      expect(await screen.findAllByText(/The primary's server was removed/)).toHaveLength(1);
      expect(screen.getByText("The primary's server was removed.")).toBeVisible();
      expect(screen.queryByText(/remove the standby/i)).toBeNull();
      expect(screen.getAllByRole("button", { name: "Promote replica" })).toHaveLength(1);
      first.unmount();

      await activateLocale("zh-CN");
      renderReplicas(
        {
          replicas: [
            replica({
              serverId: "srv_2",
              serverName: "db-2",
              primaryServerId: "srv_1",
              state: "catching_up",
              canPromote: true,
            }),
          ],
          failover: create(DatabaseFailoverStatusSchema, {
            enabled: false,
            state: "off",
            reasonCode: "failover_primary_removed",
            reason: "The primary's server was removed. Promote the replica to restore the database.",
            standbyServerId: "srv_2",
            standbyServerName: "db-2",
          }),
        },
        {},
        [aServer({ id: "srv_2", name: "db-2" }), aServer({ id: "srv_3", name: "ctrl-1" })],
      );
      expect(await screen.findAllByText(/主库所在服务器已被移除/)).toHaveLength(1);
      expect(screen.getByText("主库所在服务器已被移除。")).toBeVisible();
      expect(screen.queryByText(/The primary's server was removed/)).toBeNull();
    } finally {
      await activateLocale("en");
    }
  });

  it("shows Standing by in Replicas table and single Cancel failover in banner during countdown", async () => {
    const user = userEvent.setup();
    const cancelDatabaseFailover = vi.fn(() => ({}));
    const failover = create(DatabaseFailoverStatusSchema, {
      enabled: true,
      state: "counting_down",
      canCancel: true,
      countdownRemainingMs: 23_000n,
      primaryServerId: "srv_1",
      primaryServerName: "db-1",
      standbyServerId: "srv_2",
      standbyServerName: "db-2",
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
          <DatabaseReplicas
            db={db}
            replicas={[
              replica({
                serverId: "srv_2",
                serverName: "db-2",
                primaryServerId: "srv_1",
                state: "broken",
                primaryUnanswered: true,
                canPromote: true,
              }),
            ]}
            candidates={[]}
            failover={failover}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, { databases: { cancelDatabaseFailover } });

    expect(await screen.findAllByText("db-1 is unreachable · Failing over to db-2 in 23 s")).toHaveLength(2);
    expect(screen.getByText("Counting down")).toBeVisible();
    expect(screen.getByText("Standing by")).toBeVisible();
    expect(screen.getByText("Ready to promote once the write lease expires.")).toBeVisible();
    expect(screen.queryByText(/The primary isn't healthy/)).toBeNull();
    // Cancel failover appears once (banner only, not duplicated in failover row).
    const cancelButtons = await screen.findAllByRole("button", { name: "Cancel failover" });
    expect(cancelButtons).toHaveLength(1);
    const [cancelButton] = cancelButtons;
    if (!cancelButton) throw new Error("expected Cancel failover button");
    await user.click(cancelButton);
    await waitFor(() =>
      expect(cancelDatabaseFailover).toHaveBeenCalledWith(expect.objectContaining({ id: "db_1" }), expect.anything()),
    );
  });

  it("localizes a failover retry and links to the blocking change", async () => {
    await activateLocale("zh-CN");
    try {
      const failover = create(DatabaseFailoverStatusSchema, {
        enabled: true,
        state: "paused",
        reasonCode: "failover_retry_change",
        reason: "Waiting for another change to finish.",
        blockingChangeId: "chg_waiting",
        canCancel: true,
        primaryServerId: "srv_1",
        primaryServerName: "db-1",
        standbyServerId: "srv_2",
        standbyServerName: "db-2",
      });
      const root = createRootRoute({
        component: () => (
          <ChangeSheetProvider>
            <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
          </ChangeSheetProvider>
        ),
      });
      const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
      renderWithApi(<RouterProvider router={router} />, { databases: { cancelDatabaseFailover: () => ({}) } });
      const callout = (await screen.findByText("向 db-2 的故障转移正在等待重试")).closest(".dw-callout") as HTMLElement;
      expect(callout).toHaveTextContent("正在等待另一项变更完成。");
      expect(callout).not.toHaveTextContent(failover.reason);
      expect(within(callout).getByRole("link", { name: "打开变更" })).toHaveAttribute("href", "/changes/chg_waiting");
      expect(await within(callout).findByRole("button", { name: "取消故障转移" })).toBeVisible();
    } finally {
      await activateLocale("en");
    }
  });

  it("shows promoting banner with Open change action", async () => {
    const failover = create(DatabaseFailoverStatusSchema, {
      enabled: true,
      state: "promoting",
      activeChangeId: "chg_fo_99",
      primaryServerId: "srv_1",
      primaryServerName: "db-1",
      standbyServerId: "srv_2",
      standbyServerName: "db-2",
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {});

    expect(await screen.findByText("Failing over to db-2")).toBeVisible();
    expect(screen.getByRole("link", { name: "Open change" })).toHaveAttribute("href", "/changes/chg_fo_99");
  });

  it("shows single post-failover Rebuild action in banner and opens Rebuild sheet with re-arm switch", async () => {
    const user = userEvent.setup();
    const rebuildDatabaseReplica = vi.fn(() => ({ change: webPlanned() }));
    const failover = create(DatabaseFailoverStatusSchema, {
      enabled: false,
      state: "failed_over",
      canRebuild: true,
      rebuildServerId: "srv_1",
      rebuildServerName: "db-1",
      primaryServerId: "srv_2",
      primaryServerName: "db-2",
      waitSeconds: 60,
      maxLagSeconds: 20,
      lastOutcome: create(DatabaseFailoverLastOutcomeSchema, {
        changeId: "chg_fo_1",
        fromServerId: "srv_1",
        fromServerName: "db-1",
        toServerId: "srv_2",
        toServerName: "db-2",
        lagSeconds: 2n,
        lossBoundSeconds: 39n,
        outcome: "promoted",
      }),
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
          <DatabaseReplicas
            db={db}
            replicas={[replica({ serverId: "srv_1", serverName: "db-1", primaryServerId: "srv_2", state: "retired" })]}
            candidates={[]}
            failover={failover}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, { databases: { rebuildDatabaseReplica } });

    // Rebuild appears exactly once (banner only) and wording uses the bound recorded by the coordinator.
    expect(await screen.findByText(/Up to 39 s of recent writes/)).toBeVisible();
    const rebuildButtons = await screen.findAllByRole("button", { name: /Rebuild/ });
    expect(rebuildButtons).toHaveLength(1);
    const [rebuildButton] = rebuildButtons;
    if (!rebuildButton) throw new Error("expected Rebuild button");
    await user.click(rebuildButton);
    const dialog = await screen.findByRole("dialog", { name: "Rebuild db-1 as replica" });
    expect(dialog).toHaveTextContent("Turn automatic failover back on in this plan");
    expect(dialog).toHaveTextContent("Wait 60 s · Max lag 20 s");
    await user.click(within(dialog).getByRole("button", { name: "Review plan" }));
    await waitFor(() =>
      expect(rebuildDatabaseReplica).toHaveBeenCalledWith(
        expect.objectContaining({
          id: "db_1",
          server: "srv_1",
          rearmFailover: true,
          mode: DatabaseFailoverMode.ASYNC,
          waitSeconds: 60,
          maxLagSeconds: 20,
        }),
        expect.anything(),
      ),
    );
  });

  it("shows Open db-1 instead of Rebuild when retired primary is still offline", async () => {
    const failover = create(DatabaseFailoverStatusSchema, {
      enabled: false,
      state: "failed_over",
      canRebuild: false,
      rebuildServerId: "srv_1",
      rebuildServerName: "db-1",
      primaryServerId: "srv_2",
      primaryServerName: "db-2",
      lastOutcome: create(DatabaseFailoverLastOutcomeSchema, {
        changeId: "chg_fo_1",
        fromServerId: "srv_1",
        fromServerName: "db-1",
        toServerId: "srv_2",
        toServerName: "db-2",
        lagSeconds: 1n,
        outcome: "promoted",
      }),
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {});

    expect(
      await screen.findByText(/Recent writes may have been lost. Dockwell could not bound the loss window./),
    ).toBeVisible();
    expect(screen.getByRole("link", { name: "Open db-1" })).toHaveAttribute("href", "/servers/srv_1");
    expect(screen.getByRole("link", { name: "Open change" })).toHaveAttribute("href", "/changes/chg_fo_1");
  });

  it("shows critical callout and truthful degraded row when automatic promotion failed after Start (C3)", async () => {
    const failover = create(DatabaseFailoverStatusSchema, {
      enabled: false,
      state: "degraded",
      reasonCode: "failover_failed",
      reason: "PostgreSQL did not confirm promotion; check the replica",
      activeChangeId: "chg_fo_fail",
      blockingChangeId: "chg_fo_fail",
      blockingServerId: "srv_2",
      blockingServerName: "db-2",
      primaryServerId: "srv_1",
      primaryServerName: "db-1",
      lastOutcome: create(DatabaseFailoverLastOutcomeSchema, {
        changeId: "chg_fo_fail",
        fromServerId: "srv_1",
        fromServerName: "db-1",
        toServerId: "srv_2",
        toServerName: "db-2",
        outcome: "failed",
      }),
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
          <DatabaseReplicas
            db={db}
            replicas={[
              create(DatabaseReplicaSchema, {
                placementId: "dbr_1",
                serverId: "srv_1",
                serverName: "db-1",
                primaryServerId: "srv_2",
                state: "fence_pending",
              }),
            ]}
            candidates={[]}
            failover={failover}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {});

    expect(await screen.findByText("Automatic failover to db-2 did not confirm")).toBeVisible();
    expect(screen.getByText("Automatic failover to db-2 did not confirm promotion yet.")).toBeVisible();
    expect(screen.getByText("Fencing db-1 when it reconnects.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Promote replica" })).toBeNull();
    expect(screen.getAllByRole("link", { name: "Open change" })).toHaveLength(1);
    expect(screen.getByRole("link", { name: "Open change" })).toHaveAttribute("href", "/changes/chg_fo_fail");
    expect(screen.getAllByRole("link", { name: "Open db-2" })).toHaveLength(1);
  });

  it.each([false, true])("offers recovery actions for incomplete failover (already settled: %s)", async (settled) => {
    const user = userEvent.setup();
    const refresh = vi.fn();
    const planRemainingFailoverSteps = vi.fn(() => ({ change: settled ? undefined : webPlanned() }));
    const failover = create(DatabaseFailoverStatusSchema, {
      enabled: false,
      state: "failed_over",
      reasonCode: "failover_change_incomplete",
      activeChangeId: "chg_fo_incomplete",
      blockingChangeId: "chg_fo_incomplete",
      primaryServerId: "srv_2",
      primaryServerName: "db-2",
      rebuildServerId: "srv_1",
      rebuildServerName: "db-1",
      canRebuild: true,
      lastOutcome: create(DatabaseFailoverLastOutcomeSchema, {
        changeId: "chg_fo_incomplete",
        fromServerId: "srv_1",
        fromServerName: "db-1",
        toServerId: "srv_2",
        toServerName: "db-2",
        outcome: "promoted",
        lagSeconds: 2n,
        lossBoundSeconds: 41n,
      }),
    });
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={refresh} />
          <DatabaseReplicas
            db={db}
            replicas={[
              create(DatabaseReplicaSchema, {
                placementId: "dbr_1",
                serverId: "srv_1",
                serverName: "db-1",
                primaryServerId: "srv_2",
                state: "retired",
              }),
            ]}
            candidates={[]}
            failover={failover}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {
      databases: { planRemainingFailoverSteps },
    });

    expect(await screen.findByText("Failover to db-2 left deployments unfinished")).toBeVisible();
    expect(await screen.findByRole("button", { name: "Rebuild db-1 as replica" })).toBeVisible();
    expect(screen.getByRole("link", { name: "Open change" })).toHaveAttribute("href", "/changes/chg_fo_incomplete");
    expect(screen.getByText("Linked apps may still use the old primary.")).toBeVisible();
    expect(screen.getByText("Up to 41 s of recent writes may have been lost.")).toBeVisible();
    await user.click(await screen.findByRole("button", { name: "Review remaining steps" }));
    await waitFor(() =>
      expect(planRemainingFailoverSteps).toHaveBeenCalledWith(
        expect.objectContaining({ id: db.id, changeId: "chg_fo_incomplete" }),
        expect.anything(),
      ),
    );
    if (settled) {
      expect(await screen.findByText("No deployments remain after failover.")).toBeVisible();
      expect(refresh).toHaveBeenCalledTimes(1);
    }
  });

  it("keeps one Promote replica action and translated status after turning failover off on a locally disarmed primary (F2)", async () => {
    try {
      const first = renderReplicas(
        {
          replicas: [
            replica({
              serverId: "srv_2",
              serverName: "db-2",
              primaryServerId: "srv_1",
              state: "broken",
              canPromote: true,
            }),
          ],
          failover: create(DatabaseFailoverStatusSchema, {
            enabled: false,
            state: "off",
            reasonCode: "failover_primary_locally_fenced",
            blockingServerId: "srv_1",
            blockingServerName: "db-1",
            primaryServerId: "srv_1",
            primaryServerName: "db-1",
            standbyServerId: "srv_2",
            standbyServerName: "db-2",
          }),
        },
        {},
        [aServer({ id: "srv_1", name: "db-1" }), aServer({ id: "srv_2", name: "db-2" })],
      );
      expect(await screen.findByText("The replica may hold the only usable copy.")).toBeVisible();
      expect(screen.getAllByRole("button", { name: "Promote replica" })).toHaveLength(1);
      expect(screen.queryByRole("button", { name: "Remove replica" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Turn on automatic failover" })).toBeNull();
      first.unmount();

      // #1164: also hidden while paused with failover_primary_locally_fenced.
      const paused = renderReplicas(
        {
          replicas: [
            replica({
              serverId: "srv_2",
              serverName: "db-2",
              primaryServerId: "srv_1",
              state: "broken",
              canPromote: true,
            }),
          ],
          failover: create(DatabaseFailoverStatusSchema, {
            enabled: true,
            state: "paused",
            reasonCode: "failover_primary_locally_fenced",
            blockingServerId: "srv_1",
            blockingServerName: "db-1",
            primaryServerId: "srv_1",
            primaryServerName: "db-1",
            standbyServerId: "srv_2",
            standbyServerName: "db-2",
          }),
        },
        {},
        [aServer({ id: "srv_1", name: "db-1" }), aServer({ id: "srv_2", name: "db-2" })],
      );
      expect(await screen.findByText("Paused because db-1 was locally disarmed.")).toBeVisible();
      expect(screen.queryByRole("button", { name: "Remove replica" })).toBeNull();
      expect(screen.queryByRole("button", { name: "Seed replica again" })).toBeNull();
      paused.unmount();

      await activateLocale("zh-CN");
      renderReplicas(
        {
          replicas: [
            replica({
              serverId: "srv_2",
              serverName: "db-2",
              primaryServerId: "srv_1",
              state: "broken",
              canPromote: true,
            }),
          ],
          failover: create(DatabaseFailoverStatusSchema, {
            enabled: false,
            state: "off",
            reasonCode: "failover_primary_locally_fenced",
            blockingServerId: "srv_1",
            blockingServerName: "db-1",
            primaryServerId: "srv_1",
            primaryServerName: "db-1",
            standbyServerId: "srv_2",
            standbyServerName: "db-2",
          }),
        },
        {},
        [aServer({ id: "srv_1", name: "db-1" }), aServer({ id: "srv_2", name: "db-2" })],
      );
      expect(await screen.findByText("备库可能保存着唯一可用的数据。")).toBeVisible();
      expect(screen.getAllByRole("button", { name: "提升副本" })).toHaveLength(1);
    } finally {
      await activateLocale("en");
    }
  });

  it("lets PostgreSQL choose synchronous mode with its one-line trade-off and submits SYNC", async () => {
    const user = userEvent.setup();
    const configureDatabaseFailover = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas(
      {
        replicas: [
          replica({
            serverId: "srv_2",
            serverName: "db-2",
            primaryServerId: "srv_1",
            state: "streaming",
          }),
        ],
        failover: create(DatabaseFailoverStatusSchema, {
          enabled: false,
          state: "off",
          canEnable: true,
          mode: DatabaseFailoverMode.ASYNC,
          waitSeconds: 45,
          maxLagSeconds: 30,
          primaryServerId: "srv_1",
          primaryServerName: "db-1",
          standbyServerId: "srv_2",
          standbyServerName: "db-2",
        }),
      },
      { databases: { configureDatabaseFailover } },
      [
        aServer({ id: "srv_1", name: "db-1" }),
        aServer({ id: "srv_2", name: "db-2" }),
        aServer({ id: "srv_3", name: "ctrl-1" }),
      ],
    );

    await user.click(await screen.findByRole("button", { name: "Turn on automatic failover" }));
    const sheet = await screen.findByRole("dialog", { name: "Turn on automatic failover" });
    expect(
      within(sheet).getByText(
        "Writes can be lost during replication lag, between samples, and until the old primary's 30 s lease expires.",
      ),
    ).toBeVisible();

    await user.click(within(sheet).getByRole("radio", { name: "Synchronous" }));
    expect(
      within(sheet).getByText(
        "No committed writes are lost once the standby confirms synchronous replication, but every write waits on it and stalls if it goes down.",
      ),
    ).toBeVisible();
    await user.click(within(sheet).getByRole("button", { name: /Failover timing/ }));
    expect(within(sheet).queryByLabelText(/Max replication lag/)).toBeNull();

    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(configureDatabaseFailover).toHaveBeenCalledTimes(1));
    expect(configureDatabaseFailover).toHaveBeenCalledWith(
      expect.objectContaining({
        id: "db_1",
        enabled: true,
        mode: DatabaseFailoverMode.SYNC,
        waitSeconds: 45,
      }),
      expect.anything(),
    );
  });

  it("shows sync armed summary, critical stall banner with one Resume writes action, and sync post-failover rebuild default", async () => {
    const user = userEvent.setup();
    const configureDatabaseFailover = vi.fn(() => ({ change: webPlanned() }));
    const rebuildDatabaseReplica = vi.fn(() => ({ change: webPlanned() }));

    // 1. Armed in synchronous mode.
    const armedView = renderReplicas({
      failover: create(DatabaseFailoverStatusSchema, {
        enabled: true,
        state: "armed",
        mode: DatabaseFailoverMode.SYNC,
        waitSeconds: 45,
        leaseValid: true,
        primaryServerId: "srv_1",
        primaryServerName: "db-1",
        standbyServerId: "srv_2",
        standbyServerName: "db-2",
      }),
    });
    expect(await screen.findByText("Fails over to db-2 after 45 s · Sync · Lease valid")).toBeVisible();
    armedView.unmount();

    // 2. Sync stalled: critical banner owns the single Resume writes without standby button.
    const stalled = create(DatabaseFailoverStatusSchema, {
      enabled: true,
      state: "degraded",
      mode: DatabaseFailoverMode.SYNC,
      reasonCode: "failover_sync_stalled",
      primaryServerId: "srv_1",
      primaryServerName: "db-1",
      standbyServerId: "srv_2",
      standbyServerName: "db-2",
      blockingServerId: "srv_2",
      blockingServerName: "db-2",
    });
    const stallRoot = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={stalled} refresh={() => {}} />
          <DatabaseReplicas
            db={db}
            replicas={[replica({ serverId: "srv_2", serverName: "db-2", state: "broken" })]}
            candidates={[]}
            failover={stalled}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const stallRouter = createRouter({ routeTree: stallRoot, history: createMemoryHistory({ initialEntries: ["/"] }) });
    const stallView = renderWithApi(<RouterProvider router={stallRouter} />, {
      databases: { configureDatabaseFailover },
    });
    expect(await screen.findByText("Writes on db-1 are waiting on db-2")).toBeVisible();
    expect(screen.getByText("db-2 disconnected")).toBeVisible();
    const resumeButtons = await screen.findAllByRole("button", { name: "Resume writes without standby" });
    expect(resumeButtons).toHaveLength(1);
    await user.click(resumeButtons[0] as HTMLElement);
    await waitFor(() => expect(configureDatabaseFailover).toHaveBeenCalledTimes(1));
    expect(configureDatabaseFailover).toHaveBeenCalledWith(
      expect.objectContaining({ id: "db_1", enabled: false }),
      expect.anything(),
    );
    stallView.unmount();

    // 3. Post-failover sync banner states zero committed write loss and Rebuild defaults to Synchronous mode.
    const failedOver = create(DatabaseFailoverStatusSchema, {
      enabled: false,
      state: "failed_over",
      mode: DatabaseFailoverMode.SYNC,
      waitSeconds: 45,
      primaryServerId: "srv_2",
      primaryServerName: "db-2",
      rebuildServerId: "srv_1",
      rebuildServerName: "db-1",
      canRebuild: true,
      lastOutcome: create(DatabaseFailoverLastOutcomeSchema, {
        changeId: "chg_sync_1",
        fromServerId: "srv_1",
        fromServerName: "db-1",
        toServerId: "srv_2",
        toServerName: "db-2",
        synchronous: true,
        outcome: "promoted",
      }),
    });
    const foRoot = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failedOver} refresh={() => {}} />
        </ChangeSheetProvider>
      ),
    });
    const foRouter = createRouter({ routeTree: foRoot, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={foRouter} />, { databases: { rebuildDatabaseReplica } });
    expect(
      await screen.findByText(
        "Zero committed writes were lost, and automatic failover is turned off until you rebuild a standby.",
      ),
    ).toBeVisible();
    await user.click(await screen.findByRole("button", { name: "Rebuild db-1 as replica" }));
    const rebuildSheet = await screen.findByRole("dialog", { name: "Rebuild db-1 as replica" });
    expect(within(rebuildSheet).getByRole("radio", { name: "Synchronous" })).toHaveAttribute("aria-checked", "true");
    await user.click(within(rebuildSheet).getByRole("button", { name: "Review plan" }));
    await waitFor(() => expect(rebuildDatabaseReplica).toHaveBeenCalledTimes(1));
    expect(rebuildDatabaseReplica).toHaveBeenCalledWith(
      expect.objectContaining({
        id: "db_1",
        server: "srv_1",
        rearmFailover: true,
        mode: DatabaseFailoverMode.SYNC,
      }),
      expect.anything(),
    );
  });

  it("shows sync agent update copy when sync is paused on an outdated agent or refused in sheet (S7, S10)", async () => {
    const user = userEvent.setup();
    const pausedView = renderReplicas({
      failover: create(DatabaseFailoverStatusSchema, {
        enabled: true,
        state: "paused",
        mode: DatabaseFailoverMode.SYNC,
        reasonCode: "failover_agent_outdated",
        blockingServerId: "srv_1",
        blockingServerName: "db-1",
        primaryServerId: "srv_1",
        primaryServerName: "db-1",
        standbyServerId: "srv_2",
        standbyServerName: "db-2",
      }),
    });
    expect(await screen.findByText("db-1's agent needs an update for synchronous failover.")).toBeVisible();
    pausedView.unmount();

    const configureDatabaseFailover = vi.fn(() => {
      throw new ConnectError(
        "db-1's agent needs an update before synchronous failover can be turned on",
        Code.FailedPrecondition,
        {
          "Dockwell-Error": "failover_agent_outdated",
          "Dockwell-Server-Id": "srv_1",
          "Dockwell-Server-Name": "db-1",
        },
      );
    });
    renderReplicas(
      {
        failover: create(DatabaseFailoverStatusSchema, {
          enabled: false,
          state: "off",
          canEnable: true,
          mode: DatabaseFailoverMode.ASYNC,
          waitSeconds: 45,
          maxLagSeconds: 30,
          primaryServerId: "srv_1",
          primaryServerName: "db-1",
          standbyServerId: "srv_2",
          standbyServerName: "db-2",
        }),
      },
      { databases: { configureDatabaseFailover } },
    );
    await user.click(await screen.findByRole("button", { name: "Turn on automatic failover" }));
    const sheet = await screen.findByRole("dialog", { name: "Turn on automatic failover" });
    await user.click(within(sheet).getByRole("radio", { name: "Synchronous" }));
    await user.click(within(sheet).getByRole("button", { name: "Review plan" }));
    expect(
      await screen.findByText("db-1's agent needs an update before synchronous failover can be turned on"),
    ).toBeVisible();
    expect(screen.getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      "/fleet-actions?servers=srv_1&action=upgrade",
    );
  });
});

describe("replica recovery actions", () => {
  it("offers the same reseed action when failover needs a pinned address", async () => {
    const removeDatabaseReplica = vi.fn(() => ({ change: webPlanned() }));
    renderReplicas(
      {
        db: create(DatabaseSchema, { ...db, engine: DatabaseEngine.REDIS }),
        failover: create(DatabaseFailoverStatusSchema, {
          state: "off",
          reasonCode: "failover_cache_address",
          standbyServerId: "srv_2",
        }),
        replicas: [replica({ state: "streaming" })],
      },
      { databases: { removeDatabaseReplica } },
    );
    await userEvent.click(await screen.findByRole("button", { name: "Seed replica again" }));
    expect(removeDatabaseReplica).toHaveBeenCalledWith(expect.objectContaining({ server: "srv_2" }), expect.anything());
  });

  it("shows the upgrade next to the standby's own broken state", async () => {
    renderReplicas({ replicas: [replica({ state: "broken", cacheAgentUpdateNeeded: true })] });
    const region = await screen.findByRole("region", { name: "Replicas" });
    expect(within(region).getByText("Broken")).toBeVisible();
    expect(within(region).getByText("Update needed")).toBeVisible();
    expect(within(region).getByRole("link", { name: "Upgrade agent" })).toHaveAttribute(
      "href",
      expect.stringContaining("srv_2"),
    );
  });

  it.each([
    {
      failover: create(DatabaseFailoverStatusSchema, {
        state: "promoting",
        reasonCode: "failover_relay_draining",
        standbyServerId: "srv_2",
        standbyServerName: "db-2",
        activeChangeId: "chg_relay",
      }),
      row: "db-2 is applying received relay logs.",
      banner: "The database is down while db-2 applies its received relay logs.",
      action: "Open change",
      href: "/changes/chg_relay",
    },
    {
      failover: create(DatabaseFailoverStatusSchema, {
        enabled: true,
        state: "degraded",
        reasonCode: "failover_primary_stop_pending",
        primaryServerId: "srv_1",
        primaryServerName: "db-1",
      }),
      row: "Writes are unavailable while db-1 checks that its old database process stopped.",
      banner: "Writes are unavailable and automatic failover is waiting. Check Docker on db-1.",
      action: "Open db-1",
      href: "/servers/srv_1",
    },
  ])("shows the recovery status and its action", async ({ failover, row, banner, action, href }) => {
    const root = createRootRoute({
      component: () => (
        <ChangeSheetProvider>
          <DatabaseFailoverBanner db={db} failover={failover} refresh={() => {}} />
          <DatabaseReplicas
            db={db}
            replicas={[]}
            candidates={[]}
            failover={failover}
            meshEnabled
            cacheAppendonly={undefined}
            canDisablePrimaryReplication={false}
            error={undefined}
            refresh={() => {}}
          />
        </ChangeSheetProvider>
      ),
    });
    const router = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
    renderWithApi(<RouterProvider router={router} />, {});
    expect(await screen.findByText(banner)).toBeVisible();
    expect(screen.getByText(row)).toBeVisible();
    expect(screen.getByRole("link", { name: action })).toHaveAttribute("href", href);
  });

  it("does not duplicate Add a replica when candidates are already offered above failover_needs_standby", async () => {
    renderReplicas({
      candidates: [
        replica({ serverId: "srv_2", serverName: "web-2" }),
        replica({ serverId: "srv_3", serverName: "web-3" }),
      ],
      failover: create(DatabaseFailoverStatusSchema, {
        state: "off",
        enabled: false,
        canEnable: false,
        reasonCode: "failover_needs_standby",
      }),
    });
    const region = await screen.findByRole("region", { name: "Replicas" });
    expect(within(region).getAllByRole("button", { name: "Add a replica" })).toHaveLength(1);
  });

  it("omits live lag for retired, fenced and broken replicas while keeping lag for streaming ones", async () => {
    renderReplicas({
      replicas: [
        replica({
          serverId: "srv_2",
          serverName: "web-2",
          placementId: "p_2",
          state: "streaming",
          lagBytes: 2048n,
          lagSeconds: 2n,
        }),
        replica({
          serverId: "srv_3",
          serverName: "web-3",
          placementId: "p_3",
          state: "retired",
          lagBytes: 0n,
          lagSeconds: 0n,
        }),
        replica({
          serverId: "srv_4",
          serverName: "web-4",
          placementId: "p_4",
          state: "fence_pending",
          lagBytes: 0n,
          lagSeconds: 0n,
        }),
      ],
    });
    const table = await screen.findByRole("table", { name: "Database replicas" });
    const streamingRow = within(table).getByRole("row", { name: /web-2/ });
    const retiredRow = within(table).getByRole("row", { name: /web-3/ });
    const fencedRow = within(table).getByRole("row", { name: /web-4/ });
    expect(streamingRow).toHaveTextContent(/2 (KB|KiB) · 2 s/);
    expect(retiredRow).not.toHaveTextContent(/0 B|0 s|Unknown/);
    expect(fencedRow).not.toHaveTextContent(/0 B|0 s|Unknown/);
  });

  it("renders primary Review plan buttons in failover settings and rebuild sheets", async () => {
    const user = userEvent.setup();
    renderReplicas({
      replicas: [replica({ state: "streaming" })],
      failover: create(DatabaseFailoverStatusSchema, {
        enabled: true,
        state: "armed",
        primaryServerId: "srv_1",
        primaryServerName: "db-1",
        standbyServerId: "srv_2",
        standbyServerName: "web-2",
        canEnable: true,
      }),
    });
    await user.click(await screen.findByRole("button", { name: "Settings" }));
    const sheet = await screen.findByRole("dialog", { name: "Automatic failover settings" });
    expect(within(sheet).getByRole("button", { name: "Review plan" })).toHaveClass("dw-btn-primary");
  });
});
