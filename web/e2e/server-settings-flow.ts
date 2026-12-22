// SPDX-License-Identifier: AGPL-3.0-only
// Server Settings tab (#1073, I2): one place for a server's name, public address,
// labels and clock time zone, with links into Toolbox and SSH, while the overflow
// menu keeps Reboot and every moved item stays reachable on a phone from both the
// Settings tab and search.

import type { Page } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { atWidth } from "./sheets.ts";

const SEEN_WITHIN = 20_000;

function fail(message: string): never {
  throw new Error(`server-settings: ${message}`);
}

export async function serverSettingsFlow(
  page: Page,
  { origin, step, shoot }: Pick<FlowRun, "origin" | "step" | "shoot">,
): Promise<void> {
  await atWidth(page, { width: 1440, height: 900 });
  const serverPath = await ownServerPath(page, origin);
  await page.goto(`${origin}${serverPath}`);
  const serverTabs = page.getByRole("navigation", { name: /^Server / });
  await serverTabs.getByRole("link", { name: "Settings", exact: true }).waitFor({ timeout: SEEN_WITHIN });
  const heading = (await page.getByRole("heading", { level: 1 }).textContent())?.trim() ?? "";
  if (!heading) fail("couldn't read server name from heading");

  step("server settings: overflow menu keeps Reboot and moves settings to the Settings tab");
  await page.getByRole("button", { name: `Actions for ${heading}` }).click();
  const menuItems = await page.getByRole("menuitem").allTextContents();
  if (!menuItems.includes("Reboot")) fail(`overflow menu missing Reboot: ${JSON.stringify(menuItems)}`);
  for (const moved of ["Rename", "Set public address", "Change public address", "Edit labels"]) {
    if (menuItems.includes(moved)) fail(`overflow menu still holds ${moved}: ${JSON.stringify(menuItems)}`);
  }
  await page.keyboard.press("Escape");

  step("server settings: Settings tab lists name, public address, labels and time zone, then host tools");
  await serverTabs.getByRole("link", { name: "Settings", exact: true }).click();
  await page.waitForURL(new RegExp(`${serverPath}/settings$`));
  const settingsPanel = page.getByRole("region", { name: "Server settings" });
  await settingsPanel.waitFor({ timeout: SEEN_WITHIN });
  const terms = await settingsPanel.locator("dt").allTextContents();
  if (JSON.stringify(terms) !== JSON.stringify(["Name", "Public address", "Labels", "Time zone"])) {
    fail(`unexpected setting order: ${JSON.stringify(terms)}`);
  }
  await settingsPanel.getByText("This server's clock", { exact: true }).waitFor({ timeout: SEEN_WITHIN });
  const toolsPanel = page.getByRole("region", { name: "Host tools" });
  await toolsPanel.getByRole("link", { name: /Swap/ }).waitFor({ timeout: SEEN_WITHIN });
  await toolsPanel.getByRole("link", { name: /DNS and hosts/ }).waitFor({ timeout: SEEN_WITHIN });
  await toolsPanel.getByRole("link", { name: /SSH/ }).waitFor({ timeout: SEEN_WITHIN });
  await shoot(page, "server-settings");

  step("server settings: each setting opens its existing sheet in place");
  await settingsPanel.getByRole("button", { name: "Rename", exact: true }).click();
  await page.getByRole("dialog", { name: "Rename server" }).waitFor();
  await page.keyboard.press("Escape");
  await page.getByRole("dialog", { name: "Rename server" }).waitFor({ state: "hidden" });

  const addressRow = settingsPanel.locator(".server-settings-row").nth(1);
  await addressRow.getByRole("button", { name: /^(Change|Set)$/ }).click();
  await page.getByRole("dialog", { name: "Set public address" }).waitFor();
  await page.keyboard.press("Escape");
  await page.getByRole("dialog", { name: "Set public address" }).waitFor({ state: "hidden" });

  const labelsRow = settingsPanel.locator(".server-settings-row").nth(2);
  await labelsRow.getByRole("button", { name: /^(Edit|Add) labels$/ }).click();
  await page.getByRole("dialog", { name: "Server labels" }).waitFor();
  await page.keyboard.press("Escape");
  await page.getByRole("dialog", { name: "Server labels" }).waitFor({ state: "hidden" });

  step("server settings: time zone sheet opens and reaches Review plan");
  await settingsPanel.getByRole("button", { name: "Change time zone", exact: true }).click();
  const tzDialog = page.getByRole("dialog", { name: "Time zone" });
  const tzSelect = tzDialog.getByRole("combobox", { name: "Time zone" });
  await tzSelect.waitFor({ timeout: SEEN_WITHIN });
  const currentTz = await tzSelect.inputValue();
  const nextTz = currentTz === "Asia/Shanghai" ? "UTC" : "Asia/Shanghai";
  await tzSelect.selectOption(nextTz);
  await tzDialog.getByRole("button", { name: "Review plan", exact: true }).click();
  const planDialog = page.getByRole("dialog", { name: "Review plan" });
  await planDialog.waitFor({ timeout: SEEN_WITHIN });
  await planDialog.getByText(nextTz, { exact: false }).first().waitFor({ timeout: SEEN_WITHIN });
  await planDialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await planDialog.waitFor({ state: "hidden" });

  step("server settings: host tool anchor lands clear of the sticky top bar and focuses the panel heading");
  await toolsPanel.getByRole("link", { name: /Host cleanup/ }).click();
  await page.waitForURL(new RegExp(`${serverPath}/toolbox#cleanup$`));
  const cleanupHeading = page.getByRole("heading", { name: "Host cleanup", exact: true });
  await cleanupHeading.waitFor({ timeout: SEEN_WITHIN });
  const landedDesktop = await page.evaluate(() => {
    const panel = document.getElementById("cleanup");
    const heading = panel?.querySelector("h2");
    const topbar = document.querySelector(".topbar");
    const hr = heading?.getBoundingClientRect();
    const tr = topbar?.getBoundingClientRect();
    return {
      focused: document.activeElement === heading,
      headingTop: hr ? Math.round(hr.top) : -1,
      headingBottom: hr ? Math.round(hr.bottom) : -1,
      topbarBottom: tr ? Math.round(tr.bottom) : 0,
      viewportHeight: window.innerHeight,
    };
  });
  if (!landedDesktop.focused) fail(`#cleanup heading didn't take focus at 1440: ${JSON.stringify(landedDesktop)}`);
  if (
    landedDesktop.headingTop < landedDesktop.topbarBottom ||
    landedDesktop.headingBottom > landedDesktop.viewportHeight
  ) {
    fail(`#cleanup heading not clear of top bar at 1440: ${JSON.stringify(landedDesktop)}`);
  }

  step("server settings: SSH anchor on Firewall lands clear of the sticky bar after rules load");
  await page.goto(`${origin}${serverPath}/settings`);
  await page.getByRole("region", { name: "Host tools" }).getByRole("link", { name: /SSH/ }).click();
  await page.waitForURL(new RegExp(`${serverPath}/firewall#ssh$`));
  await page.getByRole("heading", { name: "SSH", exact: true }).waitFor({ timeout: SEEN_WITHIN });
  await page.waitForFunction(
    () => {
      const heading = document.getElementById("ssh")?.querySelector("h2");
      return Boolean(heading && document.activeElement === heading);
    },
    undefined,
    { timeout: SEEN_WITHIN },
  );
  const landedSsh = await page.evaluate(() => {
    const heading = document.getElementById("ssh")?.querySelector("h2");
    const topbar = document.querySelector(".topbar");
    const hr = heading?.getBoundingClientRect();
    const tr = topbar?.getBoundingClientRect();
    return {
      headingTop: hr ? Math.round(hr.top) : -1,
      headingBottom: hr ? Math.round(hr.bottom) : -1,
      topbarBottom: tr ? Math.round(tr.bottom) : 0,
      viewportHeight: window.innerHeight,
    };
  });
  if (landedSsh.headingTop < landedSsh.topbarBottom || landedSsh.headingBottom > landedSsh.viewportHeight) {
    fail(`#ssh heading not clear of top bar at 1440: ${JSON.stringify(landedSsh)}`);
  }

  step(
    "server settings: reachable on a phone from the System tab menu, anchor clears mobile header, and search lists all settings",
  );
  await atWidth(page, { width: 390, height: 844 });
  await page.goto(`${origin}${serverPath}`);
  await page.getByRole("button", { name: /^System/ }).click();
  await page.getByRole("menuitem", { name: "Settings", exact: true }).click();
  await page.waitForURL(new RegExp(`${serverPath}/settings$`));
  await page.getByRole("region", { name: "Server settings" }).waitFor({ timeout: SEEN_WITHIN });
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
  if (overflow) fail("Settings tab overflows horizontally on a 390px phone");
  await shoot(page, "server-settings-phone");

  await page
    .getByRole("region", { name: "Host tools" })
    .getByRole("link", { name: /Host cleanup/ })
    .click();
  await page.waitForURL(new RegExp(`${serverPath}/toolbox#cleanup$`));
  await page.getByRole("heading", { name: "Host cleanup", exact: true }).waitFor({ timeout: SEEN_WITHIN });
  const landedPhone = await page.evaluate(() => {
    const heading = document.getElementById("cleanup")?.querySelector("h2");
    const header = document.querySelector(".mobile-header");
    const hr = heading?.getBoundingClientRect();
    const tr = header?.getBoundingClientRect();
    return {
      focused: document.activeElement === heading,
      headingTop: hr ? Math.round(hr.top) : -1,
      headingBottom: hr ? Math.round(hr.bottom) : -1,
      headerBottom: tr ? Math.round(tr.bottom) : 0,
      viewportHeight: window.innerHeight,
    };
  });
  if (!landedPhone.focused) fail(`#cleanup heading didn't take focus at 390: ${JSON.stringify(landedPhone)}`);
  if (landedPhone.headingTop < landedPhone.headerBottom || landedPhone.headingBottom > landedPhone.viewportHeight) {
    fail(`#cleanup heading not clear of phone header at 390: ${JSON.stringify(landedPhone)}`);
  }

  await page.goto(`${origin}${serverPath}/settings`);
  await page.getByRole("region", { name: "Server settings" }).waitFor({ timeout: SEEN_WITHIN });
  await page.keyboard.press("Control+k");
  const bar = page.getByRole("dialog", { name: "Command bar" });
  await bar.getByRole("option", { name: `Rename ${heading}`, exact: true }).waitFor({ timeout: SEEN_WITHIN });
  await bar
    .getByRole("option", { name: `Set the public address of ${heading}`, exact: true })
    .waitFor({ timeout: SEEN_WITHIN });
  await bar
    .getByRole("option", { name: `Edit the labels of ${heading}`, exact: true })
    .waitFor({ timeout: SEEN_WITHIN });
  await page.keyboard.press("Escape");
  await bar.waitFor({ state: "hidden" });

  await atWidth(page, { width: 1440, height: 900 });
}

export const flow: Flow = { order: 82.7, shard: 1, run: (page, run) => serverSettingsFlow(page, run) };
