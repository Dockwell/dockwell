// SPDX-License-Identifier: AGPL-3.0-only

import { createHmac, timingSafeEqual } from "node:crypto";
import { appendFileSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { createSecureServer, type ServerHttp2Stream } from "node:http2";
import { createServer } from "node:https";
import { tmpdir } from "node:os";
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
  tools?: string,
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
  const form = page.getByRole("dialog", { name: "Add drain", exact: true });
  const review = page.getByRole("dialog", { name: "Review plan", exact: true });
  const apply = review.getByRole("button", { name: /^Apply plan/ });
  const done = page.getByRole("dialog").last().getByRole("button", { name: "Done", exact: true });
  const row = page
    .getByRole("region", { name: "Log and metric drains" })
    .locator(".drain-row")
    .filter({ hasText: "app-logs" });
  const wait = async (test: () => boolean) => {
    for (let i = 0; i < 150; i++) {
      if (test()) return;
      await new Promise((resolve) => setTimeout(resolve, 200));
    }
    throw new Error(`receiver did not get the expected line (${received.length} records)`);
  };
  try {
    await page.getByRole("button", { name: "Add drain", exact: true }).click({ timeout: 15000 });
    await form.getByLabel("Ingest URL").fill(endpoint);
    await form.getByLabel("Password or token").fill("test-ingest-key");
    await form.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await shoot(page, "drain-connection");
    await form.getByRole("button", { name: "Review connection" }).click();
    await apply.click({ timeout: 30000 });
    await done.click({ timeout: 30000 });
    await form.getByRole("button", { name: "Review plan", exact: true }).click();
    // The form underneath already names staging / web during planning.
    // Only the finished plan contains the impact of granting this drain.
    const drainPlan = review.filter({ hasText: "1 server sends logs" });
    await drainPlan.waitFor({ timeout: 30000 });
    const plan = await drainPlan.innerText();
    if (
      /(env|svc|srv|prj)_|1048576/.test(plan) ||
      !/allow 1 server/.test(plan) ||
      !plan.includes(new URL(endpoint).host) ||
      !/staging \/ web/.test(plan) ||
      (await drainPlan
        .locator("code")
        .filter({ hasText: /staging \/ web/ })
        .count()) > 0 ||
      !plan.includes("1 MiB/s") ||
      !plan.includes("1 server sends logs")
    )
      throw new Error(plan);
    await shoot(page, "drain-plan");
    await drainPlan.getByRole("button", { name: /^Apply plan/ }).click();
    await done.click({ timeout: 30000 });
    // Authorization starts on the agent. Applying the plan can finish
    // before it has received the grant and established the first cursor.
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await row.getByText("Sending", { exact: true }).waitFor({ timeout: 75000 });
    await post("/print", "INFO export-test stand-secret-value\n");
    await wait(() => received.some((line) => line.includes("export-test [masked]")));
    if (received.some((line) => line.includes("stand-secret-value"))) throw new Error("secret escaped");
    stopped = true;
    await post("/print", "INFO delivery-recovery\n");
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await row.getByText("Destination unreachable", { exact: true }).waitFor({ timeout: 75000 });
    await shoot(page, "drain-unreachable");
    stopped = false;
    await wait(() => received.some((line) => line.includes("delivery-recovery")));
    await row.getByText("Sending", { exact: true }).waitFor({ timeout: 60000 });
    await shoot(page, "drain-sending");

    // A 401 holds the cursor through subsequent writes. Checking the saved
    // connection successfully resumes it without a new connection revision.
    refuseKey = true;
    await post("/print", "INFO held-for-key\n");
    await wait(() => refused > 0);
    await post("/print", "INFO after-refusal\n");
    await row.getByText("Key refused", { exact: true }).waitFor({ timeout: 75000 });
    await shoot(page, "drain-key");
    if (refused !== 1) throw new Error("the agent retried a refused key");
    await row.getByRole("button", { name: "Change key" }).click();
    const rotation = page.getByRole("dialog", { name: "Change key" });
    await rotation.getByLabel("Password or token").fill("stand-replacement");
    await rotation.getByRole("button", { name: "Review plan" }).click();
    await apply.waitFor({ timeout: 30000 });
    await page.goto(new URL("/settings/integrations", page.url()).href);
    refuseKey = false;
    await row.getByRole("button", { name: "Manage" }).click();
    await page
      .getByRole("dialog", { name: "app-logs", exact: true })
      .getByText("Check passed", { exact: true })
      .waitFor({ timeout: 15000 });
    await wait(() => received.some((line) => line.includes("after-refusal")));
    if (received.filter((line) => line.includes("held-for-key")).length !== 1)
      throw new Error("the saved-key check skipped or repeated the held record");
    await metricsFlow(page, dir, shoot, form, review, done);
    await jsonLinesFlow(page, dir, post, shoot, form, review, done);
    if (tools) await systemLogFlow(page, dir, shoot, form, review, done, tools);
    if (captureStates) await healthShots(page, shoot);
  } catch (err) {
    console.error((await page.locator("body").innerText()).slice(-1700));
    throw err;
  } finally {
    sink.closeAllConnections();
    sink.close();
  }
}

