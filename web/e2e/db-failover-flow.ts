// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import { BinaryReader } from "@bufbuild/protobuf/wire";

import type { Flow, FlowRun } from "./flows.ts";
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

async function runFailoverCase({ bin, context, data, env, origin, step }: FlowRun, test: (typeof engines)[number]) {
  const sync = test.engine === "POSTGRESQL";
  const cache = test.engine === "REDIS";
  const fixtureProject = `failover-${test.entry}-example`;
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
  const database = () => {
    const listed = JSON.parse(cli("databases", "list", "--json")) as { databases?: { id: string; engine: string }[] };
    return listed.databases?.find((db) => db.engine === `DATABASE_ENGINE_${test.engine}`);
  };
  const install = !database();
  const primary = fleet.servers.find((server) => server.controlServer) ?? fleet.servers[0];
  if (!primary) throw new Error("the failover fixture needs a primary server");
  if (install) cli("catalog", "install", test.entry, "--project", fixtureProject, "--servers", primary.id, "--yes");

  const page = await context.newPage();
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

  const standby = Buffer.concat([
    bytes(1, "srv_standby"),
    bytes(2, "standby example"),
    bytes(3, "streaming"),
    number(4, 0),
    number(5, 0),
    bytes(6, "10.112.0.62"),
    number(7, test.port),
    bytes(16, "dbr_standby"),
  ]);

  const encodeFailoverStatus = () => {
    if (!armed) {
      return Buffer.concat([
        number(1, 0), // enabled = false
        bytes(2, "off"),
        number(3, activeMode),
        number(4, 45), // wait_seconds
        ...(cache ? [number(6, 4 * 1024 * 1024), number(30, 8 * 1024 * 1024)] : [number(5, 30)]),
        bytes(8, primary.id),
        bytes(9, primary.name),
        bytes(10, "srv_standby"),
        bytes(11, "standby example"),
        number(25, 1), // can_enable = true
      ]);
    }
    return Buffer.concat([
      number(1, 1), // enabled = true
      bytes(2, "armed"),
      number(3, activeMode),
      number(4, 45),
      ...(cache ? [number(6, 6 * 1024 * 1024), number(30, 8 * 1024 * 1024)] : [number(5, sync ? 30 : 40)]),
      number(7, 1), // generation
      bytes(8, primary.id),
      bytes(9, primary.name),
      bytes(10, "srv_standby"),
      bytes(11, "standby example"),
      number(12, 1), // lease_valid = true
      number(13, 28_000), // lease_remaining_ms
      bytes(14, "both"),
      number(15, 1), // witness_ok = true
      number(25, 1), // can_enable = true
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
      body: Buffer.concat([bytes(1, standby), number(3, 1), bytes(690, encodeFailoverStatus())]),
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
    if (install) {
      const deletion = JSON.parse(
        cli("projects", "delete", fixtureProject, "--with-contents", "--plan-only", "--json"),
      ) as { change?: { id: string } };
      if (!deletion.change) throw new Error("the failover fixture's deletion plan is missing");
      await page.unroute(/\/dockwell\.v1\.ChangeService\/WatchChange(\?|$)/);
      await page.unroute(/\/dockwell\.v1\.ChangeService\/ApplyChange(\?|$)/);
      await page.unroute(/\/dockwell\.v1\.ChangeService\/DiscardChange(\?|$)/);
      await page.setViewportSize({ width: 1440, height: 900 });
      await page.goto(`${origin}/changes/${deletion.change.id}`);
      const plan = page.getByRole("dialog", { name: "Review plan" });
      await plan.waitFor();
      const code = plan.locator("#plan-confirm-why code");
      if (await code.count()) {
        await plan.getByRole("textbox", { name: /^Type / }).fill(await code.innerText());
      }
      await plan.getByRole("button", { name: /^Delete \d+ resources?/ }).click();
      await page.getByRole("dialog", { name: /resources? (are|is) deleted/ }).waitFor();
    }
  };

  try {
    // Desktop: open PostgreSQL database, turn on Synchronous failover, verify Armed state.
    await page.setViewportSize({ width: 1440, height: 900 });
    const selected = database();
    if (!selected) throw new Error(`db-failover: no ${test.name} database in the fixture`);
    await page.goto(`${origin}/databases/${selected.id}`);

    const panel = page.getByRole("region", { name: "Replicas" });
    await panel.getByText("Automatic failover", { exact: true }).waitFor({ timeout: 20_000 });
    await panel.getByRole("button", { name: "Turn on automatic failover" }).click();

    const sheet = page.getByRole("dialog", { name: "Turn on automatic failover" });
    await sheet.waitFor({ timeout: 15_000 });
    const loss = cache
      ? "Replication is asynchronous, so recent acknowledged writes that did not reach the replica can be lost."
      : "Writes stay fast, and failover can lose up to 45 s of recent committed writes.";
    await sheet.getByText(loss).waitFor();
    if (sync) {
      await sheet.getByRole("radio", { name: "Synchronous", exact: true }).click();
      await sheet
        .getByText(
          "No committed writes are lost, but every write waits on the standby and stalls if the standby goes down.",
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
      ? "Fails over to standby example after 45 s · Sync, zero write loss · Lease valid"
      : cache
        ? "Fails over to standby example after 45 s · Max lag 6 MiB · Lease valid"
        : "Fails over to standby example after 45 s · Async, max 40 s lag · Lease valid";
    await panel.getByText(armedSummary).waitFor({ timeout: 20_000 });
    await panel.getByRole("button", { name: "Settings" }).waitFor();
    await panel.getByRole("button", { name: "Turn off" }).waitFor();

    // Phone (390 px): verify Armed state fits cleanly, then turn failover off and verify Off state.
    await page.setViewportSize({ width: 390, height: 844 });
    await panel.getByText(armedSummary).waitFor({ timeout: 15_000 });
    const armedWidth = await page.evaluate(() => document.documentElement.scrollWidth);
    if (armedWidth > 390) {
      throw new Error(`db-failover: armed failover page scrolls sideways at 390 px (${armedWidth} px)`);
    }

    await panel.getByRole("button", { name: "Turn off" }).click();
    const offPlan = page.getByRole("dialog", { name: "Review plan" }).last();
    await offPlan.waitFor({ timeout: 20_000 });
    await offPlan.getByRole("button", { name: /Apply/ }).click();
    const offDone = page.getByRole("dialog").getByRole("button", { name: "Done" });
    await offDone.waitFor({ timeout: 20_000 });
    await offDone.click();

    await panel.getByRole("button", { name: "Turn on automatic failover" }).waitFor({ timeout: 20_000 });
    const offWidth = await page.evaluate(() => document.documentElement.scrollWidth);
    if (offWidth > 390) {
      throw new Error(`db-failover: disarmed failover page scrolls sideways at 390 px (${offWidth} px)`);
    }
    if (configureCalls !== 2) {
      throw new Error(`db-failover: expected 2 ConfigureDatabaseFailover calls, got ${configureCalls}`);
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
  async run(_, run) {
    for (const engine of engines) await runFailoverCase(run, engine);
  },
};
