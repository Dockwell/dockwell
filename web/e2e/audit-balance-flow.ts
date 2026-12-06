// SPDX-License-Identifier: AGPL-3.0-only

// End-to-end verification for audit group G (#1073):
// - G6: on a phone, an app's sticky Open bar shows on Overview only and moves into the header menu on other tabs.
// - G7: sign-in, already-claimed /claim, /recover and /invite share the centred sign-in card layout.
// - G8: Files on a phone collapses deep breadcrumbs to … / parent / leaf with Copy path in its menu,
//       keeps Common places uncut, and gives each row a 44 px leading select target.
// - G9: phone tap targets >= 44 px on Backups (Test restore / Test again), System log service select, and Profile theme segments.

import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { checkTouchTargets } from "./phone-zh.ts";
import { atWidth } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const concat = (...parts: Buffer[]) => Buffer.concat(parts);

function fail(message: string): never {
  throw new Error(`audit-balance: ${message}`);
}

async function assertCentredAuthCard(page: Page, origin: string, path: string, heading: RegExp) {
  await page.goto(`${origin}${path}`);
  await page.getByRole("heading", { level: 1, name: heading }).waitFor({ timeout: 15_000 });
  const box = await page.evaluate(() => {
    const logo = document.querySelector(".signin-logo")?.getBoundingClientRect();
    const card = document.querySelector(".dw-panel.signin-panel")?.getBoundingClientRect();
    if (!logo || !card) return null;
    const viewport = window.innerWidth;
    return {
      viewport,
      cardLeft: card.left,
      cardRight: viewport - card.right,
      cardWidth: card.width,
      logoCenter: logo.left + logo.width / 2,
      cardCenter: card.left + card.width / 2,
    };
  });
  if (!box) fail(`${path} did not render .signin-logo and .dw-panel.signin-panel`);
  if (Math.abs(box.cardLeft - box.cardRight) > 4) {
    fail(`${path} auth card is not centred: left ${box.cardLeft.toFixed(1)}, right ${box.cardRight.toFixed(1)}`);
  }
  if (Math.abs(box.logoCenter - box.cardCenter) > 4) {
    fail(
      `${path} logo is not centred over the card: logo ${box.logoCenter.toFixed(1)}, card ${box.cardCenter.toFixed(1)}`,
    );
  }
}