// A second drain, to OTLP over gRPC, sends logs and metrics for every
// project: the sheet and the plan state its series, and a host metric
// arrives at the sink once the first whole minute closes (ADR 0141 slice 2).
async function metricsFlow(
  page: Page,
  dir: string,
  shoot: (page: Page, name: string) => Promise<void>,
  form: ReturnType<Page["getByRole"]>,
  review: ReturnType<Page["getByRole"]>,
  done: ReturnType<Page["getByRole"]>,
) {
  const metrics: string[] = [];
  let logs = 0;
  const sink = createSecureServer({ key: readFileSync(join(dir, "key.pem")), cert: readFileSync(join(dir, "ca.pem")) });
  sink.on("stream", (stream: ServerHttp2Stream, headers) => {
    const chunks: Buffer[] = [];
    stream.on("data", (chunk: Buffer) => chunks.push(chunk));
    stream.on("end", () => {
      const body = Buffer.concat(chunks);
      const message = body.subarray(5);
      const data = body[0] === 1 ? gunzipSync(message) : message;
      if (String(headers[":path"]).includes("MetricsService")) metrics.push(data.toString("latin1"));
      else logs++;
      stream.respond({ ":status": 200, "content-type": "application/grpc" }, { waitForTrailers: true });
      stream.on("wantTrailers", () => stream.sendTrailers({ "grpc-status": "0" }));
      stream.end(Buffer.alloc(5));
    });
  });
  await new Promise<void>((ready) => sink.listen(0, "127.0.0.1", ready));
  const address = sink.address();
  if (!address || typeof address === "string") throw new Error("no gRPC receiver");
  try {
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await page.getByRole("button", { name: "Add drain", exact: true }).click({ timeout: 15000 });
    await form.getByLabel("Connection name").fill("otel");
    await form.getByLabel("Provider").selectOption({ label: "OTLP · gRPC" });
    await form.getByLabel("Ingest URL").fill(`https://192.0.2.1:${address.port}`);
    await form.getByLabel("Header value").fill("Bearer stand-otel");
    await form.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await form.getByLabel("Project").selectOption({ label: "Every project" });
    await form.getByRole("button", { name: "Review connection" }).click();
    await review.getByRole("button", { name: /^Apply plan/ }).click({ timeout: 30000 });
    await done.click({ timeout: 30000 });
    await form.getByLabel("Name").fill("app-metrics");
    const metricsSwitch = form.getByRole("switch", { name: /Metrics/ });
    if (!(await metricsSwitch.isChecked())) throw new Error("metrics are off by default for OTLP");
    await form.getByText(/^About \d+ series from 1 server: \d+ for hosts, \d+ for apps\.$/).waitFor({ timeout: 20000 });
    await shoot(page, "drain-metrics-sheet");
    await form.getByRole("button", { name: "Review plan", exact: true }).click();
    const plan = review.filter({ hasText: "1 server sends logs and metrics" });
    await plan.waitFor({ timeout: 30000 });
    const words = await plan.innerText();
    if (
      !/About \d+ series from 1 server: \d+ for hosts, \d+ for apps\./.test(words) ||
      !words.includes("Send logs and metrics to 192.0.2.1")
    )
      throw new Error(words);
    await shoot(page, "drain-metrics-plan");
    await plan.getByRole("button", { name: /^Apply plan/ }).click();
    await done.click({ timeout: 30000 });
    // The first whole minute closes within two of the grant.
    for (let i = 0; i < 900 && !metrics.some((m) => m.includes("system.memory.usage")); i++)
      await new Promise((resolve) => setTimeout(resolve, 200));
    const minute = metrics.find((m) => m.includes("system.memory.usage"));
    if (!minute) throw new Error(`no host metric at the sink (${metrics.length} requests, ${logs} log requests)`);
    // The stand's fake Docker has no cgroups, so no container figures:
    // replica health and the drain's own counts stand for the apps.
    for (const name of ["dockwell.service.replicas", "dockwell.drain.sent", "dockwell.drain.dropped", "service.name"])
      if (!minute.includes(name)) throw new Error(`the minute has no ${name}`);
    for (const name of ["container.id", "container.image.name", "dockwell.revision"])
      if (minute.includes(name)) throw new Error(`a metric carries ${name}`);
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await page
      .getByRole("region", { name: "Log and metric drains" })
      .locator(".drain-row")
      .filter({ hasText: "app-metrics" })
      .getByText(/^(Sending|Needs cgroup v2)$/)
      .waitFor({ timeout: 60000 });
    await shoot(page, "drain-metrics-row");
  } finally {
    sink.close();
  }
}

