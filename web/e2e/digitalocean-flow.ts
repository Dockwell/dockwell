// SPDX-License-Identifier: AGPL-3.0-only

import type { Locator, Page } from "playwright-core";
import type { Flow } from "./flows.ts";
import { bytes, number } from "./wire.ts";

// DigitalOcean is reached by no test, so the panel's reads of it are answered
// by hand, as hetzner-flow.ts answers Hetzner's (ADR 0146).
const SCOPES = [
  "droplet:create",
  "droplet:read",
  "droplet:delete",
  "regions:read",
  "sizes:read",
  "image:read",
  "ssh_key:read",
  "tag:create",
  "tag:read",
  "actions:read",
  "account:read",
];

const accounts = (connected: boolean, needsReview: number) =>
  Buffer.concat([
    bytes(1, Buffer.concat([bytes(1, "hetzner")])),
    bytes(
      1,
      Buffer.concat([
        bytes(1, "digitalocean"),
        number(2, connected ? 1 : 0),
        number(3, 1),
        ...(needsReview ? [number(4, needsReview)] : []),
      ]),
    ),
  ]);

const price = Buffer.concat([bytes(1, "fra1"), bytes(2, "18"), bytes(3, "0.02679"), bytes(4, "USD")]);
const choice = (name: string, label: string, more: Buffer[] = []) =>
  Buffer.concat([bytes(1, name), bytes(2, label), ...more]);
const catalog = Buffer.concat([
  bytes(1, "digitalocean"),
  bytes(2, choice("fra1", "Frankfurt 1")),
  bytes(3, choice("s-2vcpu-2gb", "2 vCPU, 2 GB", [bytes(4, price), bytes(5, "fra1")])),
  bytes(4, choice("ubuntu-24-04-x64", "Ubuntu 24.04 (LTS) x64", [bytes(5, "fra1")])),
  ...SCOPES.map((scope) =>
    bytes(
      7,
      Buffer.concat([
        bytes(1, scope),
        number(2, ["droplet:create", "droplet:delete", "tag:create"].includes(scope) ? 3 : 1),
      ]),
    ),
  ),
]);
const candidate = (id: string, ipv4: string) => bytes(5, Buffer.concat([bytes(1, id), bytes(3, ipv4)]));
const review = Buffer.concat([
  bytes(
    2,
    Buffer.concat([
      bytes(1, "digitalocean"),
      bytes(2, "web-5"),
      bytes(5, "502"),
      number(6, 1),
      bytes(810, "USD 0.02679"),
      bytes(811, "USD 18"),
    ]),
  ),
  bytes(
    3,
    Buffer.concat([
      bytes(1, "digitalocean"),
      bytes(2, "csv_lost"),
      bytes(3, "web-4"),
      candidate("501", "198.51.100.21"),
      candidate("777", "203.0.113.50"),
      bytes(6, "198.51.100.21"),
    ]),
  ),
]);

async function answer(page: Page, connected: boolean) {
  const proto = (body: Buffer) => ({ contentType: "application/proto", body });
  await page.route(/\/ListCloudAccounts(?:\?|$)/, (route) =>
    route.fulfill(proto(accounts(connected, connected ? 2 : 0))),
  );
  await page.route(/\/ListCloudCatalog(?:\?|$)/, (route) => route.fulfill(proto(catalog)));
  await page.route(/\/ListCloudReview(?:\?|$)/, (route) => route.fulfill(proto(review)));
}

async function fits(page: Page, what: Locator, where: string) {
  // A sheet slides in: measure where it comes to rest.
  await page.evaluate(() =>
    Promise.allSettled(
      document
        .getAnimations()
        .filter((a) => a.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY)
        .map((a) => a.finished),
    ),
  );
  const sheet = await what.evaluate((el) => {
    const box = el.getBoundingClientRect();
    const ok = el.scrollWidth <= el.clientWidth + 1 && box.left >= 0 && box.right <= innerWidth + 1;
    return ok
      ? ""
      : `${el.scrollWidth} px of content in ${el.clientWidth}, from ${box.left} to ${box.right} of ${innerWidth}`;
  });
  const wide = await page.evaluate(() =>
    document.documentElement.scrollWidth <= innerWidth + 1
      ? ""
      : `the page is ${document.documentElement.scrollWidth} px`,
  );
  if (sheet || wide) throw new Error(`${where} is wider than the window: ${sheet || wide}`);
}

/**
 * Connects DigitalOcean for real, through the stand-in sign-in.ts serves,
 * with the passkey this page holds: the scopes copied as listed, the plan
 * applied, and the connection disconnected again, so later flows find it as
 * it was.
 */
