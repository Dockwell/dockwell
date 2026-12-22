// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import { BinaryReader } from "@bufbuild/protobuf/wire";
import type { Page } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
import { atWidth, pastTheEdge } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

/** Decodes ConfigureDatabaseFailoverRequest fields we verify on the wire. */
function decodeConfigureFailover(body: Buffer) {
  const reader = new BinaryReader(body);
  let enabled = false;
  let mode = 0;
  let lagSeconds = 0;
  let lagBytes = 0n;
  while (reader.pos < reader.len) {
    const [field, wireType] = reader.tag();
    if (field === 4) {
      enabled = reader.bool();
    } else if (field === 5) {
      mode = reader.int32();
    } else if (field === 7) {
      lagSeconds = reader.uint32();
    } else if (field === 8) {
      lagBytes = BigInt(reader.int64());
    } else {
      reader.skip(wireType);
    }
  }
  return { enabled, mode, lagSeconds, lagBytes };
}

const engines = [
  { entry: "postgres", name: "PostgreSQL", engine: "POSTGRESQL", port: 5432 },
  { entry: "mysql", name: "MySQL", engine: "MYSQL", port: 3306 },
  { entry: "redis", name: "Redis", engine: "REDIS", port: 6379 },
] as const;

const phoneSize = { width: 390, height: 844 };
// Server and project names can each have 63 characters. Wide letters without
// breaks exercise name labels as well as prose that mentions those names.
const longPrimary = `primary-${"w".repeat(55)}`;
const longStandby = `standby-${"w".repeat(55)}`;

interface PhoneStatus {
  state: string;
  fields: Buffer[];
  replicaState?: string;
  retiredVolume?: string;
  updateNeeded?: boolean;
  label: string;
  detail: RegExp;
  banner?: RegExp;
  action?: string;
}

async function assertPhoneFit(page: Page, state: string) {
  await page.evaluate(() => document.fonts.ready.then(() => undefined));
  const { wider, what } = await pastTheEdge(page);
  if (wider > 0) throw new Error(`db-failover: ${state} overflows a 390 px phone by ${wider} px: ${what}`);
  const table = await page.locator(".database-replicas-table").evaluate((el) => el.scrollWidth - el.clientWidth);
  if (table > 1) throw new Error(`db-failover: ${state} replica row overflows its table by ${table} px`);
}

async function holdDesktopLayoutOnResize(page: Page) {
  // CSS takes the new width before React handles the media query's change.
  // Hold the previous render so the check always measures that frame.
  await page.addInitScript(() => {
    const match = window.matchMedia.bind(window);
    const matches = Object.getOwnPropertyDescriptor(MediaQueryList.prototype, "matches")?.get;
    window.matchMedia = (query) => {
      const media = match(query);
      if (matches && query === "(max-width: 639.98px)") {
        Object.defineProperty(media, "matches", {
          get: () => !document.documentElement?.hasAttribute("data-hold-desktop-layout") && matches.call(media),
        });
      }
      return media;
    };
  });
}

