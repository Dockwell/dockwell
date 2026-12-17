// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { createServer } from "node:https";
import { join } from "node:path";
import { gunzipSync } from "node:zlib";
import type { Page } from "playwright-core";
import type { Flow } from "./flows.ts";

export async function drainsFlow(
  page: Page,
  dir: string,
  post: (path: string, text: string) => Promise<void>,
  shoot: (page: Page, name: string) => Promise<void>,
) {
  const received: string[] = [];
  let stopped = false;
  let refuseKey = false;
  let refused = 0;
  const sink = createServer(
    { key: readFileSync(join(dir, "key.pem")), cert: readFileSync(join(dir, "ca.pem")) },
    (req, res) => {
      if (stopped) {
        res.writeHead(503).end();
        return;
      }
      if (req.method === "GET") {
        res.writeHead(403).end();
        return;
      }
      if (refuseKey) {
        refused++;
        req.resume();
        res.writeHead(401).end();
        return;
      }
      const chunks: Buffer[] = [];
      req.on("data", (chunk: Buffer) => chunks.push(chunk));
      req.on("end", () => {
        const body = JSON.parse(gunzipSync(Buffer.concat(chunks)).toString());
        for (const stream of body.streams) for (const row of stream.values) received.push(row[1]);
        res.writeHead(204).end();
      });
    },
  );
  await new Promise<void>((done) => sink.listen(0, "127.0.0.1", done));
  const address = sink.address();
  if (!address || typeof address === "string") throw new Error("no stand receiver");
  const endpoint = `https://192.0.2.1:${address.port}/loki/api/v1/push`;
  const press = async (name: string | RegExp) =>
    page
      .getByRole("button", { name, exact: typeof name === "string" })
      .last()
      .click({ timeout: 15000 });
  const wait = async (test: () => boolean) => {
    for (let i = 0; i < 150; i++) {
      if (test()) return;
      await new Promise((resolve) => setTimeout(resolve, 200));
    }
    throw new Error(`receiver did not get the expected line (${received.length} records)`);
  };
  try {
    await press("Add drain");
    await page.getByLabel("Ingest URL").fill(endpoint);
    await page.getByLabel("Password or token").fill("test-ingest-key");
    await page.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await shoot(page, "drain-connection");
    await press("Review connection");
    await press(/^Apply plan/);
    const done = page.getByRole("button", { name: "Done", exact: true }).last();
    await done.click({ timeout: 5000 }).catch(() => {});
    await press("Review plan");
    await page
      .getByText(/Sends .*staging.*web/)
      .first()
      .waitFor({ timeout: 15000 });
    await shoot(page, "drain-plan");
    await press(/^Apply plan/);
    await done.click({ timeout: 5000 }).catch(() => {});
    await post("/print", "INFO export-test stand-secret-value\n");
    await wait(() => received.some((line) => line.includes("export-test [masked]")));
    if (received.some((line) => line.includes("stand-secret-value"))) throw new Error("secret escaped");
    stopped = true;
    await post("/print", "INFO delivery-recovery\n");
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await page
      .getByText(/Behind by/)
      .first()
      .waitFor({ timeout: 75000 });
    await shoot(page, "drain-behind");
    stopped = false;
    await wait(() => received.some((line) => line.includes("delivery-recovery")));
    await page
      .getByText(/^Sending(?: without a delivery guarantee)?$/)
      .first()
      .waitFor({ timeout: 60000 });
    await shoot(page, "drain-sending");

    // A 401 holds the cursor through subsequent writes. Checking the saved
    // connection successfully resumes it without a new connection revision.
    refuseKey = true;
    await post("/print", "INFO held-for-key\n");
    await wait(() => refused > 0);
    await post("/print", "INFO after-refusal\n");
    const section = page.getByRole("region", { name: "Log and metric drains" });
    await section.getByText(/Key refused/).waitFor({ timeout: 75000 });
    if (refused !== 1) throw new Error("the agent retried a refused key");
    refuseKey = false;
    await section.getByRole("button", { name: "Manage" }).click();
    await page.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await wait(() => received.some((line) => line.includes("after-refusal")));
    if (received.filter((line) => line.includes("held-for-key")).length !== 1)
      throw new Error("the saved-key check skipped or repeated the held record");
  } catch (err) {
    console.error((await page.locator("body").innerText()).slice(-1700));
    throw err;
  } finally {
    sink.closeAllConnections();
    sink.close();
  }
}

// The shared sign-in stand checks the second way into the sheet. The Logs
// stand above provisions an isolated TLS receiver and exercises delivery.
export const flow: Flow = {
  order: 90.5,
  run: async (page, { origin, step, shoot }) => {
    step("open the log destination sheet from Integrations");
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "Log and metric drains" });
    await section.getByRole("button", { name: "Add drain" }).click();
    await page.getByLabel("Ingest URL").waitFor();
    await shoot(page, "drain-settings");
    await page.keyboard.press("Escape");
    await page.getByLabel("Ingest URL").waitFor({ state: "hidden" });
  },
};
