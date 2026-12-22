// SPDX-License-Identifier: AGPL-3.0-only

// Fleet actions (ADR 0094), on a real control plane: servers picked on Servers go to
// New fleet action, which restarts a system service on each through one plan. The
// second server's agent, which the health flow left stopped, is left out of the
// change, as the page and the plan both say; with it connected, the plan has its
// steps wave by wave. Upgrade agent's link opens it with the upgrade picked and its
// server as the target (#1049). Fleet actions then lists what ran, and Activity's Fleet
// view shows it beside servers joining (#1049). Then both on a phone, Review plan in reach.

import type { Page } from "playwright-core";

import type { Flow, FlowRun } from "./flows.ts";
import { atWidth } from "./sheets.ts";

const SEEN_WITHIN = 20_000;

function fail(message: string): never {
  throw new Error(message);
}

export async function fleetActionsFlow(
  page: Page,
  { origin, step, shoot }: Pick<FlowRun, "origin" | "step" | "shoot">,
) {
  step("fleet actions: servers picked on Servers go to New fleet action, and a restart runs on each through a plan");
  await atWidth(page, { width: 1440, height: 900 });
  await page.goto(`${origin}/servers?closed=true`);
  const table = page.getByRole("table", { name: /^Servers/ });
  await table.waitFor({ timeout: SEEN_WITHIN });
  const listed = (await page.evaluate(async () => (await fetch("/v1/servers")).json())) as {
    servers?: { id: string; name: string; controlServer?: boolean; connection?: string }[];
  };
  const control = listed.servers?.find((s) => s.controlServer) ?? fail(`no control server: ${JSON.stringify(listed)}`);
  const second =
    listed.servers?.find((s) => s.name === "second") ?? fail(`no second server: ${JSON.stringify(listed)}`);
  const away = second.connection !== "CONNECTION_CONNECTED";

  await table.getByRole("checkbox", { name: control.name, exact: true }).check();
  await table.getByRole("checkbox", { name: second.name, exact: true }).check();
  const bar = page.getByRole("region", { name: "Picked servers" });
  await bar.getByText("2 selected").waitFor();
  await shoot(page, "servers-picked");
  await bar.getByRole("link", { name: "Run fleet action" }).click();
  await page.waitForFunction(() => window.location.pathname === "/fleet-actions");
  await page.getByText("2 servers picked").waitFor({ timeout: SEEN_WITHIN });

  await page.getByRole("radio", { name: /Act on a system service/ }).check();
  // A pick of the services both servers have, with typing kept (#1049, F3).
  await page.getByRole("combobox", { name: "System service" }).fill("nginx.service");
  const target = page.getByRole("region", { name: "Target" });
  // Down, or waiting for its agent, in the words every fleet screen has (#1049's review, M3).
  const leftOut = new RegExp(`^${second.name} (is down|is waiting for its agent), so it isn't in this change$`);
  if (away) await target.getByText(leftOut).waitFor();
  const summary = page.getByRole("complementary", { name: "Summary" });
  await summary.getByText("Restart nginx.service").waitFor();
  // The Summary names only the servers the plan takes, and says why it leaves one out, in Servers' word (#1049, F1).
  if (away) await summary.getByText(new RegExp(`^${second.name} left out: (down|waiting for its agent)$`)).waitFor();
  await shoot(page, "fleet-action-new");

  await page.getByRole("button", { name: "Review plan" }).click();
  const plan = page.getByRole("dialog", { name: "Review plan" });
  await plan
    .locator(".plan-step-line")
    .getByText(/Restart\s*nginx\.service on /)
    .first()
    .waitFor({ timeout: SEEN_WITHIN });
  if (away) {
    await plan.getByText(leftOut).waitFor();
  } else {
    await plan.getByText("Steps by wave").waitFor();
  }
  await shoot(page, "fleet-action-plan");
  await plan.getByRole("button", { name: /^Apply plan/ }).click();
  await page.getByRole("button", { name: "Done", exact: true }).click({ timeout: 30_000 });
  await plan.waitFor({ state: "hidden" });

  step("Upgrade agent opens New fleet action with the upgrade picked and its server as the target");
  await page.goto(`${origin}/fleet-actions?servers=${second.id}&action=upgrade`);
  await page.getByText("1 server picked").waitFor({ timeout: SEEN_WITHIN });
  if (!(await page.getByRole("radio", { name: /Upgrade the agent/ }).isChecked())) {
    fail("Upgrade agent's link opened New fleet action without the upgrade picked");
  }

  step("fleet actions: the list says what ran and opens it, and Activity's Fleet view shows it beside servers joining");
  await page.goto(`${origin}/fleet-actions`);
  const history = page.getByRole("table", { name: "Fleet actions" });
  const ran = history.getByRole("row", { name: /Restart nginx\.service/ }).first();
  await ran.waitFor({ timeout: SEEN_WITHIN });
  await page.getByRole("link", { name: "New fleet action" }).first().waitFor();
  await shoot(page, "fleet-actions-history");
  await ran.getByRole("button").click();
  const opened = page.getByRole("dialog");
  await opened.waitFor({ timeout: SEEN_WITHIN });
  await page.keyboard.press("Escape");
  await opened.waitFor({ state: "hidden" });

  await page.goto(`${origin}/activity?kind=fleet`);
  const fleetView = page.getByRole("radio", { name: /^Fleet/ });
  await fleetView.waitFor({ timeout: SEEN_WITHIN });
  if (!(await fleetView.isChecked())) fail("Activity opened on ?kind=fleet without the Fleet view chosen");
  await page
    .getByRole("row", { name: /nginx\.service/ })
    .first()
    .waitFor({ timeout: SEEN_WITHIN });
  await page
    .getByRole("row", { name: new RegExp(`${second.name} joined the fleet`) })
    .first()
    .waitFor();
  await shoot(page, "activity-fleet");

  step(
    "on a phone, Fleet actions and New fleet action fit their width, a row says its waves and what a press does, a server's event opens its facts, and Review plan is in reach",
  );
  await atWidth(page, { width: 390, height: 844 });
  await page.goto(`${origin}/fleet-actions`);
  const phoneList = page.getByRole("list", { name: "Fleet actions" });
  await phoneList.waitFor({ timeout: SEEN_WITHIN });
  const phoneRow = phoneList.getByRole("button", { name: /Restart nginx\.service/ }).first();
  const rowText = (await phoneRow.textContent()) ?? "";
  if (!/\d+ (waves?|servers?)/.test(rowText) || !/(Review plan|Follow|See why|Open)$/.test(rowText.trim())) {
    fail(`a phone's fleet action row reads "${rowText}", without its waves or what a press does`);
  }
  const listWide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (listWide > 390) fail(`Fleet actions is ${listWide} px wide on a 390 px phone`);
  await shoot(page, "fleet-actions-history-phone");

  // A server's event that isn't a change opens its facts in a sheet, as the wide list's detail.
  await page.goto(`${origin}/activity?kind=fleet`);
  // On a phone the eight kinds are a select, on Fleet, and nothing runs past the edge (#1049, G4).
  const kinds = page.getByRole("combobox", { name: "Event type" });
  if ((await kinds.inputValue({ timeout: SEEN_WITHIN })) !== "fleet")
    fail("a phone's Activity isn't on its Fleet view");
  const activityWide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (activityWide > 390) fail(`Activity is ${activityWide} px wide on a 390 px phone`);
  await page
    .getByRole("button", { name: new RegExp(`${second.name} joined the fleet`) })
    .first()
    .click({ timeout: SEEN_WITHIN });
  const facts = page.getByRole("dialog");
  await facts.getByText("About", { exact: true }).waitFor({ timeout: SEEN_WITHIN });
  await facts.getByRole("link", { name: second.name }).first().waitFor();
  await shoot(page, "activity-fleet-event-phone");
  await page.keyboard.press("Escape");
  await facts.waitFor({ state: "hidden" });
  await page.goto(`${origin}/fleet-actions?new=true`);
  await page.getByRole("heading", { name: "New fleet action" }).first().waitFor({ timeout: SEEN_WITHIN });
  await page.getByRole("radio", { name: /Apply OS updates/ }).waitFor();
  const wide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (wide > 390) {
    // What runs past the edge, so the failure says where to look.
    const past = await page.evaluate(() =>
      [...document.querySelectorAll("main *")]
        .filter((el) => el.getBoundingClientRect().right > 391)
        .slice(-3)
        .map((el) => `${el.tagName.toLowerCase()}.${[...el.classList].join(".")} "${el.textContent?.slice(0, 40)}"`)
        .join("; "),
    );
    fail(`New fleet action is ${wide} px wide on a 390 px phone: ${past}`);
  }
  // Review plan stays above the tab bar, not under it or at the very bottom of the form (#1049, F4 and its review, L2).
  const review = page.locator(".fleet-action-foot").getByRole("button", { name: "Review plan" });
  const box = await review.boundingBox();
  const tabbar = await page.locator(".tabbar").first().boundingBox();
  if (!box || !tabbar || box.y + box.height > tabbar.y) {
    fail(`Review plan isn't above the tab bar on a phone: ${JSON.stringify({ box, tabbar })}`);
  }
  await shoot(page, "fleet-action-phone");
  await atWidth(page, { width: 1440, height: 900 });
}

/** Where sign-in.ts runs this among the flows: after system services, before the second server leaves (flows.ts). */
export const flow: Flow = { order: 96.5, shard: 1, run: (page, run) => fleetActionsFlow(page, run) };
