// SPDX-License-Identifier: AGPL-3.0-only

// Hetzner DNS (ADR 0136) through Hetzner's stand-in beside the fake engine:
// refuses a Read-only token with its Hetzner Console fix, connects a Read & Write
// token for example.com, asks which provider to use when both Cloudflare and
// Hetzner hold example.com, and removes Hetzner DNS cleanly afterward.

import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";

function fail(message: string): never {
  throw new Error(message);
}

const TOKEN = "e2e-hetzner-token";
const RO_TOKEN = "e2e-hetzner-ro-token";

export const flow: Flow = {
  // Runs after Cloudflare DNS providers and publish-domain-flow.
  order: 99.8,
  run: async (page, { origin, step, shoot }) => {
    if (!process.env["DOCKWELL_TEST_HETZNER"]) {
      step("Hetzner DNS: there's no stand-in for Hetzner here, so skipping");
      return;
    }

    step("Hetzner DNS: connect from Hetzner Cloud card, check read-only refusal and save");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "DNS and proxies" });
    await section.waitFor({ timeout: 20_000 });
    const hzCloud = section.getByRole("article", { name: "Hetzner Cloud" });
    await hzCloud.getByRole("button", { name: "Connect DNS" }).click();

    const sheet = page.getByRole("dialog", { name: "Connect Hetzner DNS" });
    await sheet.waitFor();
    const review = sheet.getByRole("button", { name: "Review plan" });

    // Read-only token is refused with a fix link.
    await sheet.getByLabel("API token").fill(RO_TOKEN);
    await sheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
    await sheet.getByRole("checkbox", { name: "example.com" }).check();
    await sheet.getByText("Can't write DNS").waitFor({ timeout: 30_000 });
    await sheet.getByRole("link", { name: "Fix token rights at Hetzner" }).waitFor();
    if (!(await review.isDisabled())) fail("a read-only Hetzner token enabled Review plan");

    // Read & Write token writes and cleans up the probe TXT.
    await sheet.getByLabel("API token").fill(TOKEN);
    await sheet.getByText("Can write DNS for example.com").waitFor({ timeout: 30_000 });
    await shoot(page, "hetzner-dns-sheet");
    await review.click();
    const plan = page.locator(".plan-sheet");
    const apply = plan.getByRole("button", { name: /Apply plan/ });
    await apply.waitFor({ timeout: 15_000 });
    if ((await plan.innerText()).includes(TOKEN)) fail("the Hetzner DNS plan shows its token");
    await apply.click();
    await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
    await plan.getByRole("button", { name: "Done" }).click();

    const hzDns = section.getByRole("article", { name: "Hetzner DNS" });
    await hzDns.getByText("Connected").waitFor({ timeout: 15_000 });
    await hzDns.getByText("example.com").waitFor();
    if ((await page.locator("body").innerText()).includes(TOKEN)) fail("the page shows the Hetzner DNS token");
    await shoot(page, "hetzner-dns-connected");

    step("Hetzner DNS: two providers holding example.com ask which one to use");
    await page.goto(`${origin}/websites`);
    await page.getByRole("link", { name: "New website" }).click();
    const siteSheet = page.getByRole("dialog", { name: "New website" });
    await siteSheet.waitFor();
    await siteSheet.getByRole("textbox", { name: "Subdomain" }).fill("hz-check");
    await siteSheet.getByText(/More than one DNS provider holds example\.com/).waitFor({ timeout: 30_000 });
    await siteSheet.getByRole("button", { name: "Use Hetzner DNS (hetzner)" }).click();
    await siteSheet.getByText("Free in Dockwell and at Hetzner").waitFor({ timeout: 30_000 });
    await shoot(page, "hetzner-dns-ambiguous-picked");
    await siteSheet.getByRole("button", { name: "Cancel" }).click();

    step("Hetzner DNS: remove Hetzner DNS cleanly");
    await page.goto(`${origin}/settings/integrations`);
    const cardAgain = page
      .getByRole("region", { name: "DNS and proxies" })
      .getByRole("article", { name: "Hetzner DNS" });
    await cardAgain.getByRole("button", { name: "Manage" }).click();
    const manageSheet = page.getByRole("dialog", { name: "DNS provider hetzner" });
    await manageSheet.getByRole("button", { name: "Remove" }).click();
    await apply.waitFor({ timeout: 15_000 });
    await apply.click();
    await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
    await plan.getByRole("button", { name: "Done" }).click();
  },
};
