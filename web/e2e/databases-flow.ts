// SPDX-License-Identifier: AGPL-3.0-only

// The Databases section end to end, on the fake Docker Engine of scripts/fakedocker:
// from the rail to every database, with what PostgreSQL said of itself when the
// agent asked it in its own container, onto one database's page with its password
// masked, who signs in to it, its backups and a restore of one, an upgrade the catalog
// offers, and the same on a phone. scripts/docker-e2e.sh reads real PostgreSQL, MySQL
// and Redis the same way.

import { readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";

import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { atWidth, LONG_HOSTNAME, onTop, pastTheEdge } from "./sheets.ts";

export interface DatabasesFlowOptions {
  origin: string;
  /** Reports each step. */
  step: (what: string) => void;
  /** Saves screenshots of a screen, if the run was asked to. */
  shoot: (page: Page, name: string) => Promise<void>;
  /** The directory the control plane reads more entries from, for a release newer than the built-in one. */
  catalogDir: string;
}

function fail(message: string): never {
  throw new Error(message);
}

/** Fails if the page scrolls sideways at its width, naming what reaches past it. */
async function fitsItsWidth(page: Page, what: string) {
  const edge = await pastTheEdge(page);
  const width = page.viewportSize()?.width ?? 0;
  if (edge.wider > 0) fail(`${what} scrolls sideways at ${width} px, by ${edge.wider} px: ${edge.what}`);
}

export async function databasesFlow(page: Page, { origin, step, shoot, catalogDir }: DatabasesFlowOptions) {
  step("databases: the rail leads to them, with what the catalog's PostgreSQL says of itself");
  await atWidth(page, { width: 1440, height: 900 });
  await page.goto(`${origin}/apps`);
  await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Databases" }).click();
  await page.getByRole("heading", { level: 1, name: "Databases" }).waitFor();
  if (new URL(page.url()).pathname !== "/databases") fail(`the rail's Databases opens ${page.url()}`);
  const table = page.getByRole("table", { name: "Databases" });
  // The catalog's flow upgraded its install, so its PostgreSQL is the one with Adminer beside it.
  const row = table.getByRole("row").filter({ hasText: "adminer" }).first();
  await row.waitFor({ timeout: 20_000 });
  await row.getByText("PostgreSQL 17.11").waitFor({ timeout: 20_000 });
  await row.getByText("3 of 100").waitFor();
  const engines = page.getByRole("list", { name: "Engines" });
  await engines.getByRole("link", { name: /PostgreSQL/ }).waitFor();
  if ((await engines.getByRole("link", { name: /Adminer|pgAdmin/ }).count()) !== 0)
    fail("Create a database offers a tool that makes no database");
  // One tile for each engine, however many catalogs have it, and the rest one step away (#599).
  const names = await engines.locator(".databases-engine-name").allTextContents();
  if (new Set(names).size !== names.length) fail(`Create a database shows an engine twice: ${names.join(", ")}`);
  const more = await page.getByRole("link", { name: "More in the catalog" }).getAttribute("href");
  if (more !== "/catalog?category=databases") fail(`More in the catalog opens ${more}`);

  step("databases: New database opens here, from its defaults, with its engine picked from a list");
  await page.getByRole("link", { name: "New database" }).click();
  const making = page.getByRole("dialog", { name: "New database" });
  const engine = making.getByRole("group", { name: "Engine" });
  await engine.getByRole("radio", { name: /PostgreSQL/ }).waitFor({ state: "attached" });
  if (!(await engine.getByRole("radio", { name: /PostgreSQL/ }).isChecked()))
    fail("New database doesn't start at PostgreSQL");
  await making.getByRole("group", { name: "Name" }).waitFor();
  await engine.locator("label", { hasText: "MySQL" }).click();
  await making
    .getByRole("group", { name: "Name" })
    .getByText(/^mysql/)
    .waitFor();
  if (new URL(page.url()).searchParams.get("new") !== "mysql") fail(`picking MySQL left the address at ${page.url()}`);
  await shoot(page, "databases-new");
  await making.getByRole("button", { name: "Cancel" }).click();
  await making.waitFor({ state: "hidden" });
  await page.getByRole("region", { name: "Backups" }).getByText("Last run").waitFor();
  await fitsItsWidth(page, "the databases list");
  await shoot(page, "databases-list");

  step("databases: a database's page lists what to connect with, its password masked until a passkey reveals it");
  await row.click();
  // The catalog's PostgreSQL, titled by its install's name, postgres (#796).
  await page.getByRole("heading", { level: 1, name: "postgres", exact: true }).waitFor();
  const connect = page.getByRole("region", { name: "Connect" });
  await connect.getByText("postgres://postgres:••••••••••••@db:5432/app", { exact: true }).waitFor();
  await connect.getByText("Kept in the secret POSTGRES_PASSWORD").waitFor();
  // The virtual authenticator answers the passkey prompt, as Touch ID would.
  await connect.getByRole("button", { name: "Reveal password" }).click();
  await connect.getByRole("button", { name: "Copy password" }).waitFor({ timeout: 20_000 });
  const revealed = (await connect.locator(".dw-conn-code.is-revealed").innerText()).trim();
  if (!/^[A-Za-z0-9]{32}$/.test(revealed)) fail(`the revealed password reads ${revealed.length} characters`);
  await connect.getByText(`postgres://postgres:${revealed}@db:5432/app`, { exact: true }).waitFor();
  await connect.getByRole("button", { name: "Hide" }).click();
  if ((await page.content()).includes(revealed)) fail("the page keeps the password after it's hidden");

  step("databases: changing the password is a plan, with a new one generated in the database and its secret at once");
  await connect.getByRole("button", { name: "Change password" }).click();
  const changing = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await changing.getByRole("button", { name: /Apply plan/ }).waitFor({ timeout: 30_000 });
  await shoot(page, "database-change-password-plan");
  await changing.getByRole("button", { name: /Apply plan/ }).click();
  const changed = page.getByRole("button", { name: "Done", exact: true });
  await changed.waitFor({ timeout: 60_000 });
  await changed.click();
  await connect.getByRole("button", { name: "Reveal password" }).click();
  await connect.getByRole("button", { name: "Copy password" }).waitFor({ timeout: 20_000 });
  const renewed = (await connect.locator(".dw-conn-code.is-revealed").innerText()).trim();
  if (!/^[A-Za-z0-9]{32}$/.test(renewed) || renewed === revealed)
    fail("changing the password left the secret as it was");
  await connect.getByRole("button", { name: "Hide" }).click();
  await page.getByText("99.2").waitFor();
  await page.getByText(/PostgreSQL's own dump, while it runs/).waitFor();
  // The Overview counts its users, and leaves listing them to their tab (#798).
  await page.getByText(/^\d+ users? · \d+ databases? of your own$/).waitFor();
  if (await page.getByRole("table", { name: "Users of postgres" }).isVisible())
    fail("the Overview repeats the Users tab's table");
  await fitsItsWidth(page, "a database's page");
  await shoot(page, "database-detail");

  step(
    "databases: external access lets in only the addresses listed, says it's unencrypted, and has the tunnel a step away",
  );
  const external = page.getByRole("region", { name: "External access" });
  await external.getByText("Off. Private connections still work", { exact: true }).waitFor();
  await external.getByRole("switch", { name: "Let addresses in" }).click();
  const allow = external.getByRole("textbox", { name: "Allow from" });
  await allow.fill("");
  await external.getByRole("button", { name: /Review plan/ }).click();
  await external.getByText(/Name an address or a range to let in/).waitFor();
  await allow.fill("203.0.113.0/24");
  await external.getByRole("button", { name: /Review plan/ }).click();
  const opening = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await opening.getByText(/isn't encrypted/).waitFor({ timeout: 30_000 });
  await shoot(page, "database-external-plan");
  const openPlan = await opening.innerText();
  for (const part of ["firewall", "5432"]) {
    if (!openPlan.toLowerCase().includes(part))
      fail(`the plan for external access doesn't say "${part}": ${openPlan.slice(0, 400)}`);
  }
  // Its deny of 5432 can't cut anyone off the server, so it neither warns so nor asks for a typed code (#850).
  if (/may cut off access/i.test(openPlan))
    fail(`the plan for external access says it may cut off access: ${openPlan.slice(0, 400)}`);
  if (/Type .+ to apply it/.test(openPlan)) fail("the plan for external access asks for a typed code");
  await opening.getByRole("button", { name: "Use an SSH tunnel" }).click();
  await opening.waitFor({ state: "detached" });
  if ((await external.getByRole("button", { name: "Use an SSH tunnel" }).getAttribute("aria-expanded")) !== "true")
    fail("Use an SSH tunnel in the plan didn't open the tunnel on the page");
  await external.getByRole("button", { name: "Cancel" }).click();

  step("databases: its users have a tab of their own, where its first user's password is Connect's secret");
  await page.getByRole("link", { name: "Open users" }).click();
  const usersTable = page.getByRole("table", { name: "Users of postgres" });
  await usersTable.getByText("app", { exact: true }).first().waitFor();
  const first = usersTable.getByRole("row").filter({ hasText: "Can do anything" });
  await first.getByText("POSTGRES_PASSWORD").waitFor();
  if ((await page.getByRole("table", { name: "Databases in postgres" }).count()) !== 0) {
    fail("the Users tab repeated the Databases table");
  }
  await first.getByRole("button", { name: /^Actions for / }).click();
  await page
    .getByRole("menuitem", { name: /Use in an app/ })
    .getByText(/isn't an app's/)
    .waitFor();
  await page.keyboard.press("Escape");
  await shoot(page, "database-users");

  step("databases: a user with a database of their own is a plan, with a password no one typed");
  await page.getByRole("button", { name: "Add a user" }).click();
  const adding = page.getByRole("dialog", { name: "Add a user to postgres" });
  await adding.getByLabel("User", { exact: true }).fill("orders");
  await shoot(page, "database-add-user");
  await adding.getByRole("button", { name: /Review plan/ }).click();
  const planned = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await planned.getByRole("button", { name: /Apply plan/ }).waitFor({ timeout: 30_000 });
  await shoot(page, "database-add-user-plan");
  const shownPlan = await planned.innerText();
  if (!shownPlan.includes("orders")) fail(`the plan for a user doesn't name them: ${shownPlan.slice(0, 400)}`);
  // The server's name, as long as a name may be and with nowhere to break, is no password (#738).
  const unnamed = shownPlan.replaceAll(LONG_HOSTNAME, "");
  if (/[A-Za-z0-9]{32}/.test(unnamed.replace(/ORDERS_DATABASE_PASSWORD|chg_[A-Z0-9]+|sha256:[0-9a-f]+/g, ""))) {
    fail("the plan for a user shows what may be its password");
  }
  await planned.getByRole("button", { name: /Apply plan/ }).click();
  const done = page.getByRole("button", { name: "Done", exact: true });
  await done.waitFor({ timeout: 60_000 });
  await done.click();
  const orders = page
    .getByRole("table", { name: "Users of postgres" })
    .getByRole("row")
    .filter({ hasText: "ORDERS_DATABASE_PASSWORD" });
  await orders.waitFor({ timeout: 30_000 });
  await orders.getByText("orders", { exact: true }).first().waitFor();
  await shoot(page, "database-user-added");

  step("databases: its backups are a tab, where one is taken and one restores through a plan");
  await page.getByRole("navigation", { name: "Database sections" }).getByRole("link", { name: "Backups" }).click();
  const backups = page.getByRole("table", { name: "Backups of postgres, newest first" });
  await backups.getByRole("row").filter({ hasText: "PostgreSQL dump" }).first().waitFor({ timeout: 15_000 });
  const before = await backups.getByRole("row").count();
  await page.getByRole("button", { name: "Back up now" }).first().click();
  const sheet = page.getByRole("dialog", { name: /^Back up / });
  await sheet.getByText(/uses PostgreSQL's own dump/).waitFor({ timeout: 20_000 });
  await sheet.getByRole("button", { name: "Back up", exact: true }).click();
  const deadline = Date.now() + 30_000;
  while ((await backups.getByRole("row").count()) <= before) {
    if (Date.now() > deadline) fail("the backup taken from a database's page isn't on its list");
    await page.waitForTimeout(250);
  }
  await backups.getByRole("row").nth(1).getByText("Done").waitFor({ timeout: 30_000 });
  await shoot(page, "database-backups");
  await backups.getByRole("row").nth(1).getByRole("button", { name: "Restore", exact: true }).click();

  step("databases: a restore goes to a new database first, which its plan says leaves this one running");
  const where = page.getByRole("dialog", { name: "Restore postgres" });
  if ((await where.getByLabel("Name").inputValue()) !== "postgres-restored")
    fail("the new database's name isn't filled in as postgres-restored");
  await shoot(page, "database-restore-where");
  // On a phone the sheet keeps to its width: its cards, its name and its buttons.
  await atWidth(page, { width: 390, height: 844 });
  await fitsItsWidth(page, "the restore sheet on a phone");
  const past = await where.evaluate((sheet) => {
    const right = sheet.getBoundingClientRect().right;
    return [...sheet.querySelectorAll("*")]
      .filter((el) => el.getBoundingClientRect().width > 0 && el.getBoundingClientRect().right > right + 0.5)
      .map((el) => `${el.tagName.toLowerCase()}.${[...el.classList].join(".")}`)
      .slice(0, 5);
  });
  if (past.length > 0) fail(`the restore sheet on a phone reaches past its edge: ${past.join(", ")}`);
  await shoot(page, "database-restore-where-phone");
  await atWidth(page, { width: 1440, height: 900 });
  await where.getByRole("button", { name: "Review plan" }).click();
  const plan = page.locator(".plan-sheet");
  const loads = plan.locator(".plan-risk").filter({ hasText: /^Loads the dump from .* into db on / });
  await loads.waitFor({ timeout: 30_000 });
  await loads.getByText("The database it was taken of keeps running as it is.").waitFor();
  if ((await plan.getByText("replaced, and undoing this puts it back").count()) > 0)
    fail("a restore into a new database says it replaces data");
  if ((await plan.locator(".plan-gate").count()) > 0) fail("a restore into a new database asks for a fingerprint");
  await shoot(page, "database-restore-new-plan");
  await plan.getByRole("button", { name: "Cancel" }).click();
  await plan.waitFor({ state: "hidden" });

  step("databases: a newer release of its entry is an upgrade, a plan that backs it up first");
  const entry = join(catalogDir, "postgres.yaml");
  const builtIn = readFileSync("internal/catalog/snapshot/entries/postgres.yaml", "utf8");
  const newer = builtIn
    .replace('version: "17.11"', 'version: "17.12"')
    .replace(/^release: (\d+)$/m, (_, current: string) => `release: ${Number(current) + 1}`)
    .replace(/postgres:17\.11@sha256:[0-9a-f]{64}/, `postgres:17.12@sha256:${"3".repeat(64)}`);
  if (newer === builtIn || !newer.includes("postgres:17.12@"))
    fail("the newer release of PostgreSQL reads the same as the built-in one");
  writeFileSync(entry, newer);
  try {
    await page.getByRole("navigation", { name: "Database sections" }).getByRole("link", { name: "Overview" }).click();
    await page.reload();
    await page.getByText("PostgreSQL 17.12 is out").waitFor({ timeout: 20_000 });
    await shoot(page, "database-upgrade");
    await page.getByRole("button", { name: "Upgrade to 17.12" }).click();
    await plan.getByText("Its volumes are backed up first").waitFor({ timeout: 30_000 });
    await plan.getByRole("button", { name: "Cancel" }).click();
    await plan.waitFor({ state: "hidden" });
  } finally {
    rmSync(entry, { force: true });
  }

  step("databases: on a phone, each is a row that opens its page");
  await atWidth(page, { width: 390, height: 844 });
  await page.goto(`${origin}/databases`);
  const phoneRow = page.locator(".databases-phone-row").filter({ hasText: "PostgreSQL 17.11" }).first();
  await phoneRow.waitFor({ timeout: 20_000 });
  await fitsItsWidth(page, "the databases list on a phone");
  await phoneRow.click();
  const phoneConnect = page.getByRole("region", { name: "Connect" });
  const masked = phoneConnect.locator(".dw-conn-code.is-masked");
  await masked.waitFor({ timeout: 20_000 });
  await fitsItsWidth(page, "a database's page on a phone");
  // The masked password keeps to one line beside its actions, rather than a dot to a line.
  const tall = await masked.evaluate((el) => el.getBoundingClientRect().height);
  if (tall > 28) fail(`the masked password on a phone is ${Math.round(tall)} px tall, more than one line`);
  await atWidth(page, { width: 1440, height: 900 });
}

/** Where sign-in.ts runs this among the flows, on the fake engine (flows.ts). */
export const flow: Flow = { order: 55, shard: 1, run: (page, run) => databasesFlow(page, run) };
