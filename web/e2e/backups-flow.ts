// SPDX-License-Identifier: AGPL-3.0-only

// Backups end to end, on the fake Docker Engine of scripts/fakedocker: from the rail
// to a database's dump of what the catalog installed, then a restore through a plan
// that says what it replaces, and onto Activity. The same comes from an app's page.
// scripts/docker-e2e.sh proves a restore on real Docker.

import type { Locator, Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";

export interface BackupsFlowOptions {
  origin: string;
  /** Reports each step. */
  step: (what: string) => void;
  /** Saves screenshots of a screen, if the run was asked to. */
  shoot: (page: Page, name: string) => Promise<void>;
}

function fail(message: string): never {
  throw new Error(message);
}

/**
 * Chooses PostgreSQL's volume in a sheet that opens on the first by name, which a
 * run with other apps makes one with nothing in it. The catalog's flow leaves two
 * called data, so each says whose it is first, as "postgres · data" (#1206 audit, C1).
 */
async function pickTheDatabase(sheet: Locator) {
  const volume = sheet.getByLabel("Volume");
  const database = volume.locator("option", { hasText: /^[^·]*postgres[^·]* · data$/i });
  await volume.selectOption((await database.getAttribute("value")) ?? fail("PostgreSQL's data isn't on offer"));
}

export async function backupsFlow(page: Page, { origin, step, shoot }: BackupsFlowOptions) {
  step("backups: the rail leads to them, with what the catalog's upgrade took");
  await atWidth(page, { width: 1280, height: 900 });
  await page.goto(`${origin}/apps`);
  await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Backups" }).click();
  await page.getByRole("heading", { level: 1, name: "Backups" }).waitFor();
  await page.getByRole("table", { name: "Backups, newest first" }).getByRole("row").nth(1).waitFor();

  step("backups: a database's dump says it stops nothing, and its server says how it went");
  await page.getByRole("button", { name: "Back up now" }).click();
  const sheet = page.getByRole("dialog", { name: /^Back up / });
  await pickTheDatabase(sheet);
  await sheet.getByText(/uses PostgreSQL's own dump/).waitFor({ timeout: 20_000 });
  await shoot(page, "backups-sheet");
  await sheet.getByRole("button", { name: "Back up", exact: true }).click();
  const table = page.getByRole("table", { name: "Backups, newest first" });
  const row = table.getByRole("row").nth(1);
  await row.getByText("Done").waitFor({ timeout: 30_000 });
  await row.getByText("PostgreSQL dump").waitFor();
  await shoot(page, "backups-list");

  step("backups: Test restore runs a drill of its own, and its row says how that went");
  await row.getByRole("button", { name: "Test restore" }).click();
  // The fake engine's PostgreSQL answers whatever it's asked, so any end will do: what
  // a drill checks is internal/backup's tests' to say.
  await row.getByText(/^(Restore tested|Unpacked whole|Restore test failed|Not tested)/).waitFor({ timeout: 60_000 });
  await row.getByRole("button", { name: "Test again" }).waitFor();
  await shoot(page, "backups-drilled");

  step("backups: a restore is a plan, which says what it replaces and what stops, and takes a confirmation");
  await row.getByRole("button", { name: "Restore", exact: true }).click();
  // A catalog database's backup asks where to first: a new database, or in its place (ADR 0106).
  const where = page.getByRole("dialog", { name: /^Restore / });
  if (!(await where.getByRole("radio", { name: /To a new database/ }).isChecked()))
    fail("a catalog database's restore doesn't start on a new database");
  await shoot(page, "backups-restore-where");
  await where.getByRole("radio", { name: /^Replace / }).check();
  await where.getByRole("button", { name: "Review plan" }).click();
  const plan = page.locator(".plan-sheet");
  const risk = plan.locator(".plan-risk");
  await risk.getByText(/with the dump from/).waitFor({ timeout: 30_000 });
  await risk.getByText(/stops? while it loads, and what was made since goes/).waitFor();
  // How it goes is one step away, under the title and its one sentence (#793).
  await risk.getByText("How this works").click();
  await risk.getByText(/starts anew on an empty volume/).waitFor();
  await plan.getByText("replaced, and undoing this puts it back").waitFor();
  await shoot(page, "backups-restore-plan");
  const apply = plan.locator(".dw-sheet-foot").getByRole("button", { name: /Apply plan/ });
  if (!(await apply.isDisabled())) fail("a restore applies with no confirmation");
  const code = await plan.locator(".plan-gate code").innerText();
  await plan.locator(".dw-sheet-foot .plan-gate input").fill(code);
  await apply.click();
  await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 60_000 });
  await shoot(page, "backups-restored");
  await plan.getByRole("button", { name: "Done" }).click();

  step("backups: it's on Activity, with the restore as a change that can be undone");
  await page.goto(`${origin}/activity?kind=backups`);
  await page
    .getByRole("row", { name: /Backed up data/ })
    .first()
    .waitFor({ timeout: 15_000 });
  await page.goto(`${origin}/activity?kind=changes`);
  const restored = page.getByRole("row", { name: /Restore data/ }).first();
  await restored.click();
  await page.getByRole("button", { name: "Undo this change" }).waitFor({ timeout: 15_000 });

  step(
    "backups: the catalog's database came with a daily schedule, which says what it costs, and changes through a plan",
  );
  await page.goto(`${origin}/backups`);
  const schedules = page.getByRole("region", { name: "Schedules" });
  // Its install planned it, a line of its own, kept on the server as no storage is connected yet (#793).
  const daily = schedules.getByRole("listitem").filter({ hasText: "Daily at 03:00" }).first();
  await daily.waitFor({ timeout: 15_000 });
  // Where backups stay is said once, in Destinations; no schedule repeats it (#1073, C3). Earlier flows (the fleet
  // mesh's) leave more than one server on this stand, so it may be each server's disk; the unit tests pin naming
  // the one server.
  await page
    .getByRole("region", { name: "Destinations" })
    .getByText(/^Only on .+'s disk, unencrypted/)
    .waitFor();
  if ((await schedules.getByText(/Kept only on the server/).count()) > 0) {
    fail("a schedule repeats Destinations' one-disk line");
  }
  // What a schedule holds is only what it took (#1073, C2): the flow's backups so far were taken by hand, so
  // while the schedule hasn't run it holds none of them. Its first run is at 03:00 in its zone, which a long run
  // can cross; then it may hold its own, and the unit tests pin those states.
  if ((await daily.getByText("Hasn't run yet").count()) > 0) {
    await daily.getByText(/^Keeps the newest \d+ · none from this schedule yet/).waitFor();
  } else {
    await daily.getByText(/^Keeps the newest \d+ · (holding \d+ |none on the server now)/).waitFor();
  }
  await daily.getByRole("button", { name: "Edit this schedule" }).click();
  const schedule = page.getByRole("dialog", { name: "Change the schedule" });
  await schedule.getByText(/takes about/).waitFor({ timeout: 20_000 });
  const keep = schedule.getByLabel("Backups to keep");
  await keep.fill("14");
  await shoot(page, "backups-schedule");
  await schedule.getByRole("button", { name: "Review plan" }).click();
  const planned = page.locator(".plan-sheet");
  await planned.getByRole("button", { name: /Apply plan/ }).click();
  await planned.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await planned.getByRole("button", { name: "Done" }).click();
  await schedules
    .getByText(/^Keeps the newest 14 · /)
    .first()
    .waitFor({ timeout: 15_000 });

  step("backups: Add storage opens a connection sheet, and its plan hides its secret key");
  const destinations = page.getByRole("region", { name: "Destinations" });
  await destinations.getByRole("button", { name: /^Add( storage)?$/ }).click();
  const adding = page.getByRole("dialog", { name: "Add a connection" });
  const signsIn = "e2e-secret-that-signs-in";
  await adding.getByRole("button", { name: "Another S3-compatible store" }).click();
  await adding.getByRole("textbox", { name: "Endpoint" }).fill("https://[2001:db8::10]:9000");
  await adding.getByRole("textbox", { name: "Bucket" }).fill("e2e-bucket");
  await adding.getByRole("textbox", { name: "Access key ID" }).fill("AKIDE2EBACKUP");
  await adding.getByLabel("Secret access key").fill(signsIn);
  await adding.getByText(/Can't reach it|No answer/).waitFor({ timeout: 90_000 });
  await adding.getByText(/It saves unchecked/).waitFor();
  const review = adding.getByRole("button", { name: "Review plan" });
  await shoot(page, "backups-destination");
  await review.click();
  const sending = page.locator(".plan-sheet");
  const applying = sending.getByRole("button", { name: /Apply plan/ });
  await applying.waitFor({ timeout: 15_000 });
  const shown = await sending.innerText();
  if (shown.includes(signsIn)) fail("a connection's plan shows its secret key");
  await applying.click();
  await sending.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await sending.getByRole("button", { name: "Done" }).click();
  await adding.waitFor({ state: "detached", timeout: 15_000 });
  await destinations.getByRole("link", { name: "e2e-bucket" }).waitFor({ timeout: 15_000 });
  await shoot(page, "backups-destinations");

  step("backups: picking an unused connection seals it inline, and a copy that can't get there says why");
  await atWidth(page, { width: 1024, height: 800 });
  await page.goto(`${origin}/backups`);
  await page.getByRole("button", { name: "Back up now" }).click();
  const toStorage = page.getByRole("dialog", { name: /^Back up / });
  await pickTheDatabase(toStorage);
  await toStorage.getByText(/uses PostgreSQL's own dump/).waitFor({ timeout: 20_000 });
  await toStorage.getByRole("radio", { name: /Use .*e2e-bucket/ }).check();
  const backUpBtn = toStorage.getByRole("button", { name: "Review plan and back up" });
  if (!(await backUpBtn.isDisabled())) fail("sealing a connection goes ahead before its passphrase is kept");
  const passphrase = (await toStorage.locator(".backup-passphrase span").allInnerTexts()).join("");
  if (passphrase.length < 32) fail(`a destination's passphrase reads as ${passphrase.length} characters`);
  // Copied by hand, it has to be what the button copies, with no line break in it.
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"]);
  const selected = await toStorage.locator(".backup-passphrase").evaluate(async (code) => {
    const selection = window.getSelection();
    selection?.selectAllChildren(code);
    document.execCommand("copy");
    selection?.removeAllRanges();
    return navigator.clipboard.readText();
  });
  await toStorage.getByRole("button", { name: "Copy the passphrase" }).click();
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  if (selected !== copied || copied !== passphrase) {
    fail(`a passphrase selected by hand reads ${JSON.stringify(selected)}, and Copy gives ${JSON.stringify(copied)}`);
  }
  await toStorage.getByLabel("I've kept a copy of the passphrase").check();
  await backUpBtn.click();
  const destPlan = page.locator(".plan-sheet");
  const applyDest = destPlan.getByRole("button", { name: /Apply plan/ });
  await applyDest.waitFor({ timeout: 15_000 });
  if ((await destPlan.innerText()).includes(passphrase)) fail("a destination's plan shows its passphrase");
  await applyDest.click();
  await destPlan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await destPlan.getByRole("button", { name: "Done" }).click();
  const noCopy = page.getByRole("row").filter({ hasText: "It didn't reach e2e-bucket" }).first();
  await noCopy.waitFor({ timeout: 60_000 });
  await noCopy.getByText(/Check the destination's endpoint/).waitFor();
  const edge = await noCopy.getByRole("button", { name: "Delete this backup" }).boundingBox();
  if (!edge || edge.x + edge.width > 1024) fail("a long copy error pushes a backup's buttons off the page");
  await shoot(page, "backups-copy-failed");
  await atWidth(page, { width: 1280, height: 900 });

  step("backups: an app's page shows its newest, and takes another");
  // journal has a db too, so go by the app. A link that has no width can't be clicked,
  // which holds the list to showing its names with two servers at this width.
  await page.goto(`${origin}/apps?q=postgres`);
  await page.getByRole("table", { name: "Apps" }).getByRole("link", { name: "db", exact: true }).click();
  const panel = page.getByRole("region", { name: "Backups" });
  await panel.getByText("PostgreSQL dump").waitFor({ timeout: 15_000 });
  await panel.getByRole("button", { name: "Back up now" }).click();
  const again = page.getByRole("dialog", { name: "Back up data" });
  await again.getByText(/uses PostgreSQL's own dump/).waitFor({ timeout: 20_000 });
  await again.getByRole("button", { name: "Cancel" }).click();
  await shoot(page, "backups-app");

  step("backups: on a phone, they stack");
  await atWidth(page, { width: 360, height: 780 });
  await page.goto(`${origin}/backups`);
  await page.locator(".backup-phone").getByText("data").first().waitFor();
  await page.getByRole("link", { name: "Back" }).waitFor();
  await page.getByRole("button", { name: "Back up now" }).waitFor();
  if ((await page.evaluate(() => document.documentElement.scrollWidth)) > 360) {
    fail("the backups page scrolls sideways on a phone");
  }
  await shoot(page, "backups-phone");
  await atWidth(page, { width: 1280, height: 900 });
}

/** Where sign-in.ts runs this among the flows, on the fake engine (flows.ts). */
export const flow: Flow = { order: 50, shard: 1, run: (page, run) => backupsFlow(page, run) };