async function runFailoverCase({ bin, context, data, env, origin, step }: FlowRun, test: (typeof engines)[number]) {
  const sync = test.engine === "POSTGRESQL";
  const cache = test.engine === "REDIS";
  const projectPrefix = `failover-${test.entry}-`;
  const fixtureProject = projectPrefix + "w".repeat(63 - projectPrefix.length);
  const shell = {
    ...process.env,
    ...env,
    DOCKWELL_URL: "",
    DOCKWELL_TOKEN: "",
    XDG_CONFIG_HOME: join(data, "cli-config"),
  };
  const cli = (...args: string[]) => execFileSync(bin, [...args, "--data-dir", data], { encoding: "utf8", env: shell });
  cli("login", "--local");
  const fleet = JSON.parse(cli("servers", "list", "--json")) as {
    servers: { id: string; name: string; controlServer?: boolean }[];
  };
  const databases = () => {
    const listed = JSON.parse(cli("databases", "list", "--json")) as { databases?: { id: string; engine: string }[] };
    return listed.databases ?? [];
  };
  const primary = fleet.servers.find((server) => server.controlServer) ?? fleet.servers[0];
  if (!primary) throw new Error("the failover fixture needs a primary server");
  const oldDatabases = new Set(databases().map((db) => db.id));
  cli(
    "catalog",
    "install",
    test.entry,
    "--project",
    fixtureProject,
    "--servers",
    primary.id,
    ...(sync ? ["--companions", "adminer=true", "--values", "ADMIN_PORT=18171"] : []),
    "--yes",
  );

  const page = await context.newPage();
  if (sync) await holdDesktopLayoutOnResize(page);
  // Reloads between failover states should not start volume-inspection
  // containers that can still hold the test volume during cleanup.
  await page.route(/\/dockwell\.v1\.BackupService\/PreviewBackup(\?|$)/, (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/proto",
      body: cache ? number(1, 2) : Buffer.concat([number(1, 1), bytes(2, test.name)]),
    }),
  );
  if (fleet.servers.length < 3) {
    const frame = (value: Buffer, flags = 0) => {
      const header = Buffer.alloc(5);
      header[0] = flags;
      header.writeUInt32BE(value.length, 1);
      return Buffer.concat([header, value]);
    };
    const server = (id: string, name: string) =>
      frame(bytes(1, Buffer.concat([bytes(1, id), bytes(2, name), number(4, 1)])));
    await page.route("**/dockwell.v1.ServerService/WatchServers", (route) =>
      route.fulfill({
        contentType: "application/connect+proto",
        body: Buffer.concat([
          server(primary.id, primary.name),
          server("srv_standby", "standby example"),
          server("srv_witness", "witness example"),
          frame(number(3, 1)),
          frame(Buffer.from("{}"), 2),
        ]),
      }),
    );
  }

  step(`database failover: arm ${test.name} on desktop, check armed state, and turn off on phone`);

  let armed = false;
  let activeMode = 1; // DATABASE_FAILOVER_MODE_ASYNC
  let pendingEnabled = false;
  let pendingMode = 1;
  let configureCalls = 0;
  let phoneStatus: PhoneStatus | undefined;

  const standby = () =>
    Buffer.concat([
      bytes(1, "srv_standby"),
      bytes(2, phoneStatus ? longStandby : "standby example"),
      bytes(3, phoneStatus?.replicaState ?? "streaming"),
      number(4, 0),
      number(5, 0),
      bytes(6, "10.112.0.62"),
      number(7, test.port),
      ...(phoneStatus ? [bytes(8, primary.id), bytes(11, "f".repeat(112))] : []),
      bytes(16, "dbr_standby"),
      ...(phoneStatus?.updateNeeded ? [number(19, 1)] : []),
      ...(phoneStatus?.retiredVolume ? [bytes(690, phoneStatus.retiredVolume)] : []),
    ]);

  const encodeFailoverStatus = () => {
    const state = phoneStatus?.state ?? (armed ? "armed" : "off");
    const enabled = state !== "off" && state !== "failed_over";
    return Buffer.concat([
      number(1, Number(enabled)),
      bytes(2, state),
      number(3, activeMode),
      number(4, 45),
      ...(cache
        ? [number(6, (enabled ? 6 : 4) * 1024 * 1024), number(30, 8 * 1024 * 1024)]
        : [number(5, enabled && !sync ? 40 : 30)]),
      bytes(8, primary.id),
      bytes(9, phoneStatus ? longPrimary : primary.name),
      bytes(10, "srv_standby"),
      bytes(11, phoneStatus ? longStandby : "standby example"),
      number(25, 1), // can_enable = true
      ...(state === "armed" ? [number(7, 1), number(12, 1), number(13, 28_000), bytes(14, "both"), number(15, 1)] : []),
      ...(phoneStatus?.fields ?? []),
    ]);
  };

  const encodeChange = (id: string, summary: string, state: number, armsFailover: boolean, rttNote: boolean) => {
    const target = Buffer.concat([
      bytes(1, "res_failover"),
      bytes(2, Buffer.concat([bytes(1, "database.replica"), bytes(2, "env_example"), bytes(3, "postgres-standby")])),
      number(3, 3), // UPDATE
    ]);
    const notes: Buffer[] = [];
    if (rttNote) {
      notes.push(
        bytes(
          8,
          Buffer.concat([
            bytes(1, "database_failover_sync_rtt"),
            bytes(2, `${primary.name} and standby example are 14 ms apart, so every commit waits one round trip.`),
            bytes(4, primary.name),
            bytes(4, "standby example"),
            bytes(4, "14"),
          ]),
        ),
      );
    }
    const planParts = [
      bytes(1, `fp-${id}`),
      bytes(2, number(2, 1)), // summary.change = 1
      bytes(3, Buffer.concat([target, bytes(6, "srv_standby")])),
      bytes(4, Buffer.concat([bytes(1, "srv_standby"), bytes(2, "standby example"), bytes(6, target)])),
      ...notes,
    ];
    if (armsFailover) planParts.push(number(690, 1));
    const plan = Buffer.concat(planParts);
    return Buffer.concat([bytes(1, id), bytes(2, summary), number(3, state), bytes(7, plan)]);
  };

  await page.route(/\/dockwell\.v1\.DatabaseService\/ListDatabaseReplicas(\?|$)/, (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/proto",
      body: Buffer.concat([bytes(1, standby()), number(3, 1), bytes(690, encodeFailoverStatus())]),
    }),
  );

  let activeChange = encodeChange("chg_fo_enable", `Turn on automatic failover for ${test.entry}`, 1, true, sync);
  await page.route(/\/dockwell\.v1\.DatabaseService\/ConfigureDatabaseFailover(\?|$)/, (route) => {
    configureCalls++;
    const decoded = decodeConfigureFailover(route.request().postDataBuffer() ?? Buffer.alloc(0));
    pendingEnabled = decoded.enabled;
    pendingMode = decoded.mode || 1;
    if (decoded.enabled) {
      if (decoded.mode !== (sync ? 2 : 1)) {
        throw new Error(`db-failover: unexpected ${test.name} mode ${decoded.mode}`);
      }
      if (
        cache
          ? decoded.lagSeconds !== 0 || decoded.lagBytes !== 6n * 1024n * 1024n
          : decoded.lagSeconds !== (sync ? 30 : 40) || decoded.lagBytes !== 0n
      ) {
        throw new Error(`db-failover: incorrect ${test.name} lag bounds`);
      }
      activeChange = encodeChange("chg_fo_enable", `Turn on automatic failover for ${test.entry}`, 1, true, sync);
    } else {
      activeChange = encodeChange("chg_fo_disable", `Turn off automatic failover for ${test.entry}`, 1, false, false);
    }
    return route.fulfill({ status: 200, contentType: "application/proto", body: bytes(1, activeChange) });
  });

  const connectFrame = (value: Buffer, flags = 0) => {
    const header = Buffer.alloc(5);
    header[0] = flags;
    header.writeUInt32BE(value.length, 1);
    return Buffer.concat([header, value]);
  };

  await page.route(/\/dockwell\.v1\.ChangeService\/WatchChange(\?|$)/, (route) =>
    route.fulfill({
      status: 200,
      contentType: "application/connect+proto",
      body: Buffer.concat([connectFrame(bytes(1, activeChange)), connectFrame(Buffer.from("{}"), 2)]),
    }),
  );

  await page.route(/\/dockwell\.v1\.ChangeService\/ApplyChange(\?|$)/, (route) => {
    armed = pendingEnabled;
    if (pendingEnabled) activeMode = pendingMode;
    activeChange = pendingEnabled
      ? encodeChange("chg_fo_enable", `Turn on automatic failover for ${test.entry}`, 3, true, sync)
      : encodeChange("chg_fo_disable", `Turn off automatic failover for ${test.entry}`, 3, false, false);
    return route.fulfill({ status: 200, contentType: "application/proto", body: bytes(1, activeChange) });
  });

  await page.route(/\/dockwell\.v1\.ChangeService\/DiscardChange(\?|$)/, (route) =>
    route.fulfill({ status: 200, contentType: "application/proto", body: Buffer.alloc(0) }),
  );

  const deleteFixture = async () => {
    const deletion = JSON.parse(
      cli("projects", "delete", fixtureProject, "--with-contents", "--plan-only", "--json"),
    ) as { change?: { id: string } };
    if (!deletion.change) throw new Error("the failover fixture's deletion plan is missing");
    await page.unroute(/\/dockwell\.v1\.ChangeService\/WatchChange(\?|$)/);
    await page.unroute(/\/dockwell\.v1\.ChangeService\/ApplyChange(\?|$)/);
    await page.unroute(/\/dockwell\.v1\.ChangeService\/DiscardChange(\?|$)/);
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/changes/${deletion.change.id}`);
    const plan = page.getByRole("dialog", { name: "Review plan" });
    await plan.waitFor();
    const code = plan.locator("#plan-confirm-why code");
    if (await code.count()) {
      await plan.getByRole("textbox", { name: /^Type / }).fill(await code.innerText());
    }
    await plan.getByRole("button", { name: /^Delete \d+ resources?/ }).click();
    try {
      await page.getByRole("dialog", { name: /resources? (are|is) deleted/ }).waitFor();
    } catch (error) {
      const { change } = JSON.parse(cli("changes", "get", deletion.change.id, "--json")) as {
        change?: { state?: string; error?: string };
      };
      throw new Error(`db-failover: deleting ${fixtureProject} ended in ${change?.state}: ${change?.error ?? ""}`, {
        cause: error,
      });
    }
  };

  try {
    // Desktop: open PostgreSQL database, turn on Synchronous failover, verify Armed state.
    await page.setViewportSize({ width: 1440, height: 900 });
    const selected = databases().find(
      (db) => db.engine === `DATABASE_ENGINE_${test.engine}` && !oldDatabases.has(db.id),
    );
    if (!selected) throw new Error(`db-failover: no ${test.name} database in the fixture`);
    await page.goto(`${origin}/databases/${selected.id}`);

    const panel = page.getByRole("region", { name: "Replicas" });
    const deleteLabel = `Delete ${fixtureProject}`;
    const deleteDatabase = page.getByRole("button", { name: deleteLabel, exact: true });
    const assertOverviewFits = async (label: string) => {
      await deleteDatabase.waitFor();
      if ((await deleteDatabase.getAttribute("title")) !== deleteLabel) {
        throw new Error("db-failover: the Delete action lost the full database name");
      }
      await assertPhoneFit(page, label);
    };
    await panel.getByText("Automatic failover", { exact: true }).waitFor({ timeout: 20_000 });
    await panel.getByRole("button", { name: "Turn on automatic failover" }).click();

    const sheet = page.getByRole("dialog", { name: "Turn on automatic failover" });
    await sheet.waitFor({ timeout: 15_000 });
    const loss = cache
      ? "The backlog limit covers one sample, and later writes can be lost until the old primary's 30 s lease expires."
      : "Writes can be lost during replication lag, between samples, and until the old primary's 30 s lease expires.";
    await sheet.getByText(loss).waitFor();
    if (sync) {
      await sheet.getByRole("radio", { name: "Synchronous", exact: true }).click();
      await sheet
        .getByText(
          "No committed writes are lost once the standby confirms synchronous replication, but every write waits on it and stalls if it goes down.",
        )
        .waitFor();
    } else {
      if (await sheet.getByRole("radio", { name: "Synchronous", exact: true }).count()) {
        throw new Error(`db-failover: ${test.name} shows a synchronous mode`);
      }
      await sheet.getByRole("button", { name: /Failover timing and lag limits/ }).click();
      await sheet
        .getByRole("textbox", { name: cache ? "Max replication lag (MiB)" : "Max replication lag (seconds)" })
        .fill(cache ? "6" : "40");
    }
    await sheet.getByRole("button", { name: "Review plan" }).click();

    const armPlan = page.getByRole("dialog", { name: "Review plan" }).last();
    await armPlan.waitFor({ timeout: 20_000 });
    if (sync) await armPlan.getByText(/Every write waits one 14 ms round trip/).waitFor();
    await armPlan.getByRole("button", { name: /Apply|Confirm/ }).click();
    const armDone = page.getByRole("dialog").getByRole("button", { name: "Done" });
    await armDone.waitFor({ timeout: 20_000 });
    await armDone.click();

    const armedSummary = sync
      ? "Fails over to standby example after 45 s · Sync · Lease valid"
      : cache
        ? "Fails over to standby example after 45 s · Max sampled lag 6 MiB · Lease valid"
        : "Fails over to standby example after 45 s · Async, max 40 s sampled lag · Lease valid";
    await panel.getByText(armedSummary).waitFor({ timeout: 20_000 });
    await panel.getByRole("button", { name: "Settings" }).waitFor();
    await panel.getByRole("button", { name: "Turn off" }).waitFor();

    if (sync) {
      const actions = page.locator(".database-page .page-actions");
      await actions.getByRole("button", { name: "Open Adminer", exact: true }).waitFor();
      await actions.getByRole("link", { name: "Open console", exact: true }).waitFor();
      await actions.getByRole("link", { name: "Open as an app", exact: true }).waitFor();
      await page.evaluate(() => document.documentElement.setAttribute("data-hold-desktop-layout", ""));
      await page.setViewportSize(phoneSize);
      const headerWidth = await actions.evaluate(async (header) => {
        await document.fonts.ready;
        return {
          right: Math.ceil(header.getBoundingClientRect().right),
          pageWidth: document.documentElement.scrollWidth,
        };
      });
      if (headerWidth.right > phoneSize.width || headerWidth.pageWidth > phoneSize.width) {
        throw new Error(
          `db-failover: desktop actions reach ${headerWidth.right} px during resize, page width is ${headerWidth.pageWidth} px`,
        );
      }
      // A fresh render at 390 px has the phone layout and the same armed fixture.
      await page.reload();
    }

    // Phone (390 px): verify Armed state fits cleanly, then turn failover off and verify Off state.
    await atWidth(page, phoneSize);
    await panel.getByText(armedSummary).waitFor({ timeout: 15_000 });
    await assertOverviewFits(`${test.name} armed after resize`);

    await panel.getByRole("button", { name: "Turn off" }).click();
    const offPlan = page.getByRole("dialog", { name: "Review plan" }).last();
    await offPlan.waitFor({ timeout: 20_000 });
    await offPlan.getByRole("button", { name: /Apply/ }).click();
    const offDone = page.getByRole("dialog").getByRole("button", { name: "Done" });
    await offDone.waitFor({ timeout: 20_000 });
    await offDone.click();

    await panel.getByRole("button", { name: "Turn on automatic failover" }).waitFor({ timeout: 20_000 });
    await assertOverviewFits(`${test.name} disarmed`);
    if (configureCalls !== 2) {
      throw new Error(`db-failover: expected 2 ConfigureDatabaseFailover calls, got ${configureCalls}`);
    }

    const outcome = Buffer.concat([
      bytes(2, "chg_fo_promote"),
      bytes(3, primary.id),
      bytes(4, longPrimary),
      bytes(5, "srv_standby"),
      bytes(6, longStandby),
      number(7, 40),
      number(9, Number(sync)),
      bytes(10, "promoted"),
      ...(sync ? [] : [number(12, 48)]),
    ]);
    const rebuilt = [bytes(24, outcome), number(27, 1), bytes(28, primary.id), bytes(29, longPrimary)];
    const states: PhoneStatus[] = [
      { state: "armed", fields: [], label: "armed", detail: /Lease valid/ },
      {
        state: "counting_down",
        fields: [number(21, 45_000), number(26, 1)],
        label: "countdown",
        detail: /is unreachable · Failing over/,
        banner: /Both the control server/,
      },
      {
        state: "promoting",
        fields: [bytes(23, "chg_fo_promote")],
        label: "promoting",
        detail: /and updating linked apps/,
        banner: /updating linked apps on the private network/,
      },
      {
        state: "degraded",
        fields: [bytes(16, "failover_primary_stop_pending"), bytes(18, primary.id), bytes(19, longPrimary)],
        label: "stop pending",
        detail: /checks that its old database process stopped/,
        banner: /automatic failover is waiting/,
        action: `Open ${longPrimary}`,
      },
      {
        state: "paused",
        fields: [
          bytes(16, "failover_standby_unhealthy"),
          bytes(17, `Could not read replication status on ${longStandby}. Check the standby before promoting it.`),
          bytes(18, "srv_standby"),
          bytes(19, longStandby),
          bytes(24, bytes(10, "held_back")),
        ],
        label: "held back",
        detail: /could not confirm that replication is ready/,
        action: `Open ${longStandby}`,
      },
      {
        state: "paused",
        fields: [bytes(16, "failover_retry_standby"), bytes(18, "srv_standby"), bytes(19, longStandby), number(26, 1)],
        label: "waiting to retry",
        detail: /to stop granting .* write access/,
        banner: /is waiting to retry/,
        action: `Open ${longStandby}`,
      },
      {
        state: "failed_over",
        fields: rebuilt,
        replicaState: "retired",
        retiredVolume: "vol_stopped_copy",
        label: "after failover",
        detail: /Automatic failover is off/,
        banner: sync ? /Zero committed writes were lost/ : /Up to 48 s of recent writes/,
        action: `Rebuild ${longPrimary} as replica`,
      },
      {
        state: "failed_over",
        fields: [...rebuilt, bytes(16, "failover_change_incomplete"), bytes(20, "chg_fo_promote")],
        replicaState: "fence_pending",
        label: "incomplete failover",
        detail: sync ? /Zero committed writes were lost/ : /Up to 48 s of recent writes/,
        banner: /Linked apps may still use the old primary/,
        action: "Review remaining steps",
      },
    ];
    if (test.engine === "MYSQL") {
      states.push(
        {
          state: "promoting",
          fields: [bytes(16, "failover_relay_draining"), bytes(23, "chg_fo_promote")],
          label: "draining relay logs",
          detail: /is applying received relay logs/,
          banner: /applies its received relay logs/,
        },
        {
          state: "degraded",
          fields: [
            bytes(16, "failover_failed"),
            bytes(18, "srv_standby"),
            bytes(19, longStandby),
            bytes(20, "chg_fo_promote"),
            bytes(31, "relay_applier_failed"),
          ],
          label: "failed relay drain",
          detail: /did not confirm promotion yet/,
          banner: /could not apply its relay logs/,
          action: `Open ${longStandby}`,
        },
      );
    }
    if (cache) {
      states.push({
        state: "paused",
        fields: [bytes(16, "failover_agent_outdated"), bytes(18, "srv_standby"), bytes(19, longStandby)],
        replicaState: "broken",
        updateNeeded: true,
        label: "agent update needed",
        detail: /agent needs an update to hold failover write leases/,
      });
    }
    for (const state of states) {
      step(`database failover: ${test.name} ${state.label} fits on a phone with long names`);
      phoneStatus = state;
      await page.reload();
      await panel.locator(`[data-failover-state="${state.state}"]`).getByText(state.detail).waitFor();
      if (state.banner) await page.getByText(state.banner).waitFor();
      if (state.updateNeeded) await panel.getByText("Update needed", { exact: true }).waitFor();
      await panel.getByTitle(longStandby, { exact: true }).first().waitFor();
      if (state.action) await page.getByText(state.action, { exact: true }).waitFor();
      if (state.retiredVolume) {
        const copy = panel.getByRole("link", { name: "Open stopped copy" });
        await copy.waitFor();
        if ((await copy.getAttribute("href")) !== `/volumes/${state.retiredVolume}`) {
          throw new Error("db-failover: the stopped copy link did not use the reviewed volume ID");
        }
      }
      await assertOverviewFits(`${test.name} ${state.label}`);
      if (state.state === "armed") {
        await panel.getByRole("button", { name: "Settings" }).click();
        const settings = page.getByRole("dialog", { name: "Automatic failover settings" });
        const disclosure = sync ? /No committed writes are lost/ : loss;
        await settings.getByText(disclosure).waitFor();
        await assertPhoneFit(page, `${test.name} settings`);
        const width = await settings.evaluate((el) =>
          Math.max(
            ...[el, ...el.querySelectorAll(".dw-sheet-body")].map((part) => part.scrollWidth - part.clientWidth),
          ),
        );
        if (width > 1) throw new Error(`db-failover: ${test.name} settings sheet overflows by ${width} px`);
        await settings.getByRole("button", { name: "Cancel", exact: true }).click();
      }
    }
  } finally {
    try {
      await deleteFixture();
    } finally {
      await page.close();
    }
  }
}

export const flow: Flow = {
  order: 55.6,
  shard: 2,
  async run(_, run) {
    for (const engine of engines) await runFailoverCase(run, engine);
  },
};
