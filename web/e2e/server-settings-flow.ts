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
  await addressRow.getByRole("button").click();
  await page.getByRole("dialog", { name: "Set public address" }).waitFor();
  await page.keyboard.press("Escape");
  await page.getByRole("dialog", { name: "Set public address" }).waitFor({ state: "hidden" });

  const labelsRow = settingsPanel.locator(".server-settings-row").nth(2);
  await labelsRow.getByRole("button").click();
  await page.getByRole("dialog", { name: "Server labels" }).waitFor();
  await page.keyboard.press("Escape");
  await page.getByRole("dialog", { name: "Server labels" }).waitFor({ state: "hidden" });

  step("server settings: host tool link navigates into Toolbox");
  await toolsPanel.getByRole("link", { name: /Swap/ }).click();
  await page.waitForURL(new RegExp(`${serverPath}/toolbox#swap$`));
  await page.getByRole("heading", { name: "Swap", exact: true }).waitFor({ timeout: SEEN_WITHIN });

  step("server settings: reachable on a phone from the System tab menu and from search");
  await atWidth(page, { width: 390, height: 844 });
  await page.goto(`${origin}${serverPath}`);
  await page.getByRole("button", { name: /^System/ }).click();
  await page.getByRole("menuitem", { name: "Settings", exact: true }).click();
  await page.waitForURL(new RegExp(`${serverPath}/settings$`));
  await page.getByRole("region", { name: "Server settings" }).waitFor({ timeout: SEEN_WITHIN });
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
  if (overflow) fail("Settings tab overflows horizontally on a 390px phone");
  await shoot(page, "server-settings-phone");

  await page.keyboard.press("Control+k");
  const bar = page.getByRole("dialog", { name: "Command bar" });
  await bar.getByRole("option", { name: `Rename ${heading}`, exact: true }).waitFor({ timeout: SEEN_WITHIN });
  await bar
    .getByRole("option", { name: `Edit the labels of ${heading}`, exact: true })
    .waitFor({ timeout: SEEN_WITHIN });
  await page.keyboard.press("Escape");
  await bar.waitFor({ state: "hidden" });

  await atWidth(page, { width: 1440, height: 900 });
}

export const flow: Flow = { order: 82.7, run: (page, run) => serverSettingsFlow(page, run) };
