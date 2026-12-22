// SPDX-License-Identifier: AGPL-3.0-only

// End-to-end verification for audit group G (#1073):
// - G6 + M3: on a phone, an app's sticky Open bar shows on Overview only and moves into the header menu on other tabs;
//            with a bottom safe-area inset, the Environment save bar clears the tab bar and home indicator.
// - G7 + M2 + M5: sign-in, already-claimed /claim, /recover, /invite (with no Sign in button), and AuthGate error
//            screens share the centred sign-in card layout.
// - G8 + H1 + L7: Files on a phone collapses deep breadcrumbs to … / parent / leaf with Copy path only in its menu,
//            handles long English and Chinese folder names (>= 30 chars) at 390 px with zero horizontal overflow
//            and >= 100 px for the leaf, keeps Common places uncut, and gives each row a 44 px leading select target.
// - G9 + M4: every interactive control reported by checkTouchTargets on Files, Backups, System log, and Profile
//            meets 44 px on phones (including Files breadcrumbs and Profile's Manage link).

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

/**
 * Verifies every required selector is present and visible, then fails on any tap-target or overlap issue
 * reported by checkTouchTargets() except entries matching an explicitly documented allow-list.
 */
async function assertPhoneTapTargets(
  page: Page,
  screen: string,
  requiredSelectors: readonly string[],
  allow: readonly { pattern: RegExp; reason: string }[] = [],
) {
  for (const selector of requiredSelectors) {
    const locator = page.locator(selector);
    const count = await locator.count();
    if (count === 0) fail(`${screen}: expected interactive selector ${selector} is missing`);
    let anyVisible = false;
    for (let i = 0; i < count; i++) {
      if (await locator.nth(i).isVisible()) {
        anyVisible = true;
        break;
      }
    }
    if (!anyVisible) fail(`${screen}: expected interactive selector ${selector} is not visible`);
  }
  const issues = (await checkTouchTargets(page)).filter(
    (issue) => !allow.some((entry) => entry.pattern.test(issue.detail)),
  );
  if (issues.length > 0) {
    fail(`${screen} phone tap targets under 44 px: ${issues.map((i) => `${i.kind}: ${i.detail}`).join("; ")}`);
  }
}