async function connectAndDisconnect(page: Page, origin: string, step: (what: string) => void) {
  const token = "e2e-digitalocean-token";
  await page.goto(`${origin}/settings/integrations`);
  const card = page.getByRole("article", { name: "DigitalOcean Droplets" });
  await card.getByText("Not connected").waitFor();
  await card.getByRole("button", { name: "Connect", exact: true }).click();
  const sheet = page.getByRole("dialog", { name: "Connect DigitalOcean" });
  await page.context().grantPermissions(["clipboard-read", "clipboard-write"], { origin });
  await sheet.getByRole("button", { name: "Copy scopes" }).click();
  await sheet.getByRole("button", { name: "Scopes copied" }).waitFor();
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  if (copied !== SCOPES.join("\n")) throw new Error(`Copy scopes copied ${JSON.stringify(copied)}`);
  await sheet.getByLabel("API token").fill(token);
  await sheet.getByRole("button", { name: "Review connection" }).click();
  const plan = page.locator(".plan-sheet");
  await plan.getByText(/The token reaches the DigitalOcean account E2E/).waitFor({ timeout: 30_000 });
  if ((await plan.innerText()).includes(token)) throw new Error("the DigitalOcean plan shows its token");
  await plan.getByRole("button", { name: /Apply plan/ }).click();
  await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await plan.getByRole("button", { name: "Done" }).click();
  await card.getByText("Connected", { exact: true }).waitFor({ timeout: 15_000 });
  step("DigitalOcean: the scopes copied as listed, and the connection planned, applied with the passkey and connected");
  await card.getByRole("button", { name: "Disconnect" }).click();
  await plan.getByText(/keep running at DigitalOcean, and keep billing/).waitFor({ timeout: 30_000 });
  await plan.getByRole("button", { name: /Delete digitalocean|Apply plan/ }).click();
  await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
  await plan.getByRole("button", { name: "Done" }).click();
  await card.getByText("Not connected").waitFor({ timeout: 15_000 });
  step("DigitalOcean: disconnected again, saying the servers it made keep billing");
}

export const flow: Flow = {
  order: 82.6,
  async run(signedIn, { context, origin, step, shoot }) {
    await connectAndDisconnect(signedIn, origin, step);
    for (const [width, height] of [
      [1440, 900],
      [800, 900],
      [390, 844],
    ] as const) {
      for (const colorScheme of ["light", "dark"] as const) {
        const page = await context.newPage();
        try {
          await page.setViewportSize({ width, height });
          await page.emulateMedia({ colorScheme });
          const at = `${width} px in ${colorScheme}`;
          // shoot takes each screen at every width in both schemes itself.
          const first = width === 1440 && colorScheme === "light";

          // Integrations: the card, and its sheet with the scopes to copy and the warning.
          await answer(page, false);
          await page.goto(`${origin}/settings/integrations`);
          const card = page.getByRole("article", { name: "DigitalOcean Droplets" });
          await card.getByText("Not connected").waitFor();
          await card.getByRole("button", { name: "Connect", exact: true }).click();
          const connect = page.getByRole("dialog", { name: "Connect DigitalOcean" });
          await connect.getByText("Use a custom-scoped token").waitFor();
          for (const scope of SCOPES) await connect.getByText(scope, { exact: true }).waitFor();
          await connect.getByRole("button", { name: "Copy scopes" }).waitFor();
          if (await connect.getByRole("button", { name: "Review connection" }).isEnabled()) {
            throw new Error("the DigitalOcean sheet offered a review without a token");
          }
          await fits(page, connect, `the DigitalOcean sheet at ${at}`);
          if (first) await shoot(page, "digitalocean-connect");
          await page.keyboard.press("Escape");

          // Servers: what needs review, and creating one with its price.
          await page.unrouteAll({ behavior: "ignoreErrors" });
          await answer(page, true);
          await page.goto(`${origin}/servers?closed=true`);
          await page.getByText("DigitalOcean didn't say whether it created web-4").waitFor();
          await page.getByText("Billed by DigitalOcean while it exists: USD 0.02679 an hour.").waitFor();
          if (first) await shoot(page, "digitalocean-review-rows");
          await page.getByRole("button", { name: "Review", exact: true }).click();
          const resolve = page.getByRole("dialog", { name: "Resolve web-4's create" });
          await resolve.getByText("Tried to join from 198.51.100.21").waitFor();
          if ((await resolve.getByRole("checkbox").count()) !== 2)
            throw new Error("the resolve sheet lost a candidate");
          await fits(page, resolve, `the resolve sheet at ${at}`);
          if (first) await shoot(page, "digitalocean-resolve");
          await page.keyboard.press("Escape");
          await page.getByRole("button", { name: "Add server", exact: true }).first().click();
          await page.getByRole("button", { name: "Create on DigitalOcean", exact: true }).click();
          const create = page.getByRole("dialog", { name: "Create on DigitalOcean" });
          await create.getByLabel("Server name").fill("web-6");
          await create.getByText("USD 18 per month · USD 0.02679 per hour").waitFor();
          await create.getByRole("button", { name: "Advanced" }).click();
          if ((await create.getByLabel("Size").inputValue()) !== "s-2vcpu-2gb") {
            throw new Error("the DigitalOcean sheet didn't choose the offered size");
          }
          if (!(await create.getByRole("button", { name: "Review server" }).isEnabled())) {
            throw new Error("the complete DigitalOcean form is disabled");
          }
          await fits(page, create, `the DigitalOcean create sheet at ${at}`);
          if (first) await shoot(page, "digitalocean-create");
          step(`DigitalOcean at ${at}: the scopes to copy, a lost create to review, and a server's live price`);
        } finally {
          await page.close();
        }
      }
    }
  },
};
