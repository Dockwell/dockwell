// SPDX-License-Identifier: AGPL-3.0-only
// The fleet scheduler (ADR 0118), on a real control plane: three servers join, each
// with a fake Docker Engine of its own, so a replica on each is a container of its
// own. An app pinned to one server is scaled to three from its page, whose plan says
// why each server took one; then one of its servers is drained from its header menu,
// which moves its replica to the server left and cordons it, and Uncordon takes it
// back. The same pages fit a phone. It ends with the app deleted and the three servers
// removed, so later flows see the fleet as it was.
import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { existsSync, mkdirSync } from "node:fs";
import { dirname, join, resolve } from "node:path";

import type { Locator, Page } from "playwright-core";

import { fleetIngressStep } from "./fleet-ingress.ts";
import type { Flow, FlowRun } from "./flows.ts";
import { atWidth, onTop } from "./sheets.ts";

const SEEN_WITHIN = 30_000;
const NAMES = ["web-1", "web-2", "web-3"];
const APP = "spread";

/** Runs a cleanup step, whose failure says only that it couldn't. */
function quietly(run: () => unknown): void {
  try {
    run();
  } catch (err) {
    console.error(`fleet scheduler: cleanup couldn't finish a step: ${String(err).split("\n")[0]}`);
  }
}

function fail(message: string): never {
  throw new Error(message);
}

interface Placement {
  servers?: { serverId?: string; serverName?: string; replica?: boolean; reason?: string }[];
}

/** Applies the plan on top, and waits for it to end. */
async function applyPlan(page: Page, plan: Locator): Promise<void> {
  await plan.getByRole("button", { name: /^Apply plan/ }).click();
  const done = page.getByRole("dialog").last().getByRole("button", { name: "Done", exact: true });
  await done.waitFor({ timeout: 120_000 });
  await done.click();
}

/** Says where the page overflows a phone, if it does. */
async function fitsPhone(page: Page, what: string): Promise<void> {
  const wide = await page.evaluate(() => document.documentElement.scrollWidth);
  if (wide <= 390) return;
  const past = await page.evaluate(() =>
    [...document.querySelectorAll("main *")]
      .filter((el) => el.getBoundingClientRect().right > 391)
      .slice(-3)
      .map((el) => `${el.tagName.toLowerCase()}.${[...el.classList].join(".")} "${el.textContent?.slice(0, 40)}"`)
      .join("; "),
  );
  fail(`${what} is ${wide} px wide on a 390 px phone: ${past}`);
}