// The metrics drain makes way for a JSON lines drain, which posts each
// batch signed as a webhook is: the sink checks the signature as
// docs/webhooks.md says, and reads a line the app printed (ADR 0141 slice 3).
async function jsonLinesFlow(
  page: Page,
  dir: string,
  post: (path: string, text: string) => Promise<void>,
  shoot: (page: Page, name: string) => Promise<void>,
  form: ReturnType<Page["getByRole"]>,
  review: ReturnType<Page["getByRole"]>,
  done: ReturnType<Page["getByRole"]>,
) {
  const secret = "stand-signing-secret";
  // A line of the schema docs/drains.md gives.
  const lines: { type?: string; time?: string; body?: string; resource?: Record<string, string> }[] = [];
  let unsigned = 0;
  const sink = createServer(
    { key: readFileSync(join(dir, "key.pem")), cert: readFileSync(join(dir, "ca.pem")) },
    (req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (chunk: Buffer) => chunks.push(chunk));
      req.on("end", () => {
        const body = Buffer.concat(chunks);
        // As docs/webhooks.md checks it: t and v1, t within 5 minutes, and
        // the HMAC of t, a dot and the body, compared in constant time.
        const parts = Object.fromEntries(
          String(req.headers["dockwell-signature"] ?? "")
            .split(",")
            .map((p) => p.split("=", 2) as [string, string]),
        );
        const sent = Number(parts["t"]);
        const want = createHmac("sha256", secret).update(`${parts["t"]}.`).update(body).digest();
        const got = Buffer.from(parts["v1"] ?? "", "hex");
        if (
          req.headers.authorization !== "Bearer stand-sink" ||
          !Number.isFinite(sent) ||
          Math.abs(Date.now() / 1000 - sent) > 300 ||
          got.length !== want.length ||
          !timingSafeEqual(got, want)
        ) {
          unsigned++;
          res.writeHead(401).end();
          return;
        }
        for (const line of body.toString().split("\n").filter(Boolean)) lines.push(JSON.parse(line));
        res.writeHead(202).end();
      });
    },
  );
  await new Promise<void>((ready) => sink.listen(0, "127.0.0.1", ready));
  const address = sink.address();
  if (!address || typeof address === "string") throw new Error("no JSON lines receiver");
  const drains = page.getByRole("region", { name: "Log and metric drains" }).locator(".drain-row");
  try {
    // Two drains a server: the metrics drain makes way.
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await drains.filter({ hasText: "app-metrics" }).getByRole("button", { name: "Manage" }).click();
    await page
      .getByRole("dialog", { name: "app-metrics", exact: true })
      .getByRole("button", { name: "Remove" })
      .click();
    await review.getByRole("button", { name: /^Delete app-metrics/ }).click({ timeout: 30000 });
    await done.click({ timeout: 30000 });
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await drains.filter({ hasText: "app-metrics" }).waitFor({ state: "detached", timeout: 30000 });
    await page.getByRole("button", { name: "Add drain", exact: true }).click({ timeout: 15000 });
    await form.getByLabel("Connection name").fill("sink");
    await form.getByLabel("Provider").selectOption({ label: "JSON lines" });
    await form.getByLabel("URL", { exact: true }).fill(`https://192.0.2.1:${address.port}/in`);
    await form.getByLabel("Header value").fill("Bearer stand-sink");
    await form.getByLabel("Signing secret").fill(secret);
    await form.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await shoot(page, "drain-jsonl-connection");
    await form.getByRole("button", { name: "Review connection" }).click();
    await review.getByRole("button", { name: /^Apply plan/ }).click({ timeout: 30000 });
    await done.click({ timeout: 30000 });
    await form.getByLabel("Name").fill("app-lines");
    const metricsSwitch = form.getByRole("switch", { name: /Metrics/ });
    if (await metricsSwitch.isChecked()) await metricsSwitch.click();
    await form.getByRole("button", { name: "Review plan", exact: true }).click();
    const plan = review.filter({ hasText: "1 server sends logs" });
    await plan.waitFor({ timeout: 30000 });
    await plan.getByRole("button", { name: /^Apply plan/ }).click();
    await done.click({ timeout: 30000 });
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await drains.filter({ hasText: "app-lines" }).getByText("Sending", { exact: true }).waitFor({ timeout: 75000 });
    await post("/print", "INFO json-lines-test stand-secret-value\n");
    for (let i = 0; i < 300 && !lines.some((l) => String(l.body).includes("json-lines-test")); i++)
      await new Promise((resolve) => setTimeout(resolve, 200));
    const line = lines.find((l) => String(l.body).includes("json-lines-test"));
    if (!line) throw new Error(`no signed line at the sink (${lines.length} lines, ${unsigned} refused)`);
    if (unsigned > 0) throw new Error(`${unsigned} requests came unsigned or signed wrong`);
    if (
      line.type !== "log" ||
      !String(line.body).includes("[masked]") ||
      String(line.body).includes("stand-secret-value")
    )
      throw new Error(JSON.stringify(line));
    const resource = line.resource ?? {};
    if (!resource["service.name"] || typeof line.time !== "string") throw new Error(JSON.stringify(line));
    await shoot(page, "drain-jsonl-row");
    // The other kinds' forms, as each provider fills them, without saving.
    await page.getByRole("button", { name: "Add drain", exact: true }).click({ timeout: 15000 });
    await form.getByLabel("Provider").selectOption({ label: "Datadog" });
    await form.getByLabel("Site").selectOption("datadoghq.eu");
    await form.getByLabel("API key").fill("stand-datadog-key");
    await shoot(page, "drain-datadog-sheet");
    await form.getByLabel("Provider").selectOption({ label: "Better Stack" });
    if ((await form.getByLabel("Host").inputValue()) !== "in.logs.betterstack.com")
      throw new Error("Better Stack's host isn't filled");
    await form.getByLabel("Source token").fill("stand-source-token");
    await form.getByText("Syslog has no receipt. Lines in flight when the connection drops can be lost.").waitFor();
    await shoot(page, "drain-syslog-sheet");
    await form.getByRole("button", { name: "Cancel" }).click();
  } finally {
    sink.closeAllConnections();
    sink.close();
  }
}

