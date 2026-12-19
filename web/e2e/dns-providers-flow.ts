// SPDX-License-Identifier: AGPL-3.0-only

// DNS providers (ADR 0088), through Cloudflare's stand-in beside the fake engine,
// which takes a made-up token for example.com and example.org: Settings →
// Integrations connects Cloudflare, checked live as the token is pasted, which lists
// the zones it reaches and writes and deletes a TXT record in each, as a plan that
// never shows the token.

import { execFileSync } from "node:child_process";
import { join } from "node:path";
import type { Page } from "playwright-core";
import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";
import { number } from "./wire.ts";

function fail(message: string): never {
  throw new Error(message);
}

// The stand-in's made-up token (scripts/fakedocker/cloudflare.go).
const TOKEN = "e2e-cloudflare-token";

async function connectPrimary(page: Page, setAddress: (value: string) => void) {
  const server = process.env["DOCKWELL_TEST_RFC2136"];
  if (!server) fail("the fake primary is missing");
  const section = page.getByRole("region", { name: "DNS and proxies" });
  const saved = section.getByRole("article", { name: "RFC 2136", exact: true });
  if (await saved.count()) return;
  await section.getByRole("button", { name: "Connect RFC 2136" }).click();
  const sheet = page.getByRole("dialog", { name: "Connect RFC 2136" });
  await sheet.getByLabel("Primary DNS server").fill(server);
  await sheet.getByLabel("Zones", { exact: true }).fill("guarded.example.org");
  const secret = "ZHVtbXktdGVzdC1vbmx5LWRvY2t3ZWxsLWtleQ==";
  await sheet.getByLabel("TSIG secret").fill(secret);
  await sheet.getByText("Signed queries verified").waitFor({ timeout: 15000 });
  await sheet.getByText("Adding records unconfirmed").first().waitFor();
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"], { origin: new URL(page.url()).origin });
  for (const name of ["Copy BIND policy", "Copy Knot ACL", "Copy PowerDNS policy"]) {
    await sheet.getByRole("button", { name }).click();
    await sheet.getByRole("button", { name: "Copied" }).first().waitFor({ timeout: 3000 });
  }
  const hint = sheet.getByText(/Replace 192\.0\.2\.1 with the control server's address/);
  await hint.waitFor();
  const policy = await page.evaluate(() => navigator.clipboard.readText());
  for (const line of [
    "dnsupdate=yes",
    "allow-dnsupdate-from=192.0.2.1",
    "pdnsutil set-meta guarded.example.org TSIG-ALLOW-DNSUPDATE dockwell",
  ]) {
    if (!policy.split("\n").includes(line)) fail(`missing PowerDNS instruction: ${line}`);
  }
  setAddress("203.0.113.10");
  await hint.waitFor({ state: "hidden", timeout: 15000 });
  await sheet.getByRole("button", { name: "Copy PowerDNS policy" }).click();
  await page.waitForFunction(
    async (expected) => (await navigator.clipboard.readText()) === expected,
    policy.replace("192.0.2.1", "203.0.113.10"),
  );
  await sheet.getByRole("button", { name: "Review plan" }).click();
  const plan = page.locator(".plan-sheet");
  const apply = plan.getByRole("button", { name: /Apply plan/ });
  await apply.waitFor({ timeout: 15000 });
  if ((await plan.innerText()).includes(secret)) fail("the plan shows the TSIG secret");
  await apply.click();
  await plan.getByRole("button", { name: "Done" }).click({ timeout: 30000 });
  await saved.getByText("Connected").waitFor({ timeout: 15000 });
}

export const flow: Flow = {
  order: 99,
  run: async (page, { origin, step, shoot, bin, data }) => {
    if (!process.env["DOCKWELL_TEST_CLOUDFLARE"]) {
      step("DNS providers: there's no stand-in for Cloudflare here, so nothing writes DNS");
      return;
    }
    step("DNS providers: Integrations connects Cloudflare, checked as the token is pasted");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "DNS and proxies" });
    await section.waitFor({ timeout: 20_000 });
    const card = section.getByRole("article", { name: "Cloudflare" });
    await card.getByText("Not connected").waitFor({ timeout: 20_000 });
    await shoot(page, "dns-providers-none");
    await card.getByRole("button", { name: "Connect" }).click();
    const sheet = page.getByRole("dialog", { name: "Connect Cloudflare" });
    await sheet.waitFor();
    await sheet.getByLabel("API token").fill("not-the-token");
    await sheet.getByText("Wrong token").waitFor({ timeout: 20_000 });
    const review = sheet.getByRole("button", { name: "Review plan" });
    if (!(await review.isDisabled())) fail("a token Cloudflare refused goes ahead to a plan");
    await sheet.getByLabel("API token").fill(TOKEN);
    // Of the two zones it reaches, none is picked until a person picks, and it says
    // the token reaches more than it's used for.
    await sheet.getByText("Token works · pick its zones").waitFor({ timeout: 30_000 });
    await sheet.getByRole("link", { name: "Scope it to these zones" }).waitFor();
    for (const zone of ["example.com", "example.org"]) {
      const box = sheet.getByRole("checkbox", { name: zone });
      if (await box.isChecked()) fail(`${zone} is picked before anyone picked it`);
      await box.check();
    }
    await sheet.getByText("Can write DNS for 2 zones").waitFor({ timeout: 30_000 });
    const perms = sheet.getByRole("list", { name: "Token permissions" });
    await perms.getByText(/Can publish through tunnels/).waitFor({ timeout: 10_000 });
    await perms.getByText("Reads zone settings").waitFor({ timeout: 10_000 });
    await perms.getByText("Checks its own rights").waitFor({ timeout: 10_000 });
    if ((await perms.innerText()).includes("Can write DNS")) {
      fail("Token permissions list repeated Can write DNS when the top badge already says it");
    }
    await shoot(page, "dns-providers-sheet");
    await review.click();
    const plan = page.locator(".plan-sheet");
    const apply = plan.getByRole("button", { name: /Apply plan/ });
    await apply.waitFor({ timeout: 15_000 });
    if ((await plan.innerText()).includes(TOKEN)) fail("the provider's plan shows its token");
    await apply.click();
    await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
    await plan.getByRole("button", { name: "Done" }).click();
    await card.getByText("Connected").waitFor({ timeout: 15_000 });
    await card.getByText("proves names by DNS").waitFor();
    if ((await page.locator("body").innerText()).includes(TOKEN)) fail("the page shows the provider's token");
    await shoot(page, "dns-providers-connected");

    step("DNS providers: check RFC 2136 scope, copy policies and refuse the owner's record");
    const cli = (...args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data], {
        env: {
          ...process.env,
          USER: "mira",
          DOCKWELL_URL: "",
          DOCKWELL_TOKEN: "",
          XDG_CONFIG_HOME: join(data, "cli-primary"),
        },
      });
    cli("login", "--local");
    const servers = (await (await page.request.get(`${origin}/v1/servers`)).json()) as {
      servers: { id: string; controlServer?: boolean }[];
    };
    const server = servers.servers.find((s) => s.controlServer)?.id;
    if (!server) fail("no control server");
    const address = (value: string) => cli("servers", "set-public-address", server, "--address", value, "--yes");
    address("");
    try {
      await connectPrimary(page, address);
      const result = await page.evaluate(async (id) => {
        const res = await fetch("/v1/websites", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            domain: "owner.guarded.example.org",
            website: { folder: { root: "/var/www/owner" } },
            servers: [id],
            publish: { provider: "rfc2136", way: "ROUTE_WAY_OWN_HTTPS" },
          }),
        });
        return res.text();
      }, server);
      if (!result.includes("Dockwell didn't make")) fail(`owner's record wasn't refused: ${result.slice(0, 500)}`);
    } finally {
      address("");
    }

    // Supply the post-restore flag only. Resume, including the passkey, goes to the control plane.
    step("DNS providers: resume guarded DNS after a restore");
    const list = /\/dockwell\.v1\.DomainService\/ListDnsProviders(\?|$)/;
    await page.route(list, async (route) => {
      const response = await route.fetch();
      await route.fulfill({ response, body: Buffer.concat([await response.body(), number(780, 1)]) });
    });
    await page.reload();
    const resume = section.getByRole("button", { name: "Resume DNS work" });
    await resume.waitFor({ timeout: 15000 });
    await page.unroute(list);
    const resumed = page.waitForResponse((r) => r.url().includes("/ResumeDnsWork") && r.ok(), { timeout: 30000 });
    await resume.click();
    await resumed;
    await resume.waitFor({ state: "hidden", timeout: 15000 });

    step("DNS providers: the section on a phone");
    await atWidth(page, { width: 390, height: 844 });
    await section.scrollIntoViewIfNeeded();
    await shoot(page, "dns-providers-phone");
    await atWidth(page, { width: 1440, height: 900 });
    // Later flows test project reach with Cloudflare as the only connected provider.
    cli("dns-providers", "delete", "rfc2136", "--yes");
  },
};