export async function fleetSchedulerFlow(
  page: Page,
  { origin, step, shoot, bin, data, env }: Pick<FlowRun, "origin" | "step" | "shoot" | "bin" | "data" | "env">,
): Promise<void> {
  const fake = join(dirname(resolve(bin)), "fakedocker");
  if (!existsSync(fake)) fail(`the scheduler's flow needs ${fake}, which make e2e builds`);
  const clean = { ...process.env, ...env, DOCKWELL_DATA_DIR: "", DOCKWELL_URL: "", DOCKWELL_TOKEN: "" };
  const cli = (...args: string[]) =>
    execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], {
      encoding: "utf8",
      env: {
        ...process.env,
        ...env,
        USER: "mira",
        DOCKWELL_URL: "",
        DOCKWELL_TOKEN: "",
        XDG_CONFIG_HOME: join(data, "cli-config"),
      },
    });
  const started: ChildProcess[] = [];
  const ids = new Map<string, string>();
  const removed = new Set<string>();
  let appGone = false;
  try {
    step("fleet scheduler: three servers join, each with a Docker Engine of its own");
    cli("login", "--local");
    for (const name of NAMES) {
      const dockerDir = join(data, `${name}-docker`);
      mkdirSync(dockerDir, { recursive: true });
      const docker = spawn(fake, [dockerDir], { stdio: ["ignore", "pipe", "inherit"], env: process.env });
      started.push(docker);
      const socket = await new Promise<string>((done, refused) => {
        const silent = setTimeout(() => refused(new Error(`${fake} said nothing for 15 s`)), 15_000);
        docker.stdout?.once("data", (b: Buffer) => {
          clearTimeout(silent);
          done(b.toString().trim());
        });
        docker.once("exit", (code) => refused(new Error(`${fake} ended with ${code}`)));
      });
      const ticket = /dockwell join (\S+)/.exec(cli("token", "create"))?.[1] ?? fail("token create printed no ticket");
      const agentData = join(data, `${name}-agent`);
      execFileSync(bin, ["join", "--data-dir", agentData, "--name", name, ticket], { encoding: "utf8", env: clean });
      started.push(
        spawn(bin, ["run", "--data-dir", agentData, "--log-format", "json"], {
          stdio: "ignore",
          env: { ...clean, DOCKER_HOST: `unix://${socket}` },
        }),
      );
    }
    for (let i = 0; i < 200 && ids.size < NAMES.length; i++) {
      const listed = JSON.parse(cli("servers", "list", "--json")) as {
        servers?: { id?: string; name?: string; connection?: string }[];
      };
      for (const s of listed.servers ?? []) {
        if (s.name && NAMES.includes(s.name) && s.connection === "CONNECTION_CONNECTED" && s.id) ids.set(s.name, s.id);
      }
      if (ids.size < NAMES.length) await page.waitForTimeout(300);
    }
    if (ids.size < NAMES.length) fail(`only ${[...ids.keys()].join(", ")} connected`);
    const first = ids.get("web-1") ?? fail("no web-1");
    // An image the stand's registry describes, so Dockwell can read that it keeps no data.
    cli("services", "create", APP, "--project", "default", "--on", first, "--app-image", "nginx:1.28", "--yes");

    step("fleet scheduler: the app's page scales it to three, and the plan says why each server took one");
    await atWidth(page, { width: 1440, height: 900 });
    await page.goto(`${origin}/apps`);
    await page.getByRole("link", { name: APP, exact: true }).first().click({ timeout: SEEN_WITHIN });
    const replicas = page.getByRole("region", { name: "Replicas" });
    await replicas.waitFor({ timeout: SEEN_WITHIN });
    const appPage = page.url();
    await replicas.getByText("Pinned to 1 server", { exact: true }).waitFor({ timeout: SEEN_WITHIN });
    await replicas.getByRole("radio", { name: "Auto" }).click();
    const more = replicas.getByRole("button", { name: "More replicas" });
    await more.click();
    await more.click();
    await replicas.locator(".replicas-number").getByText("3", { exact: true }).waitFor();
    // The live check answers for 3 a moment later, with two servers that gain one.
    await replicas.getByText("Gains a replica").nth(1).waitFor({ timeout: SEEN_WITHIN });
    if ((await replicas.getByText("Gains a replica").count()) !== 2) {
      fail(`scaling to 3 from 1 doesn't show two servers gaining one: ${await replicas.innerText()}`);
    }
    await shoot(page, "fleet-scheduler-scale");
    await replicas.getByRole("button", { name: "Review plan" }).click();
    const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
    await plan
      .getByText(new RegExp(`${APP} runs on \\S+: no replica of ${APP} yet`))
      .first()
      .waitFor({ timeout: SEEN_WITHIN });
    await shoot(page, "fleet-scheduler-scale-plan");
    await applyPlan(page, plan);
    let placed: Placement = {};
    for (let i = 0; i < 100; i++) {
      placed = JSON.parse(cli("services", "placement", APP, "--project", "default", "--json")) as Placement;
      if ((placed.servers ?? []).filter((s) => s.replica).length === 3) break;
      await page.waitForTimeout(300);
    }
    const runsOn = (placed.servers ?? []).filter((s) => s.replica);
    if (runsOn.length !== 3) fail(`after scaling, ${APP} runs on ${JSON.stringify(placed)}`);
    await replicas.getByText("3 wanted").waitFor({ timeout: SEEN_WITHIN });
    await shoot(page, "fleet-scheduler-scaled");
    const drained =
      runsOn.find((s) => s.serverName && NAMES.includes(s.serverName)) ?? fail(`no joined server runs ${APP}`);

    // A domain served from every server, on these three replicas (ADR 0120).
    await fleetIngressStep(page, { origin, step, shoot, fitsPhone, app: APP, replicas: runsOn, drained });

    step("fleet scheduler: draining a server moves its replica off it and cordons it, and Uncordon takes it back");
    const drainedName = drained.serverName ?? "";
    await page.goto(`${origin}/servers/${drained.serverId}`);
    await page.getByRole("button", { name: `Actions for ${drainedName}` }).click({ timeout: SEEN_WITHIN });
    await page.getByRole("menuitem", { name: "Drain" }).click();
    const drain = onTop(page.getByRole("dialog", { name: "Review plan" }));
    await drain
      .getByText(`leaves ${drainedName}: draining`, { exact: false })
      .first()
      .waitFor({ timeout: SEEN_WITHIN });
    await drain.getByText(`${drainedName} stays cordoned once drained`, { exact: false }).waitFor();
    await shoot(page, "fleet-scheduler-drain-plan");
    await applyPlan(page, drain);
    const header = page.locator(".server-page");
    await header.getByText("Cordoned", { exact: true }).first().waitFor({ timeout: 60_000 });
    for (let i = 0; i < 100; i++) {
      placed = JSON.parse(cli("services", "placement", APP, "--project", "default", "--json")) as Placement;
      const now = (placed.servers ?? []).filter((s) => s.replica);
      if (now.length === 3 && !now.some((s) => s.serverId === drained.serverId)) break;
      await page.waitForTimeout(300);
    }
    const after = (placed.servers ?? []).filter((s) => s.replica);
    if (after.length !== 3 || after.some((s) => s.serverId === drained.serverId)) {
      fail(`after the drain, ${APP} runs on ${JSON.stringify(placed)}`);
    }
    await shoot(page, "fleet-scheduler-drained");
    await page.goto(`${origin}/servers`);
    const row = page.getByRole("row", { name: new RegExp(`^${drainedName}\\b`) });
    await row.getByText("Cordoned", { exact: true }).waitFor({ timeout: SEEN_WITHIN });
    await shoot(page, "fleet-scheduler-servers-cordoned");

    step("fleet scheduler: on a phone, the app's replicas and Servers fit");
    await atWidth(page, { width: 390, height: 844 });
    await page.goto(appPage);
    await page.getByRole("region", { name: "Replicas" }).getByText("3 wanted").waitFor({ timeout: SEEN_WITHIN });
    await fitsPhone(page, "The app's page");
    await shoot(page, "fleet-scheduler-phone-app");
    await page.goto(`${origin}/servers`);
    await page.locator("h1").first().waitFor();
    // Four servers' private network is one line, so the list stays in view, with each server a tap away.
    const network = page.getByRole("region", { name: "Private network" });
    await network.getByRole("button", { name: "Show each server" }).waitFor({ timeout: SEEN_WITHIN });
    const tall = (await network.boundingBox())?.height ?? 0;
    if (tall > 240) fail(`on a phone, the private network card is ${tall} px tall with four servers`);
    await fitsPhone(page, "Servers");
    await shoot(page, "fleet-scheduler-phone-servers");
    await atWidth(page, { width: 1440, height: 900 });

    // The row says it's cordoned, as a tag; the way back is in its menu, as on the server's page.
    await page.goto(`${origin}/servers`);
    await row.getByRole("button", { name: `Actions for ${drainedName}` }).click({ timeout: SEEN_WITHIN });
    await page.getByRole("menuitem", { name: "Uncordon" }).click();
    const back = onTop(page.getByRole("dialog", { name: "Review plan" }));
    await back.getByText(`${drainedName} may take replicas again`, { exact: false }).waitFor({ timeout: SEEN_WITHIN });
    await applyPlan(page, back);
    await row.getByText("Cordoned", { exact: true }).waitFor({ state: "detached", timeout: SEEN_WITHIN });
    await shoot(page, "fleet-scheduler-uncordoned");

    step("fleet scheduler: the app goes, and the three servers leave the fleet");
    cli("services", "delete", APP, "--project", "default", "--yes");
    appGone = true;
    for (const name of NAMES) {
      const id = ids.get(name) ?? "";
      await page.goto(`${origin}/servers/${id}`);
      await page.getByRole("button", { name: `Actions for ${name}` }).click({ timeout: SEEN_WITHIN });
      await page.getByRole("menuitem", { name: "Remove from fleet" }).click();
      // What it still runs, such as its network, is left running, the default.
      const choosing = page.getByRole("dialog", { name: "Remove server" });
      const review = choosing.getByRole("button", { name: "Plan removal" });
      if (await review.isVisible({ timeout: 2_000 }).catch(() => false)) await review.click();
      const removal = onTop(page.getByRole("dialog", { name: "Review plan" }));
      const leave = removal.getByRole("button", { name: `Remove ${name}` });
      await leave.waitFor({ timeout: SEEN_WITHIN });
      await leave.click();
      const left = page.getByRole("dialog").last().getByRole("button", { name: "Done", exact: true });
      await left.waitFor({ timeout: 60_000 });
      await left.click();
      await page.waitForURL(/\/servers(\?|$)/, { timeout: SEEN_WITHIN });
      removed.add(name);
    }
  } finally {
    // A failure partway leaves no app and no extra servers behind it, as far as the
    // CLI can take them, so later flows see the fleet as it was and a failure stays
    // here (the review's N4).
    if (!appGone) quietly(() => cli("services", "delete", APP, "--project", "default", "--yes"));
    for (const name of NAMES) {
      const id = ids.get(name);
      if (id && !removed.has(name)) quietly(() => cli("servers", "remove", "--server-id", id, "--yes"));
    }
    for (const p of started.reverse()) p.kill("SIGKILL");
  }
}

/** Where sign-in.ts runs this among the flows (flows.ts): after loading's, before the second server leaves. */
export const flow: Flow = { order: 98, shard: 2, run: (page, run) => fleetSchedulerFlow(page, run) };