/**
 * A folder of stand-ins for the server's own tools, for DOCKWELL_TEST_TOOLS: a
 * journal, and a journalctl that reads it as a drain asks, from a cursor's
 * seqnum or since a time (ADR 0141 slice 4a). The stand has no systemd.
 */
export function drainTools(): string {
  const dir = mkdtempSync(join(tmpdir(), "dockwell-drain-tools-"));
  mkdirSync(join(dir, "usr", "bin"), { recursive: true });
  mkdirSync(join(dir, "run", "systemd", "journal"), { recursive: true });
  const store = join(dir, "journal.tsv");
  writeFileSync(store, "");
  writeFileSync(
    join(dir, "usr", "bin", "journalctl"),
    [
      "#!/bin/sh",
      `store='${store}'`,
      "cursor=''; since=''; unit=''",
      'for a in "$@"; do',
      '  case "$a" in',
      '  --cursor=*) cursor=$(printf %s "$a" | cut -d= -f2-) ;;',
      '  --since=@*) since=$(printf %s "$a" | cut -d@ -f2) ;;',
      '  --unit=*) unit=$(printf %s "$a" | cut -d= -f2-) ;;',
      "  esac",
      "done",
      "sid=''; seq=0",
      'if [ -n "$cursor" ]; then',
      "  sid=$(printf '%s\n' \"$cursor\" | tr ';' '\n' | sed -n 's/^s=//p')",
      "  seq=$((0x$(printf '%s\n' \"$cursor\" | tr ';' '\n' | sed -n 's/^i=//p')))",
      "fi",
      `exec awk -F'\t' -v cursor="$cursor" -v sid="$sid" -v seq="$seq" -v since="$since" -v unit="$unit" '`,
      'unit != "" && $4 != unit { next }',
      'since != "" && $3 < since * 1000000 { next }',
      'cursor != "" && !on { if ($1 == sid && $2 >= seq + 0) on = 1; else next }',
      '{ print $5 }\' "$store"',
      "",
    ].join("\n"),
    { mode: 0o755 },
  );
  return dir;
}

