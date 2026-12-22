// SPDX-License-Identifier: AGPL-3.0-only

import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { atWidth, onTop } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

async function applyAndKeep(
  page: Page,
  options: { confirm?: boolean; action?: RegExp; pending?: () => Promise<void> } = {},
) {
  const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
  if (options.confirm) {
    const code = await plan.locator("#plan-confirm-why code").innerText();
    await plan.getByRole("textbox", { name: /to apply it/ }).fill(code);
  }
  await plan.getByRole("button", { name: options.action ?? /Apply plan/ }).click();
  const keep = page.getByRole("button", { name: "Keep the change" });
  await keep.waitFor({ timeout: 30_000 });
  await options.pending?.();
  await keep.click();
  await keep.waitFor({ state: "detached", timeout: 15_000 });
  await page
    .getByRole("button", { name: /^(Done|Close)$/ })
    .first()
    .click();
}

export const flow: Flow = {
  order: 1115,
  shard: 2,
  async run(page, { origin, step, shoot }) {
    const path = await ownServerPath(page, origin);
    await page.goto(`${origin}${path}/firewall`);
    const rules = page.getByRole("region", { name: "Dockwell's rules" });
    step("a firewall rule can cover every port, then change in place");
    await rules.getByRole("button", { name: "Add a rule" }).click();
    const add = page.getByRole("dialog", { name: "Add a firewall rule" });
    await add.getByLabel("From").fill("198.51.100.29");
    await add.getByPlaceholder("Office VPN").fill("Firewall fixture");
    await add.getByRole("button", { name: "Review plan" }).click();
    await applyAndKeep(page, { pending: () => shoot(page, "firewall-handy-keep") });
    const address = rules.getByRole("row", { name: /198\.51\.100\.29/ });
    await address.getByText("All ports", { exact: true }).waitFor();
    await address.getByRole("button", { name: "Edit the rule allow-address" }).click();
    const edit = page.getByRole("dialog", { name: "Edit the rule allow-address" });
    await edit.getByLabel("Port").fill("8196");
    await edit.getByPlaceholder("Office VPN").clear();
    await edit.getByRole("button", { name: "Review plan" }).click();
    await applyAndKeep(page, { confirm: true });
    await address.getByText("8196/tcp", { exact: true }).waitFor();
    await address.getByText("Firewall fixture").waitFor({ state: "detached" });

    step("export and import keep the rules in one reviewed file");
    const downloaded = page.waitForEvent("download");
    await rules.getByRole("button", { name: "Export", exact: true }).click();
    const exportFile = await downloaded;
    if (exportFile.suggestedFilename() !== "dockwell-firewall-rules.json") throw new Error("No firewall rule export");
    const file = rules.locator('input[type="file"]');
    await file.setInputFiles({
      name: "reserved-firewall.json",
      mimeType: "application/json",
      buffer: Buffer.from(
        JSON.stringify({ version: 1, rules: [{ name: "external-zzz-allow", rule: { port: 8197 } }] }),
      ),
    });
    await rules.getByText(/The name external-zzz-allow is reserved for database external access/).waitFor();
    if (await page.getByRole("dialog", { name: "Review plan" }).count()) {
      throw new Error("A file with a reserved name reached the plan");
    }
    await file.setInputFiles({
      name: "firewall.json",
      mimeType: "application/json",
      buffer: Buffer.from(
        JSON.stringify({
          version: 1,
          rules: [{ name: "fixture-import", rule: { port: 8197, comment: "Imported rule" } }],
        }),
      ),
    });
    const imported = rules.getByRole("row", { name: /8197\/tcp/ });
    if (await imported.count()) throw new Error("The import ran before the plan was applied");
    await applyAndKeep(page);
    await imported.waitFor();

    await shoot(page, "firewall-handy-rules");
    await atWidth(page, { width: 390, height: 844 });
    await rules.scrollIntoViewIfNeeded();
    if (await page.evaluate(() => document.documentElement.scrollWidth > 390)) {
      throw new Error("Firewall actions overflow on a phone");
    }
    step("out-of-date kept-open ports and Update the rule fit phone and desktop widths");
    const fwRead = /\/dockwell\.v1\.FirewallService\/GetServerFirewall(\?|$)/;
    const staleRule = Buffer.concat([
      bytes(1, "deny-address"),
      bytes(
        2,
        Buffer.concat([
          number(1, 2),
          bytes(4, "198.51.100.23/32"),
          bytes(5, "Blocked scanner"),
          number(7, 443),
          number(7, 8443),
        ]),
      ),
      number(3, 443),
      number(3, 8443),
      number(4, 1),
      number(5, 443),
    ]);
    const allowRule = Buffer.concat([
      bytes(1, "allow-443"),
      bytes(
        2,
        Buffer.concat([
          number(1, 1),
          number(2, 1),
          number(3, 443),
          bytes(5, "https://status.example.com/incidents/2026-12-scanner-block-tracking-ticket-1121"),
        ]),
      ),
    ]);
    const staleResponse = bytes(1, bytes(7, Buffer.concat([bytes(2, allowRule), bytes(2, staleRule)])));
    const staleHandler = (route: Parameters<Parameters<Page["route"]>[1]>[0]) =>
      route.fulfill({ status: 200, contentType: "application/proto", body: staleResponse });
    await page.route(fwRead, staleHandler);
    try {
      await page.reload();
      const staleRow = rules.getByRole("row", { name: /198\.51\.100\.23/ });
      await staleRow.getByText("Deny", { exact: true }).waitFor();
      await staleRow.getByText("All ports", { exact: true }).waitFor();
      await staleRow.getByText(/Kept-open ports out of date: 443\/tcp now, was 443\/tcp, 8443\/tcp/).waitFor();
      const updateBtn = staleRow.getByRole("button", { name: "Update the rule deny-address" });
      await updateBtn.waitFor();
      const btnBox = await updateBtn.boundingBox();
      if (!btnBox || btnBox.height < 44 || btnBox.width < 44) {
        throw new Error(`Update the rule target too small on phone: ${JSON.stringify(btnBox)}`);
      }
      const menuBtn = staleRow.getByRole("button", { name: "Actions for deny-address" });
      const menuBox = await menuBtn.boundingBox();
      if (!menuBox || menuBox.height < 44 || menuBox.width < 44) {
        throw new Error(`Row menu trigger too small on phone: ${JSON.stringify(menuBox)}`);
      }
      await menuBtn.click();
      const menuItem = page.getByRole("menuitem", { name: "Update the rule" });
      await menuItem.waitFor();
      const itemBox = await menuItem.boundingBox();
      if (!itemBox || itemBox.height < 44) {
        throw new Error(`Update the rule menu item too small on phone: ${JSON.stringify(itemBox)}`);
      }
      await page.keyboard.press("Escape");
      if (await page.evaluate(() => document.documentElement.scrollWidth > 390)) {
        throw new Error("Out-of-date firewall rule overflows on a phone");
      }
      for (const width of [1024, 1280, 1440]) {
        await atWidth(page, { width, height: 900 });
        await staleRow.getByRole("button", { name: "Update the rule deny-address" }).waitFor();
        const overflow = await rules.locator(".dw-table-wrap").evaluate((el) => ({
          scroll: el.scrollWidth,
          client: el.clientWidth,
        }));
        if (overflow.scroll > overflow.client) {
          throw new Error(
            `Dockwell's rules table overflows its card at ${width} px: ${overflow.scroll} > ${overflow.client}`,
          );
        }
        const noteWrap = await staleRow.locator("td.firewall-note-cell").evaluate((cell) => {
          const text = cell.firstChild;
          if (!text || text.nodeType !== Node.TEXT_NODE) return { lines: 99, split: true };
          const value = text.textContent ?? "";
          const range = document.createRange();
          range.selectNodeContents(text);
          const lines = new Set([...range.getClientRects()].map((r) => Math.round(r.top))).size;
          let split = false;
          for (const word of ["Blocked", "scanner"]) {
            const start = value.indexOf(word);
            if (start < 0) continue;
            range.setStart(text, start);
            range.setEnd(text, start + word.length);
            if (new Set([...range.getClientRects()].map((r) => Math.round(r.top))).size > 1) split = true;
          }
          return { lines, split };
        });
        if (noteWrap.lines > 2 || noteWrap.split) {
          throw new Error(`Short firewall note broke badly at ${width} px: ${JSON.stringify(noteWrap)}`);
        }
      }
    } finally {
      await page.unroute(fwRead, staleHandler);
    }
    await atWidth(page, { width: 1440, height: 900 });
    await page.reload();
    await address.waitFor();
    await imported.waitFor();

    step("two selected firewall rules are removed in one plan and one Keep");
    await rules.getByRole("checkbox", { name: "Select the rule allow-address" }).check();
    await rules.getByRole("checkbox", { name: "Select the rule fixture-import" }).check();
    await rules.getByRole("button", { name: "Remove selected (2)" }).click();
    await applyAndKeep(page, { action: /^Delete 2 resources/ });
    await address.waitFor({ state: "detached" });
    await imported.waitFor({ state: "detached" });

    step("unban acts on the selected fail2ban address without a passkey");
    const fails = page.getByRole("region", { name: "Fail2ban" });
    const banned = fails.getByRole("listitem").filter({ hasText: "198.51.100.77" });
    await banned.getByRole("button", { name: "Unban" }).click();
    const review = page.getByRole("dialog", { name: "Unban an address" });
    await review.getByText(/Unban 198\.51\.100\.77 in the sshd jail/).waitFor();
    const done = page.waitForResponse(
      (response) => response.url().includes("/dockwell.v1.FirewallService/SetFail2banAddressBan") && response.ok(),
    );
    await review.getByRole("button", { name: "Unban", exact: true }).click();
    await done;
    await banned.waitFor({ state: "detached" });
    step("fail2ban reviews a manual ban and binds the passkey to the chosen jail and address");
    await fails.getByRole("button", { name: "Ban an address" }).click();
    const ban = page.getByRole("dialog", { name: "Ban an address" });
    await ban.getByLabel("IP address").fill("198.51.100.89");
    await ban.getByRole("button", { name: "Review plan" }).click();
    await ban.getByText(/Ban 198\.51\.100\.89 in the sshd jail/).waitFor();
    await ban.getByRole("button", { name: "Ban address", exact: true }).click();
    await fails.getByText("198.51.100.89", { exact: true }).waitFor();
    await shoot(page, "firewall-handy-fail2ban");

    const applyJail = async () => {
      const dialog = onTop(page.getByRole("dialog", { name: "Review plan" }));
      await dialog.getByRole("button", { name: /Apply plan/ }).click();
      await page
        .getByRole("button", { name: /^(Done|Close)$/ })
        .first()
        .click({ timeout: 30_000 });
    };
    step("a managed jail can stop and start without losing its settings");
    const managed = fails.getByText("Dockwell writes this jail.");
    if (!(await managed.count())) {
      await fails.getByRole("button", { name: "Edit the sshd jail" }).click();
      await page
        .getByRole("dialog", { name: /^(The sshd jail|Protect SSH)$/ })
        .getByRole("button", { name: "Review plan" })
        .click();
      await applyJail();
      await managed.waitFor();
    }
    await fails.getByRole("button", { name: "Stop jail", exact: true }).click();
    await applyJail();
    const start = fails.getByRole("button", { name: "Start jail", exact: true });
    await start.waitFor();
    await start.click();
    await applyJail();
    await fails.getByRole("button", { name: "Stop jail", exact: true }).waitFor();
  },
};