export const flow: Flow = {
  order: 68,
  async run(page, { browser, origin, step }) {
    const serverPath = await ownServerPath(page, origin);
    const serverId = serverPath.split("/").at(-1) ?? "";
    const services = await page.evaluate(
      async () =>
        (
          (await (await fetch("/v1/services")).json()) as {
            services?: { id: string; resource?: { name?: string; scope?: string } }[];
          }
        ).services ?? [],
    );
    const app = services[0];

    // G7: Sign-in, already-claimed, recover and invite share the centred auth card layout.
    step("audit-balance G7: auth screens share the centred sign-in card layout");
    const anon = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    try {
      const authPage = await anon.newPage();
      await assertCentredAuthCard(authPage, origin, "/sign-in", /Sign in to Dockwell/);
      await assertCentredAuthCard(authPage, origin, "/claim", /This install already has an owner/);
      await assertCentredAuthCard(authPage, origin, "/recover", /This sign-in link didn't work/);
      await assertCentredAuthCard(authPage, origin, "/invite", /This page needs the whole link from your invite/);
    } finally {
      await anon.close();
    }

    const probe = await page.context().newPage();
    const tempDir = mkdtempSync(join(tmpdir(), "dockwell-g8-"));
    const nested = join(tempDir, "srv", "shop");
    mkdirSync(nested, { recursive: true });
    writeFileSync(join(nested, "README.md"), "hello\n");
    writeFileSync(join(nested, "nginx.conf"), "server {}\n");

    try {
      await atWidth(probe, { width: 390, height: 844 });

      // G6: App page on a phone: sticky Open bar on Overview only; Open moves to header menu on other tabs.
      step("audit-balance G6: app sticky Open bar shows on Overview only on a phone");
      const envId = app?.resource?.scope || "env_g6";
      const appId = app?.id || "svc_g6";
      const appName = app?.resource?.name || "shop";
      if (!app?.id) {
        const svc = concat(
          bytes(1, appId),
          bytes(2, concat(bytes(1, "service"), bytes(2, envId), bytes(3, appName))),
          number(3, 1),
          bytes(5, bytes(1, bytes(1, "nginx:1.27"))),
          bytes(6, concat(bytes(1, serverId), bytes(2, "web-1"), number(3, 2))),
        );
        await probe.route(/\/dockwell\.v1\.ServiceService\/ListServices(?:\?|$)/, (route) =>
          route.fulfill({ contentType: "application/proto", body: bytes(1, svc) }),
        );
        await probe.route(/\/dockwell\.v1\.ServiceService\/ListServiceRevisions(?:\?|$)/, (route) =>
          route.fulfill({ contentType: "application/proto", body: Buffer.alloc(0) }),
        );
      }
      await probe.route(/\/dockwell\.v1\.DomainService\/ListDomains(?:\?|$)/, (route) => {
        const routeMsg = concat(
          bytes(1, "rt_g6"),
          bytes(2, "shop-example-com"),
          bytes(4, appName),
          number(5, 80),
          bytes(6, "https://shop.example.com"),
        );
        const statusMsg = concat(bytes(1, "shop.example.com"), bytes(2, number(1, 2))); // CERTIFICATE_STATE_ISSUED
        const domainMsg = concat(
          bytes(1, "shop.example.com"),
          bytes(2, envId),
          bytes(3, "https://shop.example.com"),
          bytes(4, routeMsg),
          bytes(5, concat(bytes(1, serverId), bytes(2, "web-1"), bytes(3, statusMsg))),
        );
        return route.fulfill({ contentType: "application/proto", body: bytes(1, domainMsg) });
      });
      await probe.goto(`${origin}/apps/${appId}`);
      await probe.getByRole("heading", { level: 1 }).waitFor();
      const bar = probe.locator(".app-actionbar");
      await bar.waitFor();
      const openInBar = bar.getByRole("link", { name: "Open" });
      await openInBar.waitFor();

      // Deployments tab: no sticky bar, Open is in the header menu.
      await probe.goto(`${origin}/apps/${appId}/deployments`);
      await probe.getByRole("heading", { level: 2, name: "Deployments" }).waitFor();
      if ((await bar.count()) !== 0) {
        fail("Deployments tab on phone still renders .app-actionbar");
      }
      await probe.getByRole("button", { name: /Actions for / }).click();
      await probe.getByRole("menuitem", { name: "Open" }).waitFor();
      await probe.keyboard.press("Escape");

      // Environment tab: no sticky bar, Open is in the header menu.
      await probe.goto(`${origin}/apps/${appId}/environment`);
      await probe.locator(".app-page").waitFor();
      if ((await bar.count()) !== 0) {
        fail("Environment tab on phone still renders .app-actionbar");
      }
      await probe.getByRole("button", { name: /Actions for / }).click();
      await probe.getByRole("menuitem", { name: "Open" }).waitFor();
      await probe.keyboard.press("Escape");
      await probe.unroute(/\/dockwell\.v1\.DomainService\/ListDomains(?:\?|$)/);
      if (!app?.id) {
        await probe.unroute(/\/dockwell\.v1\.ServiceService\/ListServices(?:\?|$)/);
        await probe.unroute(/\/dockwell\.v1\.ServiceService\/ListServiceRevisions(?:\?|$)/);
      }

      // G8: Files on a phone: collapsed breadcrumb with menu + Copy path, uncut Common places, 44 px select targets.
      step(
        "audit-balance G8: Files on a phone collapses breadcrumb, wraps Common places, and has 44 px select targets",
      );
      await probe.goto(`${origin}${serverPath}/files?path=${encodeURIComponent(nested)}`);
      await probe.getByText("README.md", { exact: true }).waitFor();
      const crumbMenu = probe.getByRole("button", { name: "Parent folders and path" });
      await crumbMenu.waitFor();
      // Copy path lives inside the breadcrumb menu on phone, not as a separate button beside the breadcrumb.
      if ((await probe.locator(".files-where button[aria-label^='Copy path']").count()) !== 0) {
        fail("Files on phone still renders standalone Copy path button outside the breadcrumb menu");
      }
      await crumbMenu.click();
      await probe.getByRole("menuitem", { name: "Copy path", exact: true }).waitFor();
      await probe.getByRole("menuitem", { name: "/", exact: true }).waitFor();
      await probe.keyboard.press("Escape");

      // Common places must not cut off horizontally.
      const placesClip = await probe.evaluate(() => {
        const nav = document.querySelector(".files-places nav");
        if (!nav) return "missing .files-places nav";
        const navRect = nav.getBoundingClientRect();
        for (const btn of nav.querySelectorAll("a, button")) {
          const r = btn.getBoundingClientRect();
          if (r.right > navRect.right + 1) {
            return `${btn.textContent?.trim()} extends ${Math.round(r.right - navRect.right)} px past .files-places nav`;
          }
        }
        return null;
      });
      if (placesClip) fail(`Common places cut off on phone: ${placesClip}`);

      // Tapping the leading 44 px select target selects README.md without opening it.
      const selectReadme = probe.getByLabel("Select README.md");
      await selectReadme.locator("..").click();
      if (!(await selectReadme.isChecked())) fail("Clicking row leading select target did not check README.md");

      const fileTargetIssues = await checkTouchTargets(probe);
      const smallFiles = fileTargetIssues.filter(
        (i) => i.detail.includes("Select") || i.detail.includes("files-crumb"),
      );
      if (smallFiles.length > 0) {
        fail(`Files phone tap targets under 44 px: ${smallFiles.map((i) => i.detail).join("; ")}`);
      }

      // G9: Phone tap targets >= 44 px on Backups (Test restore / Test again), System log service select, and Profile theme segments.
      step("audit-balance G9: phone tap targets >= 44 px on Backups, System log, and Profile");

      // 1. Backups with a done backup (Test restore) and a drilled backup (Test again).
      const nowSec = Math.floor(Date.now() / 1000);
      const doneBackup = concat(
        bytes(1, "bkp_g9_1"),
        bytes(2, app?.resource?.scope ?? "env_1"),
        bytes(3, "data"),
        bytes(5, serverId),
        bytes(6, "web-1"),
        number(7, 2), // DONE
        number(8, 2), // DUMP
        bytes(9, "PostgreSQL"),
        number(10, 71),
        bytes(12, number(1, nowSec - 600)),
        bytes(13, number(1, nowSec - 598)),
        number(22, 1), // on_server
      );
      const drilledBackup = concat(
        bytes(1, "bkp_g9_2"),
        bytes(2, app?.resource?.scope ?? "env_1"),
        bytes(3, "uploads"),
        bytes(5, serverId),
        bytes(6, "web-1"),
        number(7, 2), // DONE
        number(8, 1), // FILES
        number(10, 512),
        bytes(12, number(1, nowSec - 1200)),
        bytes(13, number(1, nowSec - 1195)),
        number(22, 1), // on_server
        bytes(26, concat(bytes(1, "drl_g9_2"), number(2, 2), bytes(9, number(1, nowSec - 300)))), // DRILL_RESULT_PASSED
      );
      await probe.route(/\/dockwell\.v1\.BackupService\/ListBackups(?:\?|$)/, (route) =>
        route.fulfill({
          contentType: "application/proto",
          body: concat(bytes(1, doneBackup), bytes(1, drilledBackup)),
        }),
      );
      await probe.goto(`${origin}/backups`);
      await probe.getByRole("button", { name: "Test restore" }).waitFor();
      await probe.getByRole("button", { name: "Test again" }).waitFor();
      const backupIssues = await checkTouchTargets(probe);
      const smallBackups = backupIssues.filter(
        (i) => i.detail.includes("Test restore") || i.detail.includes("Test again"),
      );
      if (smallBackups.length > 0) {
        fail(`Backups phone tap targets under 44 px: ${smallBackups.map((i) => i.detail).join("; ")}`);
      }
      await probe.unroute(/\/dockwell\.v1\.BackupService\/ListBackups(?:\?|$)/);

      // 2. System log service select.
      await probe.goto(`${origin}${serverPath}/log`);
      await probe.locator(".syslog-unit select").waitFor();
      const syslogIssues = await checkTouchTargets(probe);
      const smallSyslog = syslogIssues.filter((i) => i.detail.includes("select"));
      if (smallSyslog.length > 0) {
        fail(`System log phone select tap target under 44 px: ${smallSyslog.map((i) => i.detail).join("; ")}`);
      }

      // 3. Profile theme segments.
      await probe.goto(`${origin}/profile`);
      await probe.getByRole("radio", { name: "System" }).waitFor();
      const profileIssues = await checkTouchTargets(probe);
      const smallProfile = profileIssues.filter(
        (i) => i.detail.includes("System") || i.detail.includes("Light") || i.detail.includes("Dark"),
      );
      if (smallProfile.length > 0) {
        fail(`Profile theme phone tap targets under 44 px: ${smallProfile.map((i) => i.detail).join("; ")}`);
      }
    } finally {
      await probe.close();
      rmSync(tempDir, { recursive: true, force: true });
    }
  },
};
