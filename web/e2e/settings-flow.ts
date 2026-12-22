// SPDX-License-Identifier: AGPL-3.0-only

// Settings, as Settings-General.dc.html has it for an install: reached from the rail,
// the install named and given a time zone, each on Activity, how the panel is served
// and the field to give it a domain, a language for this browser, and the sections on a phone.
// Then Control plane, as Settings-ControlPlane.dc.html has it for one control plane.

import { readFile } from "node:fs/promises";

import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { atWidth, pastTheEdge } from "./sheets.ts";

interface SettingsFlowOptions {
  origin: string;
  step: (message: string) => void;
  shoot: (page: Page, name: string) => Promise<void>;
}

function fail(message: string): never {
  throw new Error(message);
}

export async function settingsFlow(page: Page, { origin, step, shoot }: SettingsFlowOptions) {
  step("settings: the rail leads to General, beside the other sections");
  await atWidth(page, { width: 1440, height: 900 });
  await page.goto(`${origin}/`);
  await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Settings" }).click();
  await page.getByRole("heading", { level: 1, name: "General" }).waitFor();
  const nav = page.getByRole("navigation", { name: "Settings" });
  if ((await nav.getByRole("link", { name: "General" }).getAttribute("aria-current")) !== "page") {
    fail("Settings' nav doesn't mark General as the page");
  }
  const panel = page.getByRole("region", { name: "Panel address" });
  await panel.getByText("Loopback only", { exact: true }).waitFor();
  // A domain is set here now (panel-domain-flow.ts sets one), not from steps to follow.
  await panel.getByRole("textbox", { name: "Domain" }).waitFor();
  await shoot(page, "settings-general");

  step("settings: naming the install and setting its time zone are on Activity, and the tab says the name");
  const install = page.getByRole("region", { name: "This install" });
  const name = install.getByRole("textbox", { name: "Name" });
  await name.fill("Acme servers");
  await install.getByRole("combobox", { name: "Time zone" }).selectOption("Europe/Amsterdam");
  await install.getByRole("button", { name: "Save" }).click();
  await install.getByText("Saved. It's on Activity.", { exact: true }).waitFor();
  await page.waitForFunction(() => document.title === "General · Acme servers");
  await page.goto(`${origin}/activity`);
  await page.getByText("Named this install Acme servers", { exact: true }).first().waitFor();
  await page.getByText("Set the time zone for new schedules to Europe/Amsterdam", { exact: true }).first().waitFor();

  step("settings: the panel shows in the language chosen for this browser on Profile, and goes back");
  await page.goto(`${origin}/profile`);
  await page
    .getByRole("region", { name: "Preferences" })
    .getByRole("combobox", { name: "Language" })
    .selectOption("zh-CN");
  await page.getByRole("heading", { level: 1, name: "个人资料和安全" }).waitFor();
  await page.reload();
  await page.getByRole("heading", { level: 1, name: "个人资料和安全" }).waitFor();
  await page.getByRole("region", { name: "偏好设置" }).getByRole("combobox", { name: "语言" }).selectOption("");
  await page.getByRole("heading", { level: 1, name: "Profile and security" }).waitFor();
  await page.goto(`${origin}/settings/general`);
  await page.getByRole("heading", { level: 1, name: "General" }).waitFor();

  step(
    "settings: Control plane says what runs it, where its state is, how its own backups stand, and how to upgrade it",
  );
  await page.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Control plane" }).click();
  await page.getByRole("heading", { level: 1, name: "Control plane" }).waitFor();
  const store = page.getByRole("region", { name: "State store" });
  await store.getByText(/^SQLite \d/).waitFor();
  await store.getByText(/\/control\/state\.db$/).waitFor();
  // The control plane backs itself up: the page says how its newest copy stands, with its actions there,
  // never a command to copy it by hand (#1206 audit, D1).
  const backups = page.getByRole("region", { name: "Backups" });
  await backups.getByText("Newest off-site copy").waitFor();
  await backups.getByRole("button", { name: "Take one now" }).waitFor();
  await backups.getByRole("button", { name: /^(Pick|Change) a destination$|^Change destination$/ }).waitFor();
  if ((await backups.getByText(/doesn't back itself up|dockwell-control\.tgz/).count()) !== 0) {
    fail("Control plane still says Dockwell doesn't back itself up, or gives a command to copy it by hand");
  }
  await page.getByRole("region", { name: "Updates" }).getByText("Over SSH, to update to the newest release").waitFor();
  await page
    .getByRole("region", { name: "Updates" })
    .getByText(/ runs here$/)
    .waitFor();
  await page
    .getByRole("region", { name: "Agents" })
    .getByText(/^\d+ connected$/)
    .waitFor();
  const replica = page.getByRole("article").first();
  await replica.getByText("Healthy", { exact: true }).waitFor();
  await replica.getByText(/with its agent, of a 250 MB budget$/).waitFor();
  await shoot(page, "settings-control-plane");

  step("settings: Members says the owner signs in, with a passkey, and that invites need the panel's domain");
  await page.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Members" }).click();
  await page.getByRole("heading", { level: 1, name: "Members" }).waitFor();
  await page.getByText("1 person signs in to this install, its owner", { exact: true }).waitFor();
  const people = page.getByRole("table", { name: "Who signs in to this install" });
  await people
    .getByRole("row")
    .filter({ hasText: "Owner" })
    .filter({ hasText: /passkey/ })
    .waitFor();
  // With one person and nobody invited, what each role can do waits for Invite someone (ADR 0049).
  if ((await page.getByRole("region", { name: "What each role can do" }).count()) !== 0) {
    throw new Error("Members shows what each role can do with one person and nobody invited");
  }
  await shoot(page, "settings-members");
  // This stand serves the panel on localhost alone, where nobody else can accept an invite.
  // Inviting, the link, the list and revoking run at a domain, in web/e2e/invites.ts.
  await page.getByRole("button", { name: "Invite someone" }).click();
  await page.getByText("Invites need the panel's domain", { exact: true }).waitFor();
  await page.getByRole("region", { name: "What each role can do" }).waitFor();
  // How you sign in is on Profile and security, not here (#801).
  if (await page.getByRole("region", { name: "How you sign in" }).count()) fail("Members still says how you sign in");
  await shoot(page, "settings-members-invite");

  step("settings: the install's passkey policy is Sign-in policy, and Profile says who you are first (#801)");
  await page.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Sign-in policy" }).click();
  await page.getByRole("heading", { level: 1, name: "Sign-in policy" }).waitFor();
  await page.getByText("Everyone confirms at least once an hour.").waitFor();
  await page.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Profile and security" }).click();
  const account = page.getByRole("region", { name: "Account" });
  await account.waitFor();
  await account.getByText(/ on the control server$/).waitFor();
  await page
    .getByRole("region", { name: "API tokens" })
    .getByText(/act(s)? for you|None yet/)
    .waitFor();

  step("settings: Profile changes your name with no passkey and your email with one, then back (#801)");
  const nameField = account.getByRole("textbox", { name: "Name" });
  const emailField = account.getByRole("textbox", { name: "Email" });
  const save = account.getByRole("button", { name: "Save" });
  const saved = account.getByText("Saved", { exact: true });
  const was = { name: await nameField.inputValue(), email: await emailField.inputValue() };
  if (!(await save.isDisabled())) fail("Save is on before anything changed");
  await nameField.fill("Mira Okafor");
  await save.click();
  await saved.waitFor();
  await account.locator(".profile-account-name", { hasText: "Mira Okafor" }).waitFor();
  // The virtual passkey confirms the new email.
  await emailField.fill("Mira.Okafor@example.com");
  await save.click();
  await saved.waitFor();
  if ((await emailField.inputValue()) !== "mira.okafor@example.com") {
    fail(`the email reads ${await emailField.inputValue()} after saving`);
  }
  // As it was, for the flows after this one, which sign in by it.
  await nameField.fill(was.name);
  await emailField.fill(was.email);
  await save.click();
  await saved.waitFor();
  await account.locator(".profile-account-name", { hasText: was.name }).waitFor();

  step("settings: the audit log lists every event, narrows to an action, and saves what it keeps as CSV");
  await page.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Audit log" }).click();
  await page.getByRole("heading", { level: 1, name: "Audit log" }).waitFor();
  const log = page.getByRole("table", { name: "The audit log, newest first" });
  await log.getByRole("cell", { name: "settings.name", exact: true }).first().waitFor();
  // Each says what happened in a sentence, as Activity does, never the JSON it records.
  await log
    .getByRole("row")
    .filter({ hasText: "settings.name" })
    .filter({ hasText: "Named this install" })
    .first()
    .waitFor();
  await page.getByRole("combobox", { name: "Time range" }).selectOption("all");
  await page.getByRole("textbox", { name: "Filter events" }).fill("owner.claim");
  await log.getByRole("cell", { name: "owner.claim", exact: true }).waitFor();
  await page.getByText("1 event, all there is.", { exact: true }).waitFor();
  // Changing your name and email, each with what it was and what it is (#801).
  await page.getByRole("textbox", { name: "Filter events" }).fill("account.");
  await log
    .getByRole("row")
    .filter({ hasText: "account.email" })
    .filter({ hasText: "Changed their email" })
    .first()
    .waitFor();
  await log
    .getByRole("row")
    .filter({ hasText: "account.name" })
    .filter({ hasText: "Changed their name" })
    .first()
    .waitFor();
  // What this flow did, which the newest page has whatever came before.
  await page.getByRole("textbox", { name: "Filter events" }).fill("settings.");
  await log.getByRole("cell", { name: "settings.time_zone", exact: true }).first().waitFor();
  await shoot(page, "settings-audit-log");
  const downloading = page.waitForEvent("download");
  await page.getByRole("button", { name: "Export CSV" }).click();
  const file = await downloading;
  const path = await file.path();
  const csv = path ? await readFile(path, "utf8") : "";
  // What the filters keep, and nothing else.
  if (
    !csv.startsWith("time,action,actor_kind,") ||
    !csv.includes(",settings.time_zone,") ||
    !csv.includes("time zone for new schedules") ||
    csv.includes('""previous""') ||
    csv.includes(",owner.claim,")
  ) {
    fail(`the audit log's CSV reads ${JSON.stringify(csv.slice(0, 200))}`);
  }

  step("settings: Integrations shows where backups go, and connects storage as a connection");
  await page.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Integrations" }).click();
  await page.getByRole("heading", { level: 1, name: "Integrations" }).waitFor();
  await page.getByRole("article", { name: "Cloudflare" }).waitFor();
  await shoot(page, "settings-integrations");
  // Storage's card to connect the first, or its section's own button once there is one.
  await page
    .getByRole("region", { name: "Object storage" })
    .getByRole("button", { name: /^Connect( storage)?$/ })
    .first()
    .click();
  const adding = page.getByRole("dialog", { name: "Add a connection" });
  await adding.getByRole("textbox", { name: "Bucket" }).waitFor();
  await adding.getByRole("button", { name: "Cancel" }).click();
  await adding.waitFor({ state: "detached" });

  step("settings: on a phone, the sections are a list reached from More");
  await atWidth(page, { width: 390, height: 844 });
  await page.goto(`${origin}/more`);
  await page.getByRole("link", { name: "Settings" }).click();
  await page.getByRole("heading", { level: 1, name: "Settings" }).waitFor();
  await page.getByRole("link", { name: "General" }).click();
  await page.getByRole("heading", { level: 1, name: "General" }).waitFor();
  const wide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (wide > 390) fail(`General is ${wide} px wide on a 390 px phone`);
  await page.goto(`${origin}/settings`);
  await page.getByRole("link", { name: "Control plane" }).click();
  await page.getByRole("heading", { level: 1, name: "Control plane" }).waitFor();
  await page
    .getByRole("region", { name: "State store" })
    .getByText(/^SQLite \d/)
    .waitFor();
  if ((await page.getByRole("link", { name: "Back", exact: true }).getAttribute("href")) !== "/settings") {
    fail("Control plane on a phone doesn't lead back to Settings");
  }
  const cpWide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (cpWide > 390) fail(`Control plane is ${cpWide} px wide on a 390 px phone`);

  step("settings: on a phone, every page of Settings fits the screen, opened on its own");
  // Each opened afresh, as a page that only fits after another loaded its styles wouldn't on its own, with
  // what earlier flows left, such as storage whose backup failed.
  for (const path of [
    "/settings",
    "/settings/general",
    "/settings/security",
    "/settings/members",
    "/settings/api-tokens",
    "/settings/audit-log",
    "/settings/control-plane",
    "/settings/integrations",
    "/profile",
  ]) {
    await page.goto(`${origin}${path}`);
    await page.locator("main").first().waitFor();
    await page
      .locator('[aria-busy="true"]')
      .first()
      .waitFor({ state: "detached", timeout: 15_000 })
      .catch(() => {});
    const edge = await pastTheEdge(page);
    if (edge.wider > 0) fail(`on a phone, ${path} is ${edge.wider}px wider than the page: ${edge.what}`);
  }

  // What later steps and screens read stays as it was.
  await atWidth(page, { width: 1440, height: 900 });
  await page.goto(`${origin}/settings/general`);
  await page.getByRole("heading", { level: 1, name: "General" }).waitFor();
  await name.fill("");
  await install.getByRole("combobox", { name: "Time zone" }).selectOption("");
  await install.getByRole("button", { name: "Save" }).click();
  await install.getByText("Saved. It's on Activity.", { exact: true }).waitFor();
}

/** Where sign-in.ts runs this among the flows, on the fake engine (flows.ts). */
export const flow: Flow = { order: 90, shard: 3, run: (page, run) => settingsFlow(page, run) };
