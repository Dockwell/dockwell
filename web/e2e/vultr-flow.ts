// SPDX-License-Identifier: AGPL-3.0-only

import type { Locator, Page } from "playwright-core";
import type { Flow } from "./flows.ts";
import { bytes, number } from "./wire.ts";

// Vultr is connected for real, through the stand-in sign-in.ts serves; the
// catalog the create sheet reads is answered by hand, as digitalocean-flow.ts
// answers DigitalOcean's (ADR 0146).
const KEY = "e2e-vultr-key";

const accounts = Buffer.concat([
  bytes(1, Buffer.concat([bytes(1, "hetzner")])),
  bytes(1, Buffer.concat([bytes(1, "vultr"), number(2, 1), number(3, 0)])),
]);
const price = Buffer.concat([bytes(1, "fra"), bytes(2, "20"), bytes(4, "USD")]);
const choice = (name: string, label: string, more: Buffer[] = []) =>
  Buffer.concat([bytes(1, name), bytes(2, label), ...more]);
const catalog = Buffer.concat([
  bytes(1, "vultr"),
  bytes(2, choice("fra", "Frankfurt")),
  bytes(3, choice("vc2-2c-4gb", "2 vCPU, 4 GB", [bytes(4, price), bytes(5, "fra")])),
  bytes(4, choice("2284", "Ubuntu 24.04 LTS x64")),
]);

async function settle(page: Page) {
  await page.evaluate(() =>
    Promise.allSettled(
      document
        .getAnimations()
        .filter((a) => a.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY)
        .map((a) => a.finished),
    ),
  );
}

async function fits(page: Page, what: Locator, where: string) {
  await settle(page);
  const wide = await what.evaluate((el) => {
    const box = el.getBoundingClientRect();
    return el.scrollWidth <= el.clientWidth + 1 && box.left >= 0 && box.right <= innerWidth + 1
      ? ""
      : `${el.scrollWidth} px of content in ${el.clientWidth}, from ${box.left} to ${box.right} of ${innerWidth}`;
  });
  const page_ = await page.evaluate(() =>
    document.documentElement.scrollWidth <= innerWidth + 1
      ? ""
      : `the page is ${document.documentElement.scrollWidth} px`,
  );
  if (wide || page_) throw new Error(`${where} is wider than the window: ${wide || page_}`);
}

/**
 * Connects Vultr for real with the passkey this page holds: the addresses its
 * access control must allow copied as listed, the plan applied, and the
 * connection disconnected again, so later flows find it as it was.
 */
async function connectAndDisconnect(page: Page, origin: string, step: (what: string) => void) {
  await page.goto(`${origin}/settings/integrations`);
  const card = page.getByRole("article", { name: "Vultr", exact: true });
  await card.getByText("Not connected").waitFor();
  await card.getByRole("button", { name: "Connect", exact: true }).click();
  const sheet = page.getByRole("dialog", { name: "Connect Vultr" });
  await sheet.getByText("This key reaches the whole Vultr account.", { exact: false }).waitFor();
  const listed = await sheet.locator(".do-scope-list code").allInnerTexts();
  if (listed.length === 0) throw new Error("the Vultr sheet lists no addresses to allow");
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"], { origin });
  await sheet.getByRole("button", { name: "Copy addresses" }).click();
  await sheet.getByRole("button", { name: "Addresses copied" }).waitFor();
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  if (copied !== listed.join("\n")) throw new Error(`Copy addresses copied ${JSON.stringify(copied)}`);
  await sheet.getByLabel("API key").fill(KEY);
  await sheet.getByRole("button", { name: "Review connection" }).click();
  const plan = page.locator(".plan-sheet");
  await plan.getByText(/Vultr gives no account ID/).waitFor({ timeout: 30_000 });
  await plan.getByText(/ops@example\.org/).waitFor();
  if ((await plan.innerText()).includes(KEY)) throw new Error("the Vultr plan shows its key");
  await plan.getByRole("button", { name: /Apply plan/ }).click();
  await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await plan.getByRole("button", { name: "Done" }).click();
  await card.getByText("Connected", { exact: true }).waitFor({ timeout: 15_000 });
  step(
    "Vultr: the addresses copied as listed, the account shown to confirm, and the connection applied with the passkey",
  );
  await card.getByRole("button", { name: "Disconnect" }).click();
  await plan.getByText(/keep running at Vultr, and keep billing/).waitFor({ timeout: 30_000 });
  await plan.getByRole("button", { name: "Disconnect Vultr" }).click();
  await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await plan.getByRole("button", { name: "Done" }).click();
  await card.getByText("Not connected").waitFor({ timeout: 15_000 });
  step("Vultr: disconnected again, saying the servers it made keep billing");
}

export const flow: Flow = {
  order: 82.7,
  shard: 1,
  async run(signedIn, { context, origin, step, shoot }) {
    await connectAndDisconnect(signedIn, origin, step);
    for (const [width, height] of [
      [1440, 900],
      [390, 844],
    ] as const) {
      const page = await context.newPage();
      try {
        await page.setViewportSize({ width, height });
        const proto = (body: Buffer) => ({ contentType: "application/proto", body });
        await page.route(/\/ListCloudAccounts(?:\?|$)/, (route) => route.fulfill(proto(accounts)));
        await page.route(/\/ListCloudCatalog(?:\?|$)/, (route) => route.fulfill(proto(catalog)));
        await page.goto(`${origin}/servers?closed=true`);
        await page.getByRole("button", { name: "Add server", exact: true }).first().click();
        await page.getByRole("button", { name: "Create on Vultr", exact: true }).click();
        const create = page.getByRole("dialog", { name: "Create on Vultr" });
        await create.getByLabel("Server name").fill("web-6");
        // A month's price alone: Vultr lists no hourly one, and Dockwell derives none.
        await create.getByText("USD 20 per month", { exact: true }).waitFor();
        await create.getByRole("button", { name: "Advanced" }).click();
        if ((await create.getByLabel("Size").inputValue()) !== "vc2-2c-4gb") {
          throw new Error("the Vultr sheet didn't choose the offered plan");
        }
        if (!(await create.getByRole("button", { name: "Review server" }).isEnabled())) {
          throw new Error("the complete Vultr form is disabled");
        }
        await fits(page, create, `the Vultr create sheet at ${width} px`);
        if (width === 1440) await shoot(page, "vultr-create");
        step(`Vultr at ${width} px: the create sheet with the month's price alone`);
      } finally {
        await page.close();
      }
    }
  },
};