let journalSeq = 0;

/** Writes a line to the stand-in journal, as a unit would. */
function journal(tools: string, unit: string, message: string) {
  journalSeq++;
  const us = Date.now() * 1000;
  const entry = {
    __CURSOR: `s=e2e;i=${journalSeq.toString(16)};b=boot;t=${us.toString(16)}`,
    __REALTIME_TIMESTAMP: String(us),
    _BOOT_ID: "boot",
    _SYSTEMD_UNIT: unit,
    PRIORITY: "6",
    MESSAGE: message,
  };
  appendFileSync(join(tools, "journal.tsv"), `e2e\t${journalSeq}\t${us}\t${unit}\t${JSON.stringify(entry)}\n`);
}

// An admin adds a drain of the system log for every server, with a passkey,
// and a line the journal writes arrives at the sink (ADR 0141 slice 4a).
async function systemLogFlow(
  page: Page,
  dir: string,
  shoot: (page: Page, name: string) => Promise<void>,
  form: ReturnType<Page["getByRole"]>,
  review: ReturnType<Page["getByRole"]>,
  done: ReturnType<Page["getByRole"]>,
  tools: string,
) {
  const received: string[] = [];
  const labels: string[] = [];
  const sink = createServer(
    { key: readFileSync(join(dir, "key.pem")), cert: readFileSync(join(dir, "ca.pem")) },
    (req, res) => {
      if (req.method === "GET") {
        res.writeHead(403).end();
        return;
      }
      const chunks: Buffer[] = [];
      req.on("data", (chunk: Buffer) => chunks.push(chunk));
      req.on("end", () => {
        const body = JSON.parse(gunzipSync(Buffer.concat(chunks)).toString());
        for (const stream of body.streams) {
          labels.push(stream.stream.dockwell_source);
          for (const row of stream.values) received.push(row[1]);
        }
        res.writeHead(204).end();
      });
    },
  );
  await new Promise<void>((ready) => sink.listen(0, "127.0.0.1", ready));
  const address = sink.address();
  if (!address || typeof address === "string") throw new Error("no journal receiver");
  const drains = page.getByRole("region", { name: "Log and metric drains" }).locator(".drain-row");
  try {
    // A passkey in this browser, which applying the plan asks for: the
    // stand signed in with a one-time link, which offers to add one.
    const cdp = await page.context().newCDPSession(page);
    await cdp.send("WebAuthn.enable", { enableUI: false });
    await cdp.send("WebAuthn.addVirtualAuthenticator", {
      options: {
        protocol: "ctap2",
        transport: "internal",
        hasResidentKey: true,
        hasUserVerification: true,
        isUserVerified: true,
        automaticPresenceSimulation: true,
      },
    });
    await page.goto(new URL("/profile", page.url()).href);
    await page.getByRole("button", { name: "Add passkey" }).first().click({ timeout: 15000 });
    await page.getByRole("region", { name: "Passkeys" }).getByRole("listitem").nth(1).waitFor({ timeout: 15000 });

    // Two drains a server: the JSON lines drain makes way.
    await page.goto(new URL("/settings/integrations", page.url()).href);
    await drains.filter({ hasText: "app-lines" }).getByRole("button", { name: "Manage" }).click();
    await page.getByRole("dialog", { name: "app-lines", exact: true }).getByRole("button", { name: "Remove" }).click();
    await review.getByRole("button", { name: /^Delete app-lines/ }).click({ timeout: 30000 });
    await done.click({ timeout: 30000 });

    await page.getByRole("button", { name: "Add drain", exact: true }).click({ timeout: 15000 });
    await form.getByLabel("Connection name").fill("journal-store");
    await form.getByLabel("Ingest URL").fill(`https://192.0.2.1:${address.port}/loki/api/v1/push`);
    await form.getByLabel("Password or token").fill("stand-journal-key");
    await form.getByLabel("Project").selectOption({ label: "Every project" });
    await form.getByText("Check passed", { exact: true }).waitFor({ timeout: 15000 });
    await form.getByRole("button", { name: "Review connection" }).click();
    await review.getByRole("button", { name: /^Apply plan/ }).click({ timeout: 30000 });
    await done.click({ timeout: 30000 });
    await form.getByLabel("Name").fill("server-logs");
    const apps = form.getByRole("switch", { name: /^App logs/ });
    if (await apps.isChecked()) await apps.click();
    const metrics = form.getByRole("switch", { name: /^Metrics/ });
    if (await metrics.isChecked()) await metrics.click();
    await form.getByRole("switch", { name: /^System log/ }).click();
    await form.getByRole("switch", { name: /^Activity/ }).click();
    await form.getByRole("switch", { name: /^Audit log/ }).click();
    await form.getByLabel("Servers").waitFor();
    await form.getByText("Check passed", { exact: true }).waitFor({ timeout: 20000 });
    await shoot(page, "drain-system-sheet");
    // Access logs' options are under More: client addresses masked and no
    // query strings by default. The stand runs no ingress, so it's left off.
    await form.getByRole("switch", { name: /^Access logs/ }).click();
    await form.getByText("More", { exact: true }).click();
    if ((await form.getByLabel("Client addresses").inputValue()) !== "masked")
      throw new Error("client addresses aren't masked by default");
    if (await form.getByRole("switch", { name: /^Query strings/ }).isChecked())
      throw new Error("query strings are sent by default");
    await shoot(page, "drain-access-options");
    await form.getByRole("switch", { name: /^Access logs/ }).click();
    await form.getByRole("button", { name: "Review plan", exact: true }).click();
    const plan = review.filter({ hasText: /Send the system log from / });
    await plan.waitFor({ timeout: 30000 });
    const words = await plan.innerText();
    if (/(env|svc|srv|prj)_/.test(words) || !words.includes("1 server sends logs")) throw new Error(words);
    if (!words.includes("Two drains share this connection")) throw new Error(words);
    await shoot(page, "drain-system-plan");
    // Applying it asks the passkey, an admin's own change included.
    await plan.getByRole("button", { name: /^Apply plan/ }).click();
    await done.click({ timeout: 60000 });

    await page.goto(new URL("/settings/integrations", page.url()).href);
    const row = drains.filter({ hasText: "System log" });
    await drains
      .filter({ hasText: "server-logs-events" })
      .getByText("Sending", { exact: true })
      .waitFor({ timeout: 75000 });
    await row.getByText("Sending", { exact: true }).waitFor({ timeout: 75000 });
    // The drain starts from now: a line written after its first read arrives.
    for (let i = 0; i < 150 && !received.some((line) => line.includes("journal-e2e")); i++) {
      if (i % 10 === 0) journal(tools, "cron.service", `journal-e2e ran the hourly jobs ${i}`);
      await new Promise((resolve) => setTimeout(resolve, 200));
    }
    if (!received.some((line) => line.includes("journal-e2e")))
      throw new Error(`no journal line at the sink (${received.length} lines)`);
    if (!labels.includes("journal")) throw new Error(`the journal's lines came labelled ${labels.join(", ")}`);
    for (let i = 0; i < 100 && !(labels.includes("activity") && labels.includes("audit-log")); i++)
      await new Promise((resolve) => setTimeout(resolve, 200));
    if (!labels.includes("activity") || !labels.includes("audit-log"))
      throw new Error(`Missing control records: ${labels.join(", ")}`);
    await shoot(page, "drain-system-row");
    await row.getByRole("button", { name: "Manage" }).click();
    const edit = page.getByRole("dialog", { name: "server-logs", exact: true });
    for (const name of [/^Activity/, /^Audit log/, /^System log/]) {
      if (!(await edit.getByRole("switch", { name }).isChecked())) throw new Error(`Missing paired source ${name}`);
    }
    await edit.getByRole("button", { name: "Cancel" }).click();
  } finally {
    sink.closeAllConnections();
    sink.close();
  }
}

