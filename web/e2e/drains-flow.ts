// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { createServer } from "node:https";
import { join } from "node:path";
import { gunzipSync } from "node:zlib";
import type { Page } from "playwright-core";
import type { Flow } from "./flows.ts";
import { bytes, number } from "./wire.ts";

export async function drainsFlow(
  page: Page,
  dir: string,
  post: (path: string, text: string) => Promise<void>,
  shoot: (page: Page, name: string) => Promise<void>,
  captureStates = false,
) {
  const received: string[] = [];
  let stopped = false;
  let refuseKey = false;
  let refused = 0;
  const sink = createServer(
    { key: readFileSync(join(dir, "key.pem")), cert: readFileSync(join(dir, "ca.pem")) },
    (req, res) => {
      if (stopped) {
        // Deterministic recovery even if the status poll and screenshots
        // take longer than a complete exponential backoff interval.
        res.writeHead(503, { "Retry-After": "2" }).end();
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
    await press("Add log drain");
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
      .getByText(/staging \/ web/)
      .first()
      .waitFor({ timeout: 15000 });
    const plan = await page.getByRole("dialog").last().innerText();
    if (
      /(env|svc|srv|prj)_|1048576/.test(plan) ||
      !/allow 1 server/.test(plan) ||
      !plan.includes("1 MiB/s") ||
      !plan.includes("1 server sends logs")
    )
      throw new Error(plan);
    await shoot(page, "drain-plan");
    await press(/^Apply plan/);
    await done.click({ timeout: 5000 }).catch(() => {});
    // Authorization starts on the agent. Applying the plan can finish
    // before it has received the grant and established the first cursor.
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await page
      .getByText(/^Sending(?: without a delivery guarantee)?$/)
      .first()
      .waitFor({ timeout: 75000 });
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
    const section = page.getByRole("region", { name: "Log drains" });
    await section.getByText(/Key refused/).waitFor({ timeout: 75000 });
    await shoot(page, "drain-key");
    if (refused !== 1) throw new Error("the agent retried a refused key");
    await section.getByRole("button", { name: "Change key" }).click();
    const rotation = page.getByRole("dialog", { name: "Change key" });
    await rotation.getByLabel("Password or token").fill("stand-replacement");
    await rotation.getByRole("button", { name: "Review plan" }).click();
    await page
      .getByRole("button", { name: /^Apply plan/ })
      .last()
      .waitFor({ timeout: 15000 });
    await page.goto(new URL("/settings/integrations", page.url()).href);
    refuseKey = false;
    await section.getByRole("button", { name: "Manage" }).click();
    await page.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await wait(() => received.some((line) => line.includes("after-refusal")));
    if (received.filter((line) => line.includes("held-for-key")).length !== 1)
      throw new Error("the saved-key check skipped or repeated the held record");
    if (captureStates) await healthShots(page, shoot);
  } catch (err) {
    console.error((await page.locator("body").innerText()).slice(-1700));
    throw err;
  } finally {
    sink.closeAllConnections();
    sink.close();
  }
}

// Presentation fixtures for states the TLS stand cannot safely induce,
// e.g. a lost checkpoint. Keep these downstream of all delivery assertions.
async function healthShots(page: Page, shoot: (page: Page, name: string) => Promise<void>) {
  const rpc = /\/ListDrains(?:\?|$)/;
  const allow = Buffer.concat([
    bytes(2, "svc_shop"),
    bytes(3, "srv_shop"),
    bytes(6, "web"),
    bytes(7, "default"),
    bytes(8, "staging"),
  ]);
  for (const code of [
    "sending",
    "api",
    "held",
    "paused",
    "empty",
    "waiting",
    "mask",
    "unbound",
    "ambiguous",
    "checkpoint",
    "expired",
    "gap",
    "policy",
    "limit",
    "blocked",
    "loki_blocked",
    "docker",
    "unreadable",
    "unreachable",
  ]) {
    const spec = Buffer.concat([bytes(1, "log-store"), bytes(3, allow), number(6, Number(code === "paused"))]);
    const info = Buffer.concat([
      bytes(1, "drn_shop"),
      bytes(2, "app-logs"),
      bytes(3, spec),
      bytes(4, "logs.example.com"),
      bytes(5, "Loki"),
      number(8, Number(code === "held")),
      ...(code === "empty" ? [] : [bytes(6, Buffer.concat([bytes(2, "srv_shop"), bytes(3, code)]))]),
    ]);
    await page.route(rpc, (route) => route.fulfill({ contentType: "application/proto", body: bytes(1, info) }));
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await page
      .getByRole("region", { name: "Log drains" })
      .getByText(/logs.example.com/)
      .waitFor({ timeout: 15000 });
    await shoot(page, `drain-state-${code}`);
    await page.unroute(rpc);
  }
}

// The shared sign-in stand checks the second way into the sheet. The Logs
// stand above provisions an isolated TLS receiver and exercises delivery.
export const flow: Flow = {
  order: 90.5,
  run: async (page, { origin, step, shoot }) => {
    step("open the log destination sheet from Integrations");
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "Log drains" });
    await section.getByRole("button", { name: "Add log drain" }).click();
    await page.getByLabel("Ingest URL").waitFor();
    await shoot(page, "drain-settings");
    await page.keyboard.press("Escape");
    await page.getByLabel("Ingest URL").waitFor({ state: "hidden" });
  },
};