export const flow: Flow = {
  order: 68,
  shard: 3,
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

    // G7 + M2 + M5: Sign-in, already-claimed, recover, invite (no Sign in button), and AuthGate error card.
    step("audit-balance G7: auth screens and AuthGate errors share the centred sign-in card layout");
    const anon = await browser.newContext({ viewport: { width: 1440, height: 900 } });
    try {
      const authPage = await anon.newPage();
      await assertCentredAuthCard(authPage, origin, "/sign-in", /Sign in to Dockwell/);
      await assertCentredAuthCard(authPage, origin, "/claim", /This install already has an owner/);
      await assertCentredAuthCard(authPage, origin, "/recover", /This sign-in link didn't work/);
      await assertCentredAuthCard(authPage, origin, "/invite", /This page needs the whole link from your invite/);
      if ((await authPage.getByRole("button", { name: "Sign in" }).count()) !== 0) {
        fail("/invite error screen must not render a Sign in button");
      }

      // AuthGate unreachable state renders inside the same centred auth card.
      await authPage.route(/\/dockwell\.v1\.AuthService\/GetAuthState(?:\?|$)/, (route) =>
        route.abort("connectionrefused"),
      );
      await assertCentredAuthCard(authPage, origin, "/", /Can't reach the control plane/);
      await authPage.unroute(/\/dockwell\.v1\.AuthService\/GetAuthState(?:\?|$)/);
    } finally {
      await anon.close();
    }

    const probe = await page.context().newPage();
    const tempDir = mkdtempSync(join(tmpdir(), "dockwell-g8-"));
    const nested = join(tempDir, "srv", "shop");
    const longEn = join(
      tempDir,
      "a-rather-long-folder-name-for-customer-uploads",
      "another-quite-long-subfolder-name-2026",
    );
    const longZh = join(
      tempDir,
      "客户上传文件存储目录测试名称非常长用于验证溢出情况测试文本",
      "子目录名称同样非常长用于验证移动端面包屑截断效果测试文本",
    );
    for (const dir of [nested, longEn, longZh]) {
      mkdirSync(dir, { recursive: true });
      writeFileSync(join(dir, "README.md"), "hello\n");
      writeFileSync(join(dir, "nginx.conf"), "server {}\n");
    }

    try {
      await atWidth(probe, { width: 390, height: 844 });

      // G6 + M3: App page on a phone: sticky Open bar on Overview only; Environment save bar clears tab bar + safe area.
      step("audit-balance G6 + M3: app sticky Open bar on Overview only and Environment save bar clears safe area");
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
        await probe.route(/\/dockwell\.v1\.VariableService\/ListVariables(?:\?|$)/, (route) =>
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

      // Environment tab: no sticky Open bar, Open is in the header menu, and dirty save bar clears tab bar + safe area.
      await probe.goto(`${origin}/apps/${appId}/environment`);
      await probe.locator(".app-page").waitFor();
      if ((await bar.count()) !== 0) {
        fail("Environment tab on phone still renders .app-actionbar");
      }
      await probe.getByRole("button", { name: /Actions for / }).click();
      await probe.getByRole("menuitem", { name: "Open" }).waitFor();
      await probe.keyboard.press("Escape");

      const cdp = await probe.context().newCDPSession(probe);
      try {
        await cdp.send("Emulation.setSafeAreaInsetsOverride", { insets: { bottom: 34 } });
        await probe.getByLabel("Key", { exact: true }).fill("SAFE_AREA_TEST");
        await probe.getByLabel("Value", { exact: true }).fill("1");
        await probe.getByRole("button", { name: "Add", exact: true }).click();
        await probe.locator(".app-env-bar").waitFor();
        const clearance = await probe.evaluate(() => {
          const tabbar = document.querySelector(".tabbar")?.getBoundingClientRect();
          const saveBar = document.querySelector(".app-env-bar")?.getBoundingClientRect();
          if (!tabbar || !saveBar) return null;
          return {
            tabbarHeight: tabbar.height,
            tabbarTop: tabbar.top,
            saveBarBottom: saveBar.bottom,
          };
        });
        if (!clearance) fail("missing .tabbar or .app-env-bar while testing safe-area clearance");
        if (clearance.tabbarHeight < 90) {
          fail(
            `expected .tabbar height >= 90 px with 34 px bottom safe area, got ${clearance.tabbarHeight.toFixed(1)}`,
          );
        }
        if (clearance.saveBarBottom > clearance.tabbarTop + 1) {
          fail(
            `.app-env-bar overlaps .tabbar with 34 px safe area: saveBarBottom=${clearance.saveBarBottom.toFixed(1)}, tabbarTop=${clearance.tabbarTop.toFixed(1)}`,
          );
        }
        await probe.getByRole("button", { name: "Discard" }).click();
      } finally {
        await cdp.send("Emulation.setSafeAreaInsetsOverride", { insets: { bottom: 0 } }).catch(() => {});
        await cdp.detach().catch(() => {});
      }

      await probe.unroute(/\/dockwell\.v1\.DomainService\/ListDomains(?:\?|$)/);
      if (!app?.id) {
        await probe.unroute(/\/dockwell\.v1\.ServiceService\/ListServices(?:\?|$)/);
        await probe.unroute(/\/dockwell\.v1\.ServiceService\/ListServiceRevisions(?:\?|$)/);
        await probe.unroute(/\/dockwell\.v1\.VariableService\/ListVariables(?:\?|$)/);
      }

      // G8 + H1 + L7: Files on a phone: collapsed breadcrumb, long EN & ZH paths with zero overflow, uncut Common places, 44 px targets.
      step(
        "audit-balance G8 + H1: Files on a phone fits long EN/ZH breadcrumbs, wraps Common places, and passes all tap targets",
      );
      await probe.goto(`${origin}${serverPath}/files?path=${encodeURIComponent(nested)}`);
      await probe.getByText("README.md", { exact: true }).waitFor();
      const crumbMenu = probe.getByRole("button", { name: "Parent folders and path" });
      await crumbMenu.waitFor();
      // Copy path lives inside the breadcrumb menu on deep phone paths, not beside it or duplicated in Folder actions.
      if ((await probe.locator(".files-where button[aria-label^='Copy path']").count()) !== 0) {
        fail("Files on phone still renders standalone Copy path button outside the breadcrumb menu");
      }
      await probe.getByRole("button", { name: "Folder actions" }).click();
      if ((await probe.getByRole("menuitem", { name: "Copy path", exact: true }).count()) !== 0) {
        fail("Files on phone duplicates Copy path inside Folder actions when breadcrumb menu already offers it");
      }
      await probe.keyboard.press("Escape");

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

      await assertPhoneTapTargets(probe, "Files", [
        ".files-crumb-menu-btn",
        ".files-crumb.is-parent .dw-btn",
        "input.files-checkbox",
      ]);

      // H1: Long English and Chinese folder names (>= 30 chars) must never overflow 390 px and must keep leaf >= 100 px.
      for (const [label, dir] of [
        ["long English folder names", longEn],
        ["long Chinese folder names", longZh],
      ] as const) {
        await probe.goto(`${origin}${serverPath}/files?path=${encodeURIComponent(dir)}`);
        await probe.getByText("README.md", { exact: true }).waitFor();
        const metrics = await probe.evaluate(() => {
          const parentBtn = document.querySelector(".files-crumb.is-parent .dw-btn")?.getBoundingClientRect();
          const parentLabel = document.querySelector(".files-crumb.is-parent .files-crumb-label");
          const leaf = document.querySelector(".files-crumb-here")?.getBoundingClientRect();
          return {
            scrollWidth: document.documentElement.scrollWidth,
            innerWidth: window.innerWidth,
            parentRight: parentBtn?.right ?? -1,
            parentTruncated: parentLabel ? parentLabel.scrollWidth > parentLabel.clientWidth : false,
            leafWidth: leaf?.width ?? 0,
            leafRight: leaf?.right ?? -1,
          };
        });
        if (metrics.scrollWidth > metrics.innerWidth) {
          fail(
            `Files (${label}) overflows horizontally at 390 px: scrollWidth=${metrics.scrollWidth}, innerWidth=${metrics.innerWidth}`,
          );
        }
        if (!metrics.parentTruncated) {
          fail(`Files (${label}) did not truncate the long parent folder breadcrumb with ellipsis`);
        }
        if (metrics.leafWidth < 100 || metrics.leafRight > metrics.innerWidth + 1) {
          fail(
            `Files (${label}) leaf breadcrumb width/bounds invalid: width=${metrics.leafWidth.toFixed(1)}, right=${metrics.leafRight.toFixed(1)}`,
          );
        }
        await assertPhoneTapTargets(probe, `Files (${label})`, [
          ".files-crumb-menu-btn",
          ".files-crumb.is-parent .dw-btn",
          "input.files-checkbox",
        ]);
      }

      // G9 + M4: Every phone tap target >= 44 px on Backups, System log, and Profile.
      step("audit-balance G9 + M4: phone tap targets >= 44 px on Backups, System log, and Profile");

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
      await assertPhoneTapTargets(probe, "Backups", [".backup-drill .backup-drill-action"]);
      await probe.unroute(/\/dockwell\.v1\.BackupService\/ListBackups(?:\?|$)/);

      // 2. System log service select.
      await probe.goto(`${origin}${serverPath}/log`);
      await probe.locator(".syslog-unit select").waitFor();
      await assertPhoneTapTargets(probe, "System log", [".syslog-unit select"]);

      // 3. Profile theme segments and API tokens Manage link.
      await probe.goto(`${origin}/profile`);
      await probe.getByRole("radio", { name: "System" }).waitFor();
      await assertPhoneTapTargets(probe, "Profile", [".profile-pref .dw-seg-item", ".cp-head-link"]);
    } finally {
      await probe.close();
      rmSync(tempDir, { recursive: true, force: true });
    }
  },
};