// Presentation fixtures for states the TLS stand cannot safely induce,
// e.g. a lost checkpoint. Keep these downstream of all delivery assertions.
async function healthShots(page: Page, shoot: (page: Page, name: string) => Promise<void>) {
  const rpc = /\/ListDrains(?:\?|$)/;
  const res = await page.request.get(new URL("/v1/servers", page.url()).href);
  const { servers } = (await res.json()) as { servers: { id: string; name: string }[] };
  const own = servers[0];
  if (!own) throw new Error("The stand has no server");
  const allow = Buffer.concat([
    bytes(2, "svc_shop"),
    bytes(3, "srv_shop"),
    bytes(6, "web"),
    bytes(7, "default"),
    bytes(8, "staging"),
  ]);
  for (const code of [
    "sending",
    "behind",
    "day",
    "multi",
    "api",
    "held",
    "paused",
    "key",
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
    "no_cgroup",
    "lost",
    "skew",
    "syslog",
    "journal_gap",
    "pruned",
    "no_journal",
    "no_ingress",
  ]) {
    const spec = Buffer.concat([
      bytes(1, "log-store"),
      code === "pruned" ? bytes(2, "activity") : bytes(3, allow),
      number(6, Number(code === "paused")),
    ]);
    // The metric states ride on a sending status: the metrics' own code
    // (DrainStatus.metrics 10, DrainMetrics.code 5 and lost_minutes 3) or
    // the clock's skew (11).
    const metric = ["no_cgroup", "lost", "skew"].includes(code);
    const extra = !metric
      ? []
      : code === "skew"
        ? [number(11, 180), bytes(10, bytes(5, "sending"))]
        : [bytes(10, Buffer.concat([number(3, 12), bytes(5, code)]))];
    const status = (server: string, state: string, lag = 0) =>
      bytes(
        6,
        Buffer.concat([
          bytes(2, code === "pruned" ? "" : server),
          ...(code === "pruned"
            ? [bytes(8, Buffer.concat([bytes(1, "activity"), number(7, 12), number(9, 1720000000)]))]
            : []),
          bytes(3, metric ? "sending" : state),
          number(5, lag),
          number(6, Number(lag > 0)),
          ...extra,
        ]),
      );
    const lag = code === "behind" ? 11 : code === "day" ? 86400 : 0;
    const info = Buffer.concat([
      bytes(1, "drn_shop"),
      bytes(2, "app-logs"),
      bytes(3, spec),
      bytes(4, "logs.example.com"),
      bytes(5, code === "syslog" ? "Syslog" : "Loki"),
      number(8, Number(code === "held")),
      ...(code === "empty"
        ? []
        : code === "multi"
          ? [status("srv_shop", "waiting"), status(own.id, "key"), status("srv_other", "sending")]
          : [status("srv_shop", lag ? "sending" : code === "syslog" ? "gap" : code, lag)]),
    ]);
    await page.route(rpc, (route) => route.fulfill({ contentType: "application/proto", body: bytes(1, info) }));
    await page.goto(new URL("/settings/integrations", page.url()).href);
    const fixture = page
      .getByRole("region", { name: "Log and metric drains" })
      .locator(".drain-row")
      .filter({ hasText: "logs.example.com" });
    await fixture.waitFor({ timeout: 15000 });
    if (code === "pruned") {
      await fixture.getByText(/12 records expired after 30 days.*2024/).waitFor();
      if (await fixture.getByRole("button", { name: "Raise pace" }).count())
        throw new Error("Caught-up drain offers Raise pace");
    }
    if (code === "multi") {
      await fixture.getByText(`Key refused on ${own.name}`, { exact: true }).waitFor({ timeout: 15000 });
      await fixture.getByText("+1 more", { exact: true }).waitFor({ timeout: 15000 });
    }
    await shoot(page, `drain-state-${code}`);
    await page.unroute(rpc);
  }
}

// The shared sign-in stand checks the second way into the sheet. The Logs
// stand above provisions an isolated TLS receiver and exercises delivery.
export const flow: Flow = {
  order: 90.5,
  shard: 2,
  run: async (page, { origin, step, shoot }) => {
    step("open the log destination sheet from Integrations");
    await page.goto(`${origin}/settings/integrations`);
    const section = page.getByRole("region", { name: "Log and metric drains" });
    await section.getByRole("button", { name: "Add drain" }).click();
    const form = page.getByRole("dialog", { name: "Add drain", exact: true });
    await form.getByLabel("Ingest URL").waitFor();
    await shoot(page, "drain-settings");
    await page.keyboard.press("Escape");
    await form.waitFor({ state: "hidden" });
  },
};
