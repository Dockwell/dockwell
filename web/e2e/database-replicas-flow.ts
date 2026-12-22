// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Flow } from "./flows.ts";
import { bytes, number } from "./wire.ts";

export const flow: Flow = {
  order: 55.5,
  shard: 3,
  async run(_, { bin, context, data, env, origin, step }) {
    const shell = {
      ...process.env,
      ...env,
      DOCKWELL_URL: "",
      DOCKWELL_TOKEN: "",
      XDG_CONFIG_HOME: join(data, "cli-config"),
    };
    const cli = (...args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data], { encoding: "utf8", env: shell });
    cli("login", "--local");
    const fleet = JSON.parse(cli("servers", "list", "--json")) as {
      servers: { id: string; name: string; controlServer?: boolean }[];
    };
    const databases = JSON.parse(cli("databases", "list", "--json")) as { databases?: { engine: string }[] };
    const install = !databases.databases?.some((db) => db.engine === "DATABASE_ENGINE_POSTGRESQL");
    const primary = fleet.servers.find((server) => server.controlServer) ?? fleet.servers[0];
    if (!primary) throw new Error("the replica fixture needs a primary server");
    if (install)
      cli("catalog", "install", "postgres", "--project", "replica-example", "--servers", primary.id, "--yes");
    const page = await context.newPage();
    if (fleet.servers.length < 2) {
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
            server("srv_replica_fixture", "replica example"),
            frame(number(3, 1)),
            frame(Buffer.from("{}"), 2),
          ]),
        }),
      );
    }
    step("database replicas: see a standby and its replay lag, then review a new placement");
    const list = /\/dockwell\.v1\.DatabaseService\/ListDatabaseReplicas(\?|$)/;
    const add = /\/dockwell\.v1\.DatabaseService\/AddDatabaseReplica(\?|$)/;
    const standby = Buffer.concat([
      bytes(1, "srv_standby"),
      bytes(2, "standby example"),
      bytes(3, "streaming"),
      number(4, 2048),
      number(5, 3),
      bytes(6, "10.112.0.62"),
      number(7, 5432),
      bytes(16, "dbr_standby"),
    ]);
    const failover = Buffer.concat([
      bytes(1, "srv_failover"),
      bytes(2, "failover example"),
      bytes(3, "broken"),
      number(10, 1),
      bytes(16, "dbr_failover"),
    ]);
    const candidate = Buffer.concat([bytes(1, "srv_candidate"), bytes(2, "candidate example")]);
    const placement = Buffer.concat([
      bytes(1, "res_example"),
      bytes(2, Buffer.concat([bytes(1, "database.replica"), bytes(2, "env_example"), bytes(3, "postgres-candidate")])),
      number(3, 2),
    ]);
    const plan = Buffer.concat([
      bytes(1, "12345678abcdef"),
      bytes(2, number(1, 1)),
      bytes(3, Buffer.concat([placement, bytes(6, "srv_candidate")])),
      bytes(4, Buffer.concat([candidate, bytes(6, placement)])),
    ]);
    const planned = Buffer.concat([
      bytes(1, "chg_01JD6Z3R8M9QF2K7T4XW5BNC0V"),
      bytes(2, "Add a PostgreSQL replica on candidate example"),
      number(3, 1),
      bytes(7, plan),
    ]);
    await page.route(list, (route) =>
      route.fulfill({
        status: 200,
        contentType: "application/proto",
        body: Buffer.concat([bytes(1, standby), bytes(1, failover), bytes(2, candidate), number(3, 1)]),
      }),
    );
    await page.route(add, (route) =>
      route.fulfill({ status: 200, contentType: "application/proto", body: bytes(1, planned) }),
    );
    // Seed replica again's first step, the removal, as RemoveDatabaseReplica plans it.
    const removal = Buffer.concat([
      bytes(1, "chg_01JD6Z3R8M9QF2K7T4XW5BNC1V"),
      bytes(2, "Remove the PostgreSQL replica on failover example"),
      number(3, 1),
      bytes(7, plan),
    ]);
    await page.route(/\/dockwell\.v1\.DatabaseService\/RemoveDatabaseReplica(\?|$)/, (route) =>
      route.fulfill({ status: 200, contentType: "application/proto", body: bytes(1, removal) }),
    );
    const deleteFixture = async () => {
      if (install) {
        const deletion = JSON.parse(
          cli("projects", "delete", "replica-example", "--with-contents", "--plan-only", "--json"),
        ) as { change?: { id: string } };
        if (!deletion.change) throw new Error("the replica fixture's deletion plan is missing");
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
      await page.setViewportSize({ width: 1440, height: 900 });
      await page.goto(`${origin}/databases`);
      await page
        .getByRole("table", { name: "Databases" })
        .getByRole("row")
        .filter({ hasText: "PostgreSQL 17.11" })
        .first()
        .click({ timeout: 30_000 });
      const panel = page.getByRole("region", { name: "Replicas" });
      await panel.getByText("standby example", { exact: true }).waitFor({ timeout: 20_000 });
      await panel.getByText("Streaming", { exact: true }).waitFor();
      await panel.getByText(/2 KiB.*3 s|2 KB.*3 s|2.0 KB.*3 s/).waitFor();
      await panel
        .getByRole("row", { name: /failover example/ })
        .getByRole("button", { name: "Promote replica" })
        .waitFor();
      // A broken replica on a live server says so, with Seed replica again in place of a sentence of what to do (#1049, D1).
      const failoverRow = panel.getByRole("row", { name: /failover example/ });
      await failoverRow.getByText("Streaming stopped").waitFor();
      // Seed replica again opens the removal first, which says it's the first of two and what comes next (the review's M3);
      // closing it stops there.
      await failoverRow.getByRole("button", { name: "Seed replica again" }).click();
      const first = page.getByRole("dialog", { name: "Review plan" }).last();
      await first
        .getByText(
          "Step 1 of 2: remove the replica on failover example. Step 2 seeds it again there, as a plan of its own.",
        )
        .waitFor({ timeout: 20_000 });
      await first.getByRole("button", { name: "Cancel", exact: true }).click();
      await first.waitFor({ state: "hidden" });
      if (await page.getByRole("dialog", { name: "Review plan" }).count()) {
        throw new Error("closing the first of Seed replica again's plans opened the second");
      }
      // The table takes the panel's width (G5).
      const [tableWidth, bodyWidth] = await panel
        .locator(".database-replicas-table")
        .evaluate((el) => [el.getBoundingClientRect().width, el.parentElement?.getBoundingClientRect().width ?? 0]);
      if (Math.abs(tableWidth - bodyWidth) > 1) {
        throw new Error(`the replicas table is ${tableWidth} px wide in a ${bodyWidth} px panel`);
      }
      await page.getByLabel("Connection target").selectOption("srv_standby");
      await page.getByText(/10\.112\.0\.62:5432.*target_session_attrs=read-only/).waitFor();
      // One server to add it on is named in its button (G5).
      await panel.getByRole("button", { name: "Add a replica on candidate example" }).click();
      const review = page.getByRole("dialog", { name: "Review plan" }).last();
      await review
        .getByText(/Add a PostgreSQL replica on candidate example/)
        .first()
        .waitFor({ timeout: 20_000 });
      await review.getByRole("button", { name: "Cancel", exact: true }).click();
      await review.waitFor({ state: "hidden" });
      await page.setViewportSize({ width: 390, height: 844 });
      await panel.getByRole("button", { name: "Promote replica" }).waitFor();
      const width = await page.evaluate(() => document.documentElement.scrollWidth);
      const tableOverflow = await panel.locator(".dw-table-wrap").evaluate((el) => el.scrollWidth > el.clientWidth);
      if (width > 390 || tableOverflow) throw new Error("the replica page or table scrolls sideways at 390 px");
    } finally {
      try {
        await deleteFixture();
      } finally {
        await page.close();
      }
    }
  },
};
