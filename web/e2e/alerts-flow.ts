// SPDX-License-Identifier: AGPL-3.0-only

// Alerts' channels, as Alerts-Channels.dc.html has them: reached from the rail, a
// webhook added and tested before it's planned, its plan saying nothing of what
// signs in, a test from the list, what was sent, a change that moves it refused
// its kept secret, and the tab on a phone. The webhook is a server this flow
// starts on this machine, so nothing leaves it. Then an alert as Alerts.dc.html
// has it: an app's check fails as the flow starts, so its alert has fired by the
// end, and the card takes an acknowledgement, says who has it, and gives it back.

import { mkdirSync, writeFileSync } from "node:fs";
import { createServer, type IncomingMessage } from "node:http";
import type { AddressInfo } from "node:net";
import { networkInterfaces } from "node:os";
import { join } from "node:path";
import { setTimeout } from "node:timers/promises";

import type { Page } from "playwright-core";

import { type DockerProbe, dockerHealth, dockerPrint } from "./docker-probe.ts";
import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";

interface AlertsFlowOptions {
  origin: string;
  step: (message: string) => void;
  shoot: (page: Page, name: string) => Promise<void>;
  /** Says what the fake Docker Engine runs, and its socket. */
  docker: DockerProbe;
  socket: string;
  cgroups: string;
}

function fail(message: string): never {
  throw new Error(message);
}

interface Hooked {
  path: string;
  signature: string;
  body: { status?: string; title?: string };
}

/** A webhook on this machine, which keeps what it's sent. */
async function hook() {
  const got: Hooked[] = [];
  let status = 202;
  const read = (req: IncomingMessage) =>
    new Promise<string>((resolve) => {
      let body = "";
      req.on("data", (chunk) => {
        body += chunk;
      });
      req.on("end", () => resolve(body));
    });
  const server = createServer((req, res) => {
    void read(req).then((body) => {
      got.push({
        path: req.url ?? "",
        signature: String(req.headers["dockwell-signature"] ?? ""),
        body: JSON.parse(body || "{}"),
      });
      res.writeHead(status).end();
    });
  });
  // A test of a channel never reaches the control server's own addresses, so the far
  // end listens on this machine's address on its private network, as a webhook on
  // the install's own network would.
  const host = privateAddress();
  await new Promise<void>((resolve) => server.listen(0, host, resolve));
  const { port } = server.address() as AddressInfo;
  return {
    host,
    url: `http://${host}:${port}`,
    got,
    replyWith(code: number) {
      status = code;
    },
    close: () => new Promise<void>((resolve) => server.close(() => resolve())),
  };
}

/** This machine's IPv4 address on a private network, which a test of a channel may reach. */
function privateAddress(): string {
  const all = Object.values(networkInterfaces()).flatMap((list) => list ?? []);
  const found = all.find(
    (a) =>
      a.family === "IPv4" &&
      !a.internal &&
      /^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.)/.test(a.address),
  );
  return found?.address ?? fail("this machine has no address on a private network for the flow's webhook to listen on");
}

