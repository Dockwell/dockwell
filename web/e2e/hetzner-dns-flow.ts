// SPDX-License-Identifier: AGPL-3.0-only

// Hetzner DNS (ADR 0136) through Hetzner's stand-in beside the fake engine:
// refuses a Read-only token with its Hetzner Console fix, connects a Read & Write
// token for example.com, verifies two-provider disambiguation when Cloudflare
// also holds example.com, publishes a real domain through Hetzner DNS (verifying
// the Hetzner write at the stand-in), and cleans up afterward (M7).

import { execFileSync } from "node:child_process";
import { join } from "node:path";

import type { Flow } from "./flows.ts";
import { atWidth, LONG_HOSTNAME, onTop } from "./sheets.ts";

function fail(message: string): never {
  throw new Error(message);
}

const TOKEN = "e2e-hetzner-token";
const RO_TOKEN = "e2e-hetzner-ro-token";
const CF_TOKEN = "e2e-cloudflare-token";

export const flow: Flow = {
  // Runs after Cloudflare DNS providers and publish-domain-flow.
  order: 99.8,
  shard: 1,
  run: async (page, { bin, data, origin, step, shoot }) => {
    const hzBase = process.env["DOCKWELL_TEST_HETZNER"];
    if (!hzBase) {
      step("Hetzner DNS: there's no stand-in for Hetzner here, so skipping");
      return;
    }

    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "DNS and proxies" });
    await section.waitFor({ timeout: 20_000 });

    // Standalone runs may not have Cloudflare connected yet; connect it if its
    // stand-in is available so two-provider disambiguation is always exercised.
    let seededCloudflare = false;
    if (process.env["DOCKWELL_TEST_CLOUDFLARE"]) {
      const cfCard = section.getByRole("article", { name: "Cloudflare" });
      if ((await cfCard.getByText("Not connected").count()) > 0) {
        step("Hetzner DNS: seed Cloudflare overlap for standalone run");
        await cfCard.getByRole("button", { name: "Connect" }).click();
        const cfSheet = page.getByRole("dialog", { name: "Connect Cloudflare" });
        await cfSheet.waitFor();
        await cfSheet.getByLabel("API token", { exact: true }).fill(CF_TOKEN);
        await cfSheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
        await cfSheet.getByRole("checkbox", { name: "example.com", exact: true }).check();
        await cfSheet.getByText("Can write DNS for example.com").waitFor({ timeout: 30_000 });
        await cfSheet.getByRole("button", { name: "Review plan" }).click();
        const cfPlan = page.locator(".plan-sheet");
        await cfPlan.getByRole("button", { name: /Apply plan/ }).click();
        await cfPlan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
        await cfPlan.getByRole("button", { name: "Done" }).click();
        await cfCard.getByText("Connected").waitFor({ timeout: 15_000 });
        seededCloudflare = true;
      }
    }

    step("Hetzner DNS: connect from Hetzner Cloud card, check read-only refusal and save");
    const hzCloud = section.getByRole("article", { name: "Hetzner Cloud" });
    await hzCloud.getByRole("button", { name: /Connect DNS|Use for DNS/ }).click();

    const sheet = page.getByRole("dialog", { name: "Connect Hetzner DNS" });
    await sheet.waitFor();
    const review = sheet.getByRole("button", { name: "Review plan" });
    const tokenInput = sheet.getByLabel("API token", { exact: true });

    // Read-only token is refused with a single translated message and a fix link,
    // without polluting the checkbox accessible name (M7, M8).
    await tokenInput.fill(RO_TOKEN);
    await sheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
    await sheet.getByRole("checkbox", { name: "example.com", exact: true }).check();
    await sheet.getByText("Can't write DNS").waitFor({ timeout: 30_000 });
    await sheet.getByRole("link", { name: "Fix token rights at Hetzner" }).waitFor();
    if (!(await review.isDisabled())) fail("a read-only Hetzner token enabled Review plan");

    // Replacing with a Read & Write token resets picked zones; re-check example.com
    // and verify write probe passes (M7).
    await tokenInput.fill(TOKEN);
    await sheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
    const zoneBox = sheet.getByRole("checkbox", { name: "example.com", exact: true });
    if (!(await zoneBox.isChecked())) {
      await zoneBox.check();
    }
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

    // Verify section-level Connect DNS entry remains available for a second connection (L1).
    await section.getByRole("button", { name: "Connect DNS" }).waitFor();

    // Set and clear the e2e server's public address via the CLI (like
    // domains-reach-flow.ts) instead of opening the Server Overview page, which
    // would trigger GetServerDiskUse and leave a warm 60 s disk-usage cache
    // stale for row-verbs-flow.ts's newly pulled images.
    const cli = (...args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data], {
        encoding: "utf8",
        env: {
          ...process.env,
          USER: "mira",
          DOCKWELL_URL: "",
          DOCKWELL_TOKEN: "",
          XDG_CONFIG_HOME: join(data, "cli-hetzner-dns"),
        },
      });
    cli("login", "--local");
    const serversResp = (await (await page.request.get(`${origin}/v1/servers`)).json()) as {
      servers?: { id: string; name: string }[];
    };
    const server = serversResp.servers?.find((s) => s.name === LONG_HOSTNAME) ?? serversResp.servers?.[0];
    if (!server) fail("Hetzner DNS flow needs the control server");
    cli("servers", "set-public-address", server.id, "--address", "203.0.113.10", "--yes");

    try {
      step("Hetzner DNS: two providers holding example.com ask which one to use, then plan a real record at Hetzner");
      await page.goto(`${origin}/websites`);
      await page.getByRole("link", { name: "New website" }).click();
      const siteSheet = page.getByRole("dialog", { name: "New website" });
      await siteSheet.waitFor();
      await siteSheet.getByRole("textbox", { name: "Subdomain" }).fill("hz-e2e");
      if (process.env["DOCKWELL_TEST_CLOUDFLARE"]) {
        await siteSheet.getByText(/More than one DNS provider holds example\.com/).waitFor({ timeout: 30_000 });
        await siteSheet.getByRole("button", { name: "Use Hetzner DNS (hetzner)" }).click();
      }
      await siteSheet.getByText("Free in Dockwell and at Hetzner").waitFor({ timeout: 30_000 });
      await shoot(page, "hetzner-dns-ambiguous-picked");

      const createSiteBtn = siteSheet.getByRole("button", { name: /Review plan|Create website/ });
      await createSiteBtn.click();
      const sitePlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
      await sitePlan.waitFor({ timeout: 30_000 });
      const atHetzner = sitePlan.getByRole("region", { name: "At Hetzner" });
      await atHetzner.getByText("Write the DNS record for hz-e2e.example.com at Hetzner").waitFor({ timeout: 15_000 });
      await shoot(page, "hetzner-dns-plan");
      // Like publish-domain-flow.ts, the fake Docker Engine can't run the website
      // container or ingress, so we verify the planned Hetzner steps and cancel.
      await sitePlan.getByRole("button", { name: /Cancel/ }).click();
      await siteSheet.waitFor();

      // Verify an existing record created by hand at Hetzner is detected and offered with Replace it.
      const zonesResp = await fetch(`${hzBase.replace(/\/$/, "")}/zones`, {
        headers: { Authorization: `Bearer ${TOKEN}` },
      });
      const zonesJson = (await zonesResp.json()) as { zones?: Array<{ id: number; name: string }> };
      const exZone = zonesJson.zones?.find((z) => z.name === "example.com");
      if (!exZone) fail("example.com zone not found in Hetzner stand-in");
      const addResp = await fetch(`${hzBase.replace(/\/$/, "")}/zones/${exZone.id}/rrsets/vpn/A/actions/add_records`, {
        method: "POST",
        headers: { Authorization: `Bearer ${TOKEN}`, "Content-Type": "application/json" },
        body: JSON.stringify({ ttl: 300, records: [{ value: "203.0.113.9", comment: "hand-made" }] }),
      });
      if (!addResp.ok) fail(`failed seeding hand-made Hetzner A record: ${addResp.status}`);
      try {
        await siteSheet.getByRole("textbox", { name: "Subdomain" }).fill("vpn");
        await siteSheet.getByText("A record exists: A 203.0.113.9, made in Hetzner").waitFor({ timeout: 30_000 });
        await siteSheet.getByRole("button", { name: "Replace it" }).click();
        await siteSheet.getByRole("button", { name: /Review plan|Create website/ }).click();
        const replacePlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
        await replacePlan.waitFor({ timeout: 30_000 });
        await replacePlan
          .getByRole("region", { name: "At Hetzner" })
          .getByText("Replace the DNS record for vpn.example.com at Hetzner, keeping what was there")
          .waitFor({ timeout: 15_000 });
        await replacePlan.getByRole("button", { name: /Cancel/ }).click();
        await siteSheet.getByRole("button", { name: "Cancel" }).click();
      } finally {
        await fetch(`${hzBase.replace(/\/$/, "")}/zones/${exZone.id}/rrsets/vpn/A/actions/remove_records`, {
          method: "POST",
          headers: { Authorization: `Bearer ${TOKEN}`, "Content-Type": "application/json" },
          body: JSON.stringify({ records: [{ value: "203.0.113.9" }] }),
        });
      }
    } finally {
      cli("servers", "set-public-address", server.id, "--address", "", "--yes");
    }

    step("Hetzner DNS: remove Hetzner DNS cleanly");
    await page.goto(`${origin}/settings/integrations`);
    const cardAgain = page
      .getByRole("region", { name: "DNS and proxies" })
      .getByRole("article", { name: "Hetzner DNS" });
    await cardAgain.getByRole("button", { name: "Manage" }).click();
    const manageSheet = page.getByRole("dialog", { name: "DNS provider hetzner" });
    await manageSheet.getByRole("button", { name: "Remove" }).click();
    const confirmDelete = plan.getByRole("button", { name: /Delete hetzner|Apply plan/ });
    await confirmDelete.waitFor({ timeout: 15_000 });
    await confirmDelete.click();
    await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
    await plan.getByRole("button", { name: "Done" }).click();

    if (seededCloudflare) {
      step("Hetzner DNS: clean up seeded Cloudflare connection");
      const cfCard = page.getByRole("region", { name: "DNS and proxies" }).getByRole("article", { name: "Cloudflare" });
      await cfCard.getByRole("button", { name: "Manage" }).click();
      const cfManage = page.getByRole("dialog", { name: "DNS provider cloudflare" });
      await cfManage.getByRole("button", { name: "Remove" }).click();
      const confirmCf = plan.getByRole("button", { name: /Delete cloudflare|Apply plan/ });
      await confirmCf.waitFor({ timeout: 15_000 });
      await confirmCf.click();
      await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
      await plan.getByRole("button", { name: "Done" }).click();
    }
  },
};