export async function alertsFlow(page: Page, { origin, step, shoot, docker, socket, cgroups }: AlertsFlowOptions) {
  step("alerts: create an app and deploy a second revision before its check fails");
  await atWidth(page, { width: 1440, height: 900 });
  // This app has its own Docker health fixture. The HTTP check used by the plan
  // flow stops answering when that flow exits and can leave an incident open.
  await page.goto(`${origin}/apps/new?source=image`);
  const app = page.getByRole("dialog", { name: "New app" });
  await app.getByRole("radio", { name: "Compose" }).click();
  await app.getByLabel("Compose file").fill(`services:
  alert-check:
    image: nginx:1.27-alpine
    healthcheck:
      test: ["CMD", "true"]
`);
  await app.getByRole("textbox", { name: /^Project name/ }).fill("alert-check");
  await app.getByRole("button", { name: "Review plan" }).click();
  await page
    .getByRole("dialog", { name: "Review plan" })
    .getByRole("button", { name: /Apply plan/ })
    .click();
  await page.getByRole("button", { name: /^Open alert-check/ }).click({ timeout: 90_000 });
  await page.waitForURL(/\/apps\/svc_[^/]+(?:\/|$)/);
  const serviceId = new URL(page.url()).pathname.split("/")[2];
  if (!serviceId?.startsWith("svc_")) fail("the alert-check app's page didn't name its service");
  const deploy = async (image: string, summary: string) => {
    const changeId = await page.evaluate(
      async ({ serviceId, image, summary }) => {
        const res = await fetch("/dockwell.v1.ServiceService/DeployService", {
          method: "POST",
          headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
          body: JSON.stringify({ id: serviceId, image, summary }),
        });
        if (!res.ok) throw new Error(await res.text());
        return ((await res.json()) as { change: { id: string } }).change.id;
      },
      { serviceId, image, summary },
    );
    await page.goto(`${origin}/changes/${changeId}`);
    await page
      .getByRole("dialog", { name: "Review plan" })
      .getByRole("button", { name: /Apply plan/ })
      .click();
    return changeId;
  };
  const summary = "Deploy alert-check before the incident";
  const changeId = await deploy("nginx:1.28-alpine", summary);
  // The sheet also offers Done on failed deploys. Establish a successful
  // revision before injecting runtime ill health into its container.
  const appliedBy = Date.now() + 90_000;
  for (;;) {
    const res = await page.request.get(`${origin}/v1/changes/${changeId}`);
    if (!res.ok()) fail(await res.text());
    const { change } = (await res.json()) as { change: { state: string; error?: string } };
    if (change.state === "CHANGE_STATE_APPLIED") break;
    if (change.state === "CHANGE_STATE_FAILED") fail(change.error || "the fixture deploy failed");
    if (Date.now() >= appliedBy) fail(`the fixture deploy stayed ${change.state}`);
    await setTimeout(500);
  }
  const sick = (await docker()).find(
    (c) => c.service === "alert-check" && c.running && c.image === "nginx:1.28-alpine",
  );
  if (!sick) fail("the second revision of alert-check isn't running");
  const dir = join(cgroups, "system.slice", `docker-${sick.id}.scope`);
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, "memory.current"), String(64 * 1024 * 1024));
  writeFileSync(join(dir, "memory.max"), String(256 * 1024 * 1024));
  let usec = 0;
  const cpu = setInterval(() => {
    usec += 250_000;
    writeFileSync(join(dir, "cpu.stat"), `usage_usec ${usec}\n`);
  }, 1_000);
  const far = await hook();
  try {
    // The app-down rule waits two minutes, which the channel steps below fill.
    await dockerHealth(socket, sick.id, "unhealthy", "the database refuses connections");
    step("alerts: the rail leads to Alerts, whose rules came with the install");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/`);
    await page.getByRole("navigation", { name: "Main" }).getByRole("link", { name: "Alerts" }).click();
    await page.getByRole("heading", { level: 1, name: "Alerts" }).waitFor();
    await page.getByRole("link", { name: /Rules/ }).click();
    const rules = page.getByRole("table", { name: "Alert rules" });
    await rules.getByRole("row", { name: /server\.connected == false/ }).waitFor();
    // A header and the twenty-four rules an install starts with, the restore checks' two among them (ADR 0068),
    // the one for a catalog that can't follow its branch (ADR 0077), an app's
    // update, which starts off (ADR 0079), a domain gone from Cloudflare (ADR 0104),
    // an app that can't reach its database on another server (ADR 0134), and a DNS
    // move that stalls or loses a provider's answers, fully or in part (ADR 0138, section 8),
    // stale owner-kept records (ADR 0143), a cloud server that needs review (ADR 0146), and an automatic
    // change that waits for a server to serve a domain (ADR 0147).
    await rules.getByRole("row", { name: /backup\.drill == failed/ }).waitFor();
    await rules.getByRole("row", { name: /backup\.drill\.passed > 2 periods ago/ }).waitFor();
    await rules.getByRole("row", { name: /catalog\.source\.commit != branch/ }).waitFor();
    await rules
      .getByRole("row", { name: /service\.update != none/ })
      .getByText("Off")
      .waitFor();
    await rules.getByRole("row", { name: /cloudflare\.published != written/ }).waitFor();
    await rules.getByRole("row", { name: /replica\.stopped or replica\.lag_seconds > 30/ }).waitFor();
    await rules.getByRole("row", { name: /link\.reach != ok/ }).waitFor();
    await rules.getByRole("row", { name: /dns\.move\.waiting_on != none/ }).waitFor();
    await rules.getByRole("row", { name: /dns\.move\.provider\.answers == none/ }).waitFor();
    await rules.getByRole("row", { name: /dns\.move\.provider\.answers == some/ }).waitFor();
    await rules.getByRole("row", { name: /drain-failing/ }).waitFor();
    await rules.getByRole("row", { name: /dns\.owner\.stale/ }).waitFor();
    await rules.getByRole("row", { name: /cloud-needs-review/ }).waitFor();
    await rules.getByRole("row", { name: /fleet\.change\.refused >= 30m/ }).waitFor();
    if ((await rules.getByRole("row").count()) !== 25)
      fail("Rules doesn't list the twenty-four rules an install starts with");
    if ((await rules.getByRole("row", { name: /check\.state == down/ }).count()) !== 1)
      fail("Rules doesn't list Address down, which tells the channels when a watched address stops answering");

    step("alerts: a rule changes from its row, as a plan: disk-full says it again weekly");
    // Only how often it repeats, so nothing later in the flow fires that wouldn't have.
    await rules.getByRole("row", { name: /disk\.percent/ }).click();
    const ruleSheet = page.getByRole("dialog");
    await ruleSheet.getByRole("combobox", { name: "While it lasts, say it again" }).selectOption("168h");
    await shoot(page, "alerts-rule");
    await ruleSheet.getByRole("button", { name: "Review plan" }).click();
    const rulePlan = page.locator(".plan-sheet");
    await rulePlan.getByRole("button", { name: /Apply plan/ }).click();
    await page.getByRole("button", { name: "Done", exact: true }).click({ timeout: 30_000 });
    await rules.getByRole("row", { name: /disk\.percent/ }).click();
    const weekly = await page
      .getByRole("dialog")
      .getByRole("combobox", { name: "While it lasts, say it again" })
      .inputValue({ timeout: 20_000 });
    if (weekly !== "168h") fail(`disk-full repeats every ${weekly} after the plan applied, not weekly`);
    await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click();

    step("alerts: with nowhere to send, Channels says so, and adds one");
    await page.getByRole("link", { name: /Channels/ }).click();
    await page.getByText("Nowhere to send alerts yet", { exact: true }).waitFor();
    await shoot(page, "alerts-channels-empty");
    await page.getByRole("button", { name: "Add channel" }).click();
    const sheet = page.getByRole("dialog", { name: "Add a channel" });
    await sheet.getByRole("combobox", { name: "Sends to" }).selectOption("webhook");
    // The name comes from the type; another is a step away, under Advanced.
    await sheet.getByRole("button", { name: "Advanced" }).click();
    await sheet.getByRole("textbox", { name: "Name" }).fill("ops-hook");
    await sheet.getByRole("textbox", { name: "URL" }).fill(`${far.url}/hook?token=e2e-t0ken`);
    await sheet.getByLabel(/^Signing secret/).fill("e2e-s3cret");
    await shoot(page, "alerts-channel-sheet");

    step("alerts: a test sends what the form holds before anything is planned, and says what came back");
    await sheet.getByRole("button", { name: "Send a test" }).click();
    await sheet.getByText("The test arrived", { exact: true }).waitFor({ timeout: 20_000 });
    await sheet.getByText("The receiver accepted the message (202).").waitFor();
    const first = far.got.at(-1);
    if (first?.body.status !== "test" || !first.signature.startsWith("t=") || !first.path.includes("e2e-t0ken")) {
      fail(`the webhook got ${JSON.stringify(far.got)}, want a signed test`);
    }

    step("alerts: its plan says nothing of what signs in, and applies");
    await sheet.getByRole("button", { name: "Review plan" }).click();
    const plan = page.locator(".plan-sheet");
    const apply = plan.getByRole("button", { name: /Apply plan/ });
    await apply.waitFor({ timeout: 30_000 });
    const said = await plan.innerText();
    if (said.includes("e2e-t0ken") || said.includes("e2e-s3cret")) fail("the plan shows what signs in to the webhook");
    await apply.click();
    await plan.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
    await plan.getByRole("button", { name: "Done" }).click();

    step("alerts: the channel is listed with its host alone, and tested from the list");
    const table = page.getByRole("table", { name: "Alert channels" });
    const row = table.getByRole("row", { name: /ops-hook/ });
    await row.waitFor({ timeout: 15_000 });
    if ((await row.innerText()).includes("e2e-t0ken")) fail("the list shows the webhook's token");
    await row.getByText(far.host, { exact: false }).waitFor();
    await row.getByRole("button", { name: "Send a test to ops-hook" }).click();
    await page.getByText("The test reached ops-hook", { exact: true }).waitFor({ timeout: 20_000 });
    await row.getByText("Delivered", { exact: true }).waitFor({ timeout: 15_000 });
    await page.getByRole("table", { name: "Messages sent lately" }).getByText("Test message").first().waitFor();
    await page.getByRole("region", { name: "Routing" }).getByText("ops-hook").first().waitFor();
    await shoot(page, "alerts-channels");

    step("alerts: the last outcome wraps within its desktop cell and opens in full");
    far.replyWith(403);
    await row.getByRole("button", { name: "Send a test to ops-hook" }).click();
    const last = row.locator(".alerts-channel-last");
    await last.getByText(/The receiver refused the message \(403\)/).waitFor({ timeout: 20_000 });
    far.replyWith(202);
    for (const width of [1440, 1280, 1024]) {
      await atWidth(page, { width, height: 900 });
      const fits = await last.evaluate((words) => {
        const actions = words.closest("tr")?.querySelector(".is-actions");
        const cell = words.closest("td");
        const style = getComputedStyle(words);
        const box = words.getBoundingClientRect();
        return (
          actions &&
          cell &&
          style.whiteSpace === "normal" &&
          style.webkitLineClamp === "none" &&
          words.scrollHeight <= words.clientHeight + 1 &&
          !words.textContent?.includes("The receiver said") &&
          words.scrollWidth <= words.clientWidth + 1 &&
          box.right <= cell.getBoundingClientRect().right &&
          box.right <= actions.getBoundingClientRect().left
        );
      });
      if (!fits) fail(`The last outcome overflows its column at ${width} px`);
    }
    await atWidth(page, { width: 1440, height: 900 });

    step("alerts: changing it keeps its secret, until it moves to another host");
    await row.click();
    const change = page.getByRole("dialog", { name: "Change ops-hook" });
    await change.getByText("The receiver refused the message (403). Check the receiver's settings.").waitFor();
    const lastDelivery = change.locator(".alerts-last-delivery");
    await lastDelivery.getByText("Failed", { exact: true }).waitFor();
    await lastDelivery.locator("time[datetime]").waitFor();
    const url = change.getByRole("textbox", { name: "URL" });
    if ((await url.inputValue()) !== "" || (await url.getAttribute("placeholder")) !== "Kept, sealed") {
      fail("the form shows what the webhook keeps sealed");
    }
    // Another host on the private network: the secret stays with the one it was for.
    await url.fill(`${far.url.replace(far.host, "10.255.255.1")}/hook`);
    await change.getByRole("button", { name: "Send a test" }).click();
    await change.getByText(/needs its secret again/).waitFor({ timeout: 20_000 });
    await shoot(page, "alerts-channel-moved");
    await change.getByRole("button", { name: "Close" }).first().click();

    step("alerts: on a phone, channels are a list with a test for each");
    await atWidth(page, { width: 390, height: 844 });
    await page.goto(`${origin}/alerts/channels`);
    await page.getByRole("button", { name: "Send a test to ops-hook" }).waitFor();
    const wide = await page.evaluate(() => document.documentElement.scrollWidth);
    if (wide > 390) fail(`Channels is ${wide} px wide on a 390 px phone`);
    await atWidth(page, { width: 1440, height: 900 });

    step("alerts: what's open is a card, which takes an acknowledgement with no plan and gives it back");
    // Wait for evaluation before opening the list. The rule's two minutes
    // and the next evaluation can outlast the channel steps above.
    const deadline = Date.now() + 240_000;
    let alertId: string;
    for (;;) {
      const { alerts } = await page.evaluate(async () => {
        const res = await fetch("/dockwell.v1.AlertService/ListAlerts", {
          method: "POST",
          headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
          body: JSON.stringify({ firingOnly: true }),
        });
        if (!res.ok) throw new Error(await res.text());
        return (await res.json()) as { alerts?: { id: string; subjectId: string; ruleName: string }[] };
      });
      const firing = alerts?.find((a) => a.subjectId === serviceId && a.ruleName === "app-down");
      if (firing) {
        alertId = firing.id;
        break;
      }
      if (Date.now() >= deadline) fail("the alert-check app's alert didn't fire");
      await setTimeout(1_000);
    }
    await page.goto(`${origin}/alerts`);
    const open = page.getByRole("region", { name: "Open", exact: true });
    const incidentPath = `/alerts/${alertId}`;
    const card = open.getByRole("article").filter({ has: page.locator(`a[href="${incidentPath}"]`) });
    await card.waitFor();
    await card.getByText("Not acknowledged").waitFor();
    await card.getByRole("button", { name: /^Acknowledge: alert-check fails its health check/ }).click();
    await card.getByText(/^Acknowledged by you /).waitFor();
    if (await page.getByRole("dialog").count()) fail("acknowledging opened a plan, and it's no change");
    await shoot(page, "alerts-acknowledged");
    await page.reload();
    await card.getByText(/^Acknowledged by you /).waitFor();
    await page.goto(`${origin}/activity`);
    await page
      .getByText("Acknowledged the alert: alert-check fails its health check", { exact: false })
      .first()
      .waitFor();
    await page.goto(`${origin}/alerts`);
    await card.getByRole("button", { name: /^Take back your acknowledgement of: alert-check/ }).click();
    await card.getByText("Not acknowledged").waitFor();

    step("alerts: incident evidence and the rollback plan fit at 1440 and 390");
    const evidenceLine = "ERROR database refused a connection";
    await dockerPrint(socket, sick.id, evidenceLine);
    for (const width of [1440, 390]) {
      await atWidth(page, { width, height: 900 });
      await page.goto(`${origin}${incidentPath}`);
      const evidence = page.getByRole("region", { name: "Incident evidence" });
      await evidence.getByRole("link", { name: summary, exact: true }).waitFor();
      await evidence.getByRole("heading", { name: "CPU", exact: true }).waitFor({ timeout: 45_000 });
      await evidence
        .locator(".incident-markers")
        .filter({ hasText: /Change at / })
        .waitFor();
      await evidence.locator(".dw-ts-marker").first().waitFor({ state: "attached" });
      await evidence.getByText(evidenceLine, { exact: true }).waitFor({ timeout: 45_000 });
      await evidence.getByRole("link", { name: "Full deploy log" }).waitFor();
      await evidence.getByRole("link", { name: "Logs at firing time" }).waitFor();
      await evidence.getByRole("link", { name: "Activity" }).waitFor();
      if ((await page.evaluate(() => document.documentElement.scrollWidth)) > width) {
        fail(`the incident page is wider than ${width} px`);
      }
      await shoot(page, `alert-incident-${width}`);
      await evidence.getByRole("button", { name: /^Roll back to r/ }).click();
      const rollback = page.getByRole("dialog", { name: "Review plan" });
      await rollback.getByRole("button", { name: /Apply plan/ }).waitFor({ timeout: 25_000 });
      await rollback
        .getByText(/^Roll back alert-check to r/)
        .first()
        .waitFor();
      await shoot(page, `alert-rollback-${width}`);
      await rollback.getByRole("button", { name: "Close", exact: true }).first().click();
      if (!(await docker()).some((c) => c.id === sick.id && c.running))
        fail("opening the rollback plan changed the app");
    }
    await atWidth(page, { width: 1440, height: 900 });

    step("alerts: Activity narrowed to the incident's app and time, where a cut list leads, and cleared");
    // A cut list links here with the list's own time (#979): the deploy before firing is in it.
    const { windowStart, alert } = await page.evaluate(async (id) => {
      const res = await fetch("/dockwell.v1.AlertService/GetAlertIncident", {
        method: "POST",
        headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
        body: JSON.stringify({ id }),
      });
      if (!res.ok) throw new Error(await res.text());
      return (await res.json()) as { windowStart: string; alert: { openTime: string } };
    }, alertId);
    const from = Date.parse(windowStart);
    const to = Date.parse(alert.openTime);
    await page.goto(`${origin}/activity?resource=${serviceId}&kind=changes&from=${from}&to=${to}`);
    await page.getByRole("row", { name: new RegExp(summary) }).waitFor();
    const remove = page.getByRole("button", { name: "Remove the time filter" });
    await remove.waitFor();
    await shoot(page, "activity-incident-time");
    // Narrowed to the minutes after firing, the deploy before it is gone.
    await page.goto(`${origin}/activity?resource=${serviceId}&kind=changes&from=${to + 1}`);
    await remove.waitFor();
    // Once the narrowed list has loaded, whether or not anything changed after firing.
    await page.getByText("Nothing matches these filters").or(page.getByRole("table")).first().waitFor();
    if (await page.getByRole("row", { name: new RegExp(summary) }).count()) {
      fail("Activity from after firing lists the deploy from before it");
    }
    await remove.click();
    await page.waitForURL((url) => !url.searchParams.has("from"));
    await page.getByRole("row", { name: new RegExp(summary) }).waitFor();

    step("alerts: a failed deploy and its automatic rollback both appear in the open incident");
    const failedSummary = "Deploy a failing image during the incident";
    const rollbackSummary = `Roll back ${failedSummary}`;
    await deploy("acme/app:unhealthy", failedSummary);
    await page
      .getByRole("heading", { name: "Couldn't deploy acme/app:unhealthy", exact: true })
      .waitFor({ timeout: 90_000 });
    await page.goto(`${origin}${incidentPath}`);
    const evidence = page.getByRole("region", { name: "Incident evidence" });
    const during = evidence.locator("section").filter({
      has: page.getByRole("heading", { name: "What has changed since it fired", exact: true }),
    });
    await during.getByRole("link", { name: failedSummary, exact: true }).waitFor();
    await during.getByRole("link", { name: rollbackSummary, exact: true }).waitFor();
    const changes = (await during.getByRole("link").allTextContents()).map((name) => name.trim());
    if (changes.length !== 2 || changes[0] !== rollbackSummary || changes[1] !== failedSummary) {
      fail(`incident changes should list the rollback before its failed deploy, got ${changes.join(", ")}`);
    }
  } finally {
    clearInterval(cpu);
    // The app is well again for the flows after this one, and its alert resolves.
    await dockerHealth(socket, sick.id, "healthy", "ok").catch(() => {});
    await far.close();
  }
}

/** Where sign-in.ts runs this among the flows, on the fake engine (flows.ts): after Settings. */
export const flow: Flow = { order: 92, shard: 3, run: (page, run) => alertsFlow(page, run) };
