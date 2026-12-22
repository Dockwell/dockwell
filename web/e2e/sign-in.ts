// SPDX-License-Identifier: AGPL-3.0-only

// Claims a fresh install, signs out and signs in again in headless Chromium,
// against a real `dockwell run` on a temporary data directory, with the
// DevTools virtual authenticator standing in for Touch ID. It adds a second
// passkey, from a second authenticator, confirmed with the first: a
// step-up, as every change to how you sign in takes. Then it turns on
// codes, signs in with a recovery code, opens a link from `dockwell recover`
// on a phone, and signs that phone out from the first browser. It makes an
// API token in the panel, calls REST and Connect with it as a script would,
// makes a project with a plan and undoes it, and revokes the token. Then it
// creates a project from the command bar, reviews its plan in the plan sheet,
// applies it, and undoes it from Activity. The CLI plans a project with local
// access, and the panel applies it at the address the CLI sends a person to,
// /changes/<id>. It adds a secret in the panel, reveals it with the passkey, and
// checks an API token can't. Then it runs every *-flow.ts in this folder, in
// the order each one's flow says (flows.ts), on the fake Docker Engine of
// scripts/fakedocker: the app screens, the plan sheet's every state, an install
// from the catalog, backups, domains, Settings, and the rest. Everything
// after the claim goes through the panel shell: the rail's link to your
// profile on wide screens, More on phones. With --shots <dir> it also saves
// screenshots of every screen at 1440, 800, 390 and 360 px, light and dark.
//
//   make e2e
//   make e2e E2E_SHARD=2    # only the flows CI's second runner runs
//   node web/e2e/sign-in.ts bin/dockwell --fake-docker bin/fakedocker --shots /tmp/shots
//
// Chromium is the system's: CHROMIUM_PATH, or /usr/bin/chromium.

import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { createHmac } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, symlinkSync } from "node:fs";
import { mkdir } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { parseArgs } from "node:util";

import { type Browser, type BrowserContext, chromium, type Locator, type Page } from "playwright-core";

import { dockerMade, dockerProbe, dockerStop, removeMade } from "./docker-probe.ts";
import { hostTools } from "./firewall-flow.ts";
import { runFlows, SHARDS } from "./flows.ts";
import { describePages, watchBrowser } from "./report.ts";
import { atWidth, LONG_HOSTNAME, onTop } from "./sheets.ts";

// A real binary asks nothing beyond this machine in a test.
process.env["DOCKWELL_TEST"] = "1";
// These browser flows reach ingress on 127.0.0.1. Give HTTPS that address so
// its port check and Caddy can coexist with the runner's loopback alias (#1150).
process.env["DOCKWELL_TEST_HTTPS_LISTEN"] ??= "127.0.0.1";
// The control server has a name as long as a cloud's, for every check that a page fits a phone (#738).
process.env["DOCKWELL_TEST_HOSTNAME"] ??= LONG_HOSTNAME;
// Its builds keep secrets and registry logins in a folder of the test's, as /run is root's.
process.env["DOCKWELL_TEST_BUILD_SECRETS"] ??= mkdtempSync(join(tmpdir(), "dockwell-build-secrets-"));

const { values, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    shots: { type: "string" },
    "fake-docker": { type: "string" },
    flow: { type: "string" },
    shard: { type: "string" },
  },
});
const bin = resolve(positionals[0] ?? "bin/dockwell");
const shots = values.shots ? resolve(values.shots) : undefined;
// --shard n runs only the flows in shard n, as each of CI's runners does (flows.ts).
const shard = values.shard === undefined ? undefined : Number(values.shard);
if (shard !== undefined && !(Number.isInteger(shard) && shard >= 1 && shard <= SHARDS)) {
  throw new Error(`--shard is a number from 1 to ${SHARDS}, such as --shard 2. Got ${values.shard}`);
}
const shotPrefix = process.env["DOCKWELL_E2E_SHOT_PREFIX"] ?? (values.flow ? `${values.flow}-` : "");
const port = 7650 + Math.floor(Math.random() * 300);
const origin = `http://localhost:${port}`;
const data = mkdtempSync(join(tmpdir(), "dockwell-e2e-"));
const storageFixture = mkdtempSync(join(tmpdir(), "dockwell-volume-fixture-"));
const catalogDir = mkdtempSync(join(tmpdir(), "dockwell-e2e-catalog-"));
// An SSH server's stand-in: python3 under the name sshd, listening beyond loopback, as the agent takes a port as
// SSH's only where sshd itself listens on it, so a deny of another port isn't a lock-out (#850's review, L1, and its
// re-check, N3). Node renames its main thread, so it can't stand in. The stand's sshd -T names the same port.
const sshBin = mkdtempSync(join(tmpdir(), "dockwell-e2e-sshd-"));
const python = execFileSync("python3", ["-c", "import sys; print(sys.executable)"], { encoding: "utf8" }).trim();
symlinkSync(python, join(sshBin, "sshd"));
const sshStandIn = spawn(
  join(sshBin, "sshd"),
  [
    "-I",
    "-c",
    "import socket, time\ns = socket.socket()\ns.bind(('0.0.0.0', 0))\ns.listen()\nprint(s.getsockname()[1], flush=True)\nwhile True: time.sleep(3600)",
  ],
  { stdio: ["ignore", "pipe", "inherit"] },
);
const sshPort = await new Promise<number>((listening, failed) => {
  sshStandIn.stdout?.once("data", (b) => listening(Number(String(b).trim())));
  sshStandIn.once("exit", (code) => failed(new Error(`the SSH stand-in exited with ${code}`)));
});
// Its pipe, read, would keep this script running past its flows, as would the process.
sshStandIn.stdout?.destroy();
sshStandIn.unref();
process.on("exit", () => sshStandIn.kill());
// The agent's stand-ins for the server's own tools, such as ufw, as a test runs none of the machine's.
const tools = hostTools(mkdtempSync(join(tmpdir(), "dockwell-e2e-tools-")), sshPort);
// What the fake engine's containers use, as a flow writes it, laid out as /sys/fs/cgroup (#797).
const cgroups = mkdtempSync(join(tmpdir(), "dockwell-e2e-cgroup-"));

let server: ChildProcess | undefined;
let docker: ChildProcess | undefined;
let browser: Browser | undefined;
const log: string[] = [];

function step(what: string) {
  console.log(`e2e: ${what}`);
}

function fail(message: string): never {
  throw new Error(message);
}

async function expectText(page: Page | Locator, text: string, timeout = 10_000) {
  await page.getByText(text, { exact: false }).first().waitFor({ timeout });
}

/** Waits for the page whose one h1 is name. */
async function expectPage(page: Page, name: string, timeout = 10_000) {
  await page.getByRole("heading", { level: 1, name, exact: true }).waitFor({ timeout });
}

/**
 * Starts noting which of texts the page shows from now on, however briefly,
 * and returns a function that says which it has. The page mustn't reload in
 * between.
 */
async function watchFor(page: Page, texts: string[]): Promise<() => Promise<string[]>> {
  await page.evaluate((texts) => {
    const seen = new Set<string>();
    const look = () => {
      const now = document.body.textContent ?? "";
      for (const text of texts) if (now.includes(text)) seen.add(text);
    };
    new MutationObserver(look).observe(document.body, { childList: true, subtree: true, characterData: true });
    (window as unknown as { e2eSeen: Set<string> }).e2eSeen = seen;
  }, texts);
  return () => page.evaluate(() => [...(window as unknown as { e2eSeen: Set<string> }).e2eSeen]);
}

/** The shell's navigation: the rail on wide screens, the tab bar on phones. */
function nav(page: Page) {
  return page.getByRole("navigation", { name: "Main" });
}

/** Where the fake Docker Engine's socket is, once it has started. */
let fakeSocket = "";

/** Starts the fake Docker Engine and says where its socket is, for dockwell to reach it. */
async function fakeDocker(): Promise<NodeJS.ProcessEnv> {
  const path = values["fake-docker"];
  if (!path) return {};
  // Docker's data, as /info says it, is on the disk this checkout is on (or
  // FAKEDOCKER_ROOT, for a stand on another disk), which is a data disk here
  // and in CI where a container's / isn't, so a server's Overview adds up that
  // disk part by part. Nothing is written there.
  const dockerRoot = process.env["FAKEDOCKER_ROOT"] || join(process.cwd(), "bin", "fakedocker-root");
  await mkdir(dockerRoot, { recursive: true });
  // A registry of a few images beside it, for the agent to read images from (ADR 0062),
  // on a port of its own past the panel's range.
  const registry = `127.0.0.1:${port + 1000}`;
  // And Cloudflare's API, for the control plane to write DNS through (ADR 0088).
  const cloudflare = `127.0.0.1:${port + 1001}`;
  // And GitHub's pages and API, for the control plane to connect as an App (ADR 0098).
  const github = `127.0.0.1:${port + 1002}`;
  // And GitLab's API, for verifying connections and reporting commit statuses (ADR 0111).
  const gitlab = `127.0.0.1:${port + 1003}`;
  // And Hetzner Cloud's DNS API, for writing DNS through Hetzner (ADR 0136).
  const hetzner = `127.0.0.1:${port + 1004}`;
  // And the steerable delegation stand-in for public NS & authoritative answers (ADR 0138).
  const delegation = `127.0.0.1:${port + 1005}`;
  const primary = `127.0.0.1:${port + 1006}`;
  // And deSEC's and DigitalOcean's APIs, for the guarded REST providers (ADR 0143).
  const desec = `127.0.0.1:${port + 1007}`;
  const route53 = `127.0.0.1:${port + 1013}`;
  const digitalocean = `127.0.0.1:${port + 1008}`;
  // And Vultr's, for creating servers there (ADR 0146).
  const vultr = `127.0.0.1:${port + 1014}`;
  docker = spawn(resolve(path), [join(data, "docker")], {
    stdio: ["ignore", "pipe", "inherit"],
    env: {
      ...process.env,
      FAKEDOCKER_CLEANUP_FIXTURE: "1",
      FAKEDOCKER_STORAGE_FIXTURE: storageFixture,
      FAKEDOCKER_ROOT: dockerRoot,
      FAKEDOCKER_REGISTRY: registry,
      FAKEDOCKER_CLOUDFLARE: cloudflare,
      FAKEDOCKER_HETZNER: hetzner,
      FAKEDOCKER_DELEGATION: delegation,
      FAKEDOCKER_RFC2136: primary,
      FAKEDOCKER_GITHUB: github,
      FAKEDOCKER_GITLAB: gitlab,
      FAKEDOCKER_ROUTE53: route53,
      FAKEDOCKER_DESEC: desec,
      FAKEDOCKER_DIGITALOCEAN: digitalocean,
      FAKEDOCKER_VULTR: vultr,
    },
  });
  // A fake that dies, or says nothing, would otherwise hang until the job's timeout.
  const socket = await new Promise<string>((done, refused) => {
    const silent = setTimeout(() => refused(new Error(`${path} said nothing for 15 s, so it isn't serving`)), 15_000);
    docker?.stdout?.once("data", (b: Buffer) => {
      clearTimeout(silent);
      done(b.toString().trim());
    });
    docker?.once("error", (err) => {
      clearTimeout(silent);
      refused(err);
    });
    docker?.once("exit", (code, signal) => {
      clearTimeout(silent);
      refused(new Error(`${path} ended with ${code ?? signal} before it said where it serves`));
    });
  });
  fakeSocket = socket;
  // Flows see it too, as one that reads images runs only where there's a registry to read.
  process.env["DOCKWELL_TEST_RFC2136"] = primary;
  process.env["DOCKWELL_TEST_REGISTRY"] = `http://${registry}`;
  process.env["DOCKWELL_TEST_CLOUDFLARE"] = `http://${cloudflare}/client/v4`;
  process.env["DOCKWELL_TEST_HETZNER"] = `http://${hetzner}/v1`;
  process.env["DOCKWELL_TEST_ROUTE53"] = `http://${route53}`;
  process.env["DOCKWELL_TEST_DESEC"] = `http://${desec}/api/v1`;
  process.env["DOCKWELL_TEST_DIGITALOCEAN"] = `http://${digitalocean}/v2`;
  process.env["DOCKWELL_TEST_VULTR"] = `http://${vultr}/v2`;
  process.env["DOCKWELL_TEST_DELEGATION"] = `http://${delegation}`;
  process.env["DOCKWELL_TEST_GITHUB"] = `http://${github}`;
  process.env["DOCKWELL_TEST_GITLAB"] = `http://${gitlab}`;
  // A folder standing in for /proc, where a flow puts a cloudflared run for the agent to
  // find, as this machine runs none (ADR 0104).
  process.env["DOCKWELL_TEST_PROC"] = join(data, "proc");
  return {
    DOCKER_HOST: `unix://${socket}`,
    DOCKWELL_TEST_REGISTRY: `http://${registry}`,
    DOCKWELL_TEST_CLOUDFLARE: `http://${cloudflare}/client/v4`,
    DOCKWELL_TEST_HETZNER: `http://${hetzner}/v1`,
    DOCKWELL_TEST_ROUTE53: `http://${route53}`,
    DOCKWELL_TEST_DESEC: `http://${desec}/api/v1`,
    DOCKWELL_TEST_DIGITALOCEAN: `http://${digitalocean}/v2`,
    DOCKWELL_TEST_VULTR: `http://${vultr}/v2`,
    DOCKWELL_TEST_DELEGATION: `http://${delegation}`,
    DOCKWELL_TEST_GITHUB: `http://${github}`,
    DOCKWELL_TEST_GITLAB: `http://${gitlab}`,
    DOCKWELL_TEST_PROC: join(data, "proc"),
  };
}

/** Starts dockwell run and waits for the claim link it prints. */
async function start(): Promise<string> {
  const engine = await fakeDocker();
  server = spawn(
    bin,
    [
      "run",
      "--data-dir",
      data,
      "--listen",
      `127.0.0.1:${port}`,
      "--agent-listen",
      "127.0.0.1:0",
      "--log-format",
      "json",
    ],
    {
      stdio: ["ignore", "pipe", "pipe"],
      env: {
        ...process.env,
        ...engine,
        USER: "mira",
        DOCKWELL_CATALOG_DIR: catalogDir,
        DOCKWELL_TEST_TOOLS: tools,
        DOCKWELL_TEST_CGROUP: cgroups,
        DOCKWELL_FILES_DOWNLOAD_HOSTS: "127.0.0.1",
        // What the panel's domain resolves to, as a test asks no DNS server (ADR 0063).
        DOCKWELL_TEST_DNS: "panel.example.com=192.0.2.10",
      },
    },
  );
  let out = "";
  server.stdout?.on("data", (b: Buffer) => {
    out += b.toString();
  });
  server.stderr?.on("data", (b: Buffer) => log.push(b.toString()));
  // dockwell run prints a claim link only to a terminal, which this isn't, so it
  // says to run dockwell claim, which prints one.
  for (let i = 0; i < 200 && !out.includes("To claim it, run this"); i++) {
    await new Promise((r) => setTimeout(r, 50));
  }
  if (/claim#/.test(out + log.join(""))) fail(`dockwell run printed a claim link where it isn't a terminal:\n${out}`);
  if (!out.includes(`dockwell claim --data-dir ${data}`))
    fail(`dockwell run didn't say how to claim it:\n${out}\n${log.join("")}`);
  const claimed = execFileSync(bin, ["claim", "--data-dir", data, "--log-format", "json"], { encoding: "utf8" });
  const link = claimed.match(/(http:\/\/localhost:\d+\/claim#[A-Za-z0-9_-]{43})/)?.[1];
  if (!link) fail(`dockwell claim printed no claim link:\n${claimed}`);
  console.log(
    claimed
      .trim()
      .replace(/#[A-Za-z0-9_-]{43}/, "#<token>")
      .replace(/^/gm, "  | "),
  );
  return link;
}

/** A browser context with a platform authenticator that does user verification. */
async function withAuthenticator(context: BrowserContext, page: Page) {
  const cdp = await context.newCDPSession(page);
  await cdp.send("WebAuthn.enable", { enableUI: false });
  const { authenticatorId } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
    options: {
      protocol: "ctap2",
      transport: "internal",
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  });
  return { cdp, authenticatorId };
}

async function shoot(page: Page, name: string, focus?: Locator) {
  if (!shots || !name.startsWith(shotPrefix)) return;
  const viewport = page.viewportSize();
  const colorScheme = await page.evaluate(() =>
    window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light",
  );
  try {
    for (const scheme of ["light", "dark"] as const) {
      await page.emulateMedia({ colorScheme: scheme });
      const storage = /^docker-slice[45]-/.test(name);
      const databasePaths = /^fleet-database-paths-s[234]-/.test(name);
      const imageAction =
        name.startsWith("files-rest-") ||
        name.startsWith("docker-slice6a-") ||
        name.startsWith("docker-slice6b-") ||
        name.startsWith("docker-slice6c-") ||
        name.startsWith("docker-slice6d-") ||
        name.startsWith("registry-logins-push-") ||
        name.startsWith("docker-slice8-") ||
        name.startsWith("docker-prune-") ||
        name === "registry-logins-docker-pull";
      const phoneZh = name.startsWith("phone-zh-");
      const artifact = storage || imageAction || databasePaths;
      for (const width of phoneZh
        ? [390, 360]
        : storage
          ? [1440, 1024, 390, 320]
          : imageAction || databasePaths
            ? [1440, 390]
            : [1440, 800, 390, 360]) {
        await atWidth(page, { width, height: width === 1440 ? 900 : 844 });
        // A full-page shot of a long page starts at its top, as someone arriving would see it.
        if (name === "docker-prune-cleanup-footer") {
          await page.evaluate(() => window.scrollTo(0, document.documentElement.scrollHeight));
        } else {
          await page.evaluate(() => window.scrollTo(0, 0));
        }
        await focus?.evaluate((target) => target.scrollIntoView({ block: "end" }));
        await page.waitForTimeout(100);
        // Wait for any closing sheet ghost to detach and any active sheet/dialog entry
        // animation (which can restart when crossing the 640 px breakpoint) to finish.
        await page
          .waitForFunction(() => document.querySelectorAll(".dw-sheet-layer.is-leaving").length === 0, undefined, {
            timeout: 2_000,
          })
          .catch(() => {});
        await page.evaluate(async () => {
          const layers = document.querySelectorAll(".dw-sheet-layer, .dw-cmd-layer");
          const finite: Animation[] = [];
          for (const layer of layers) {
            for (const anim of layer.getAnimations({ subtree: true })) {
              if (anim.effect?.getTiming().iterations !== Number.POSITIVE_INFINITY) finite.push(anim);
            }
          }
          if (finite.length > 0) await Promise.allSettled(finite.map((a) => a.finished));
          await new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done())));
        });
        const hasModal = await page.evaluate(() => {
          const els = document.querySelectorAll('.dw-cmd-layer, .dw-sheet-layer:not(.is-leaving), [role="dialog"]');
          return [...els].some((el) => {
            const st = getComputedStyle(el);
            return st.display !== "none" && st.visibility !== "hidden" && Number.parseFloat(st.opacity) > 0;
          });
        });
        const privateValues = artifact
          ? [
              page.locator(".server-address-tagged, .server-page .page-lead"),
              page.getByText("Mira Chen", { exact: true }),
            ]
          : [];
        await Promise.all(
          privateValues.map((where) =>
            where.evaluateAll((nodes) => {
              for (const node of nodes) {
                if (node instanceof HTMLElement && !node.hasAttribute("data-capture-private")) {
                  node.setAttribute("data-capture-private", node.style.display);
                  node.style.display = "none";
                }
              }
            }),
          ),
        );
        const root = page.locator(".docker-fact", { hasText: "Docker root directory" }).locator("dd code");
        const fixtureRoot = artifact
          ? await root.evaluateAll((nodes) =>
              nodes.map((node) => {
                const text = node.textContent;
                node.textContent = "/var/lib/docker";
                return text;
              }),
            )
          : [];
        try {
          await page.screenshot({
            path: join(shots, `${name}-${width}-${scheme}.png`),
            fullPage: !hasModal && !imageAction && name !== "docker-slice4-plan" && name !== "docker-slice4-receipt",
            ...(hasModal ? { animations: "disabled" as const } : {}),
          });
        } finally {
          if (fixtureRoot.length)
            await root.evaluateAll((nodes, texts) => {
              nodes.forEach((node, index) => {
                node.textContent = texts[index] ?? "";
              });
            }, fixtureRoot);
          if (artifact)
            await page.locator("[data-capture-private]").evaluateAll((nodes) => {
              for (const node of nodes) {
                if (node instanceof HTMLElement) {
                  node.style.display = node.getAttribute("data-capture-private") ?? "";
                  node.removeAttribute("data-capture-private");
                }
              }
            });
        }
      }
    }
  } finally {
    // Recording a screen must not turn the phone assertions after it into desktop checks.
    await page.emulateMedia({ colorScheme });
    if (viewport) await atWidth(page, viewport);
  }
}

function totp(secretBase32: string, step = Math.floor(Date.now() / 30_000)): string {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = "";
  for (const c of secretBase32.replace(/\s/g, "")) bits += alphabet.indexOf(c).toString(2).padStart(5, "0");
  const key = Buffer.from(bits.match(/.{8}/g)?.map((b) => Number.parseInt(b, 2)) ?? []);
  const msg = Buffer.alloc(8);
  msg.writeBigUInt64BE(BigInt(step));
  const sum = createHmac("sha1", key).update(msg).digest();
  const off = (sum.at(-1) ?? 0) & 0x0f;
  return String((sum.readUInt32BE(off) & 0x7fffffff) % 1_000_000).padStart(6, "0");
}

let pageThrew: (err: Error) => void = () => {};
const pageError = new Promise<never>((_, threw) => {
  pageThrew = threw;
});

async function main() {
  if (shots) await mkdir(shots, { recursive: true });
  step(`starting ${bin} on ${origin} with data in ${data}`);
  const claimLink = await start();

  browser = await chromium.launch({
    executablePath: process.env["CHROMIUM_PATH"] ?? "/usr/bin/chromium",
    // /dev/shm is small in a container and shared by every browser on the machine; Chromium crashes when it fills.
    args: ["--disable-dev-shm-usage"],
    headless: true,
  });
  watchBrowser(browser);
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await context.newPage();
  // A throw in here would end the process and skip the cleaning up.
  page.on("pageerror", (err) => pageThrew(new Error(`the page threw: ${err.message}`)));
  const { cdp, authenticatorId } = await withAuthenticator(context, page);

  step("an unclaimed panel explains how to claim it");
  await page.goto(`${origin}/`);
  await expectText(page, "has no owner yet");
  // The command that prints a link, as this control plane runs.
  await expectText(page, `dockwell claim --data-dir ${data}`);
  await shoot(page, "unclaimed");

  step("claim: open the printed link, create the owner with a passkey");
  await page.goto(claimLink);
  await page.getByRole("region", { name: "This server" }).waitFor();
  if (page.url().includes("#")) fail(`the claim token stayed in the address bar: ${page.url()}`);
  await shoot(page, "claim");
  await page.getByLabel("Your name").fill("Mira Chen");
  await page.getByLabel("Email").fill("mira@acme.dev");
  const claimSaid = await watchFor(page, ["The owner account wasn't created", "This install already has an owner"]);
  await page.getByRole("button", { name: "Create passkey" }).click();
  // A new owner starts where the first app comes from, with the overview a click away.
  await expectPage(page, "What do you want to run?", 15_000);
  await page.getByRole("list", { name: "Ways to run an app" }).getByRole("link", { name: "A Docker image" }).waitFor();
  const claimFlashed = await claimSaid();
  if (claimFlashed.length > 0) fail(`the claim showed ${JSON.stringify(claimFlashed)} on its way to the start`);
  await shoot(page, "start");
  await page.getByRole("link", { name: "Skip to the overview" }).click();
  await expectPage(page, "Overview", 15_000);
  // The control plane's own agent reports within a few seconds, and its live stats follow.
  await page.locator(".dw-metric", { hasText: "CPU" }).waitFor({ timeout: 15_000 });
  await nav(page).getByRole("link", { name: "Mira Chen Owner" }).waitFor();
  const { credentials } = await cdp.send("WebAuthn.getCredentials", { authenticatorId });
  if (credentials.length !== 1 || credentials[0]?.rpId !== "localhost" || !credentials[0]?.isResidentCredential) {
    fail(`expected one discoverable passkey for localhost, got ${JSON.stringify(credentials)}`);
  }
  const cookies = await context.cookies(origin);
  const session = cookies.find((c) => c.name === "dockwell_session");
  if (!session?.httpOnly || session.sameSite !== "Strict") fail(`session cookie: ${JSON.stringify(cookies)}`);
  step(
    `  claimed; passkey made for rpId ${credentials[0]?.rpId}; cookie ${session.name} HttpOnly SameSite=${session.sameSite}`,
  );
  await shoot(page, "overview");

  step("the claim link works only once");
  const reuse = await browser.newPage();
  await reuse.goto(claimLink);
  await expectText(reuse, "This install already has an owner");
  await reuse.close();

  step("the status page sits behind the gate too, outside the shell, with the way into the panel");
  await page.goto(`${origin}/status`);
  await expectPage(page, "The control plane is running");
  if ((await nav(page).count()) !== 0) fail("the status page shows the shell's navigation");
  // What it says is so, and the panel is a click away (#802).
  if (await page.getByText(/come next/).count()) fail("the status page still says what comes next");
  await page.getByRole("link", { name: "Open the panel" }).click();
  await expectPage(page, "Overview");

  step("sign out from your profile, reached from the rail, then sign in again with the passkey");
  await page.goto(`${origin}/`);
  await expectPage(page, "Overview");
  await nav(page).getByRole("link", { name: "Mira Chen Owner" }).click();
  await expectPage(page, "Profile and security");
  if ((await nav(page).getByRole("link", { name: "Mira Chen Owner" }).getAttribute("aria-current")) !== "page") {
    fail("the rail doesn't mark your profile as the current page");
  }
  await page.getByRole("region", { name: "Passkeys" }).getByRole("listitem").first().waitFor();
  await page.getByRole("region", { name: "Sessions" }).getByRole("listitem").first().waitFor();
  const signOutSaid = await watchFor(page, ["Loading"]);
  await page.getByRole("button", { name: "Sign out", exact: true }).click();
  await expectPage(page, "Sign in to Dockwell");
  if ((await nav(page).count()) !== 0) fail("the sign-in screen shows the shell's navigation");
  if ((await signOutSaid()).length > 0) fail("the profile showed Loading on its way out after signing out");
  await shoot(page, "sign-in");
  await page.goto(`${origin}/status`);
  await expectPage(page, "Sign in to Dockwell");
  await page.getByRole("button", { name: "Sign in with a passkey" }).click();
  await expectPage(page, "The control plane is running", 15_000);
  step("  signed out, /status asked to sign in, and the passkey returned there");
  const api = await page.evaluate(async () => {
    const r = await fetch("/dockwell.v1.AuthService/ListSessions", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    });
    return { status: r.status, body: await r.json() };
  });
  if (api.status !== 200 || api.body.sessions?.length !== 1)
    fail(`ListSessions after signing in again: ${JSON.stringify(api)}`);
  step(`  signed in again; ${api.body.sessions.length} open session`);

  step("add a second passkey, confirmed with the first: a step-up");
  await page.goto(`${origin}/`);
  await nav(page).getByRole("link", { name: "Mira Chen Owner" }).click();
  await expectPage(page, "Profile and security");
  const passkeyList = page.getByRole("region", { name: "Passkeys" });
  await passkeyList.getByRole("listitem").first().waitFor();
  // The first authenticator holds the passkey that confirms it. A second,
  // as a security key would, makes the new one: the first can't, as it
  // holds one for this account already. They swap once the step-up is done,
  // as the panel asks to begin adding with its proof, the second time it
  // asks: the first, without one, is answered needs_step_up.
  const beginAdd = "**/dockwell.v1.AuthService/BeginAddPasskey";
  let begins = 0;
  let second: string | undefined;
  await page.route(beginAdd, async (route) => {
    begins += 1;
    if (begins === 2) {
      await cdp.send("WebAuthn.setAutomaticPresenceSimulation", { authenticatorId, enabled: false });
      ({ authenticatorId: second } = await cdp.send("WebAuthn.addVirtualAuthenticator", {
        options: {
          protocol: "ctap2",
          transport: "usb",
          hasResidentKey: true,
          hasUserVerification: true,
          isUserVerified: true,
          automaticPresenceSimulation: true,
        },
      }));
    }
    await route.continue();
  });
  const stepUps = await watchFor(page, ["needs your passkey just now", "The passkey prompt closed"]);
  // One Add passkey on the page: the note's, where it says to add a second way in,
  // and the Passkeys panel's otherwise (#801).
  const addPasskey = page.getByRole("button", { name: "Add passkey" });
  if ((await addPasskey.count()) !== 1) fail(`Profile offers Add passkey ${await addPasskey.count()} times, want once`);
  await addPasskey.click();
  await passkeyList.getByRole("listitem").nth(1).waitFor({ timeout: 15_000 });
  await page.unroute(beginAdd);
  await cdp.send("WebAuthn.setAutomaticPresenceSimulation", { authenticatorId, enabled: true });
  if (begins !== 2) fail(`the panel began adding a passkey ${begins} times; want twice, before and after its step-up`);
  const flashed = await stepUps();
  if (flashed.length > 0) fail(`adding a passkey showed ${JSON.stringify(flashed)}`);
  const onSecond = await cdp.send("WebAuthn.getCredentials", {
    authenticatorId: second ?? fail("the second authenticator was never added"),
  });
  if (onSecond.credentials.length !== 1 || onSecond.credentials[0]?.rpId !== "localhost") {
    fail(`the second authenticator holds ${JSON.stringify(onSecond.credentials)}, want one passkey for localhost`);
  }
  const added = await page.evaluate(async () => {
    const r = await fetch("/dockwell.v1.AuthService/ListPasskeys", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    });
    return (await r.json()) as { passkeys?: unknown[] };
  });
  if (added.passkeys?.length !== 2) fail(`ListPasskeys after adding one = ${JSON.stringify(added)}`);
  await shoot(page, "passkey-added");
  step("  the first passkey confirmed it; the second authenticator made a passkey for localhost, and either signs in");

  step("profile: set up an authenticator app");
  await page.goto(`${origin}/`);
  await nav(page).getByRole("link", { name: "Mira Chen Owner" }).click();
  await expectPage(page, "Profile and security");
  await page.getByRole("region", { name: "Passkeys" }).getByRole("listitem").first().waitFor();
  await shoot(page, "profile");
  await page.getByRole("button", { name: "Set up" }).click();
  const sheet = page.getByRole("dialog", { name: "Set up an authenticator app" });
  const secret = (await sheet.locator(".totp-secret code").innerText()).replace(/\s/g, "");
  await shoot(page, "totp-setup");
  await sheet.getByLabel("Enter the 6-digit code it shows").fill(totp(secret));
  await sheet.getByRole("button", { name: "Turn on" }).click();
  const saved = page.getByRole("dialog", { name: "Save your recovery codes" });
  await saved.waitFor();
  const codes = await saved.locator(".totp-code-list code").allInnerTexts();
  if (codes.length !== 10) fail(`expected 10 recovery codes, got ${codes.length}`);
  await shoot(page, "recovery-codes");
  await saved.getByRole("button", { name: "I saved them" }).click();
  step(`  codes on, ${codes.length} recovery codes shown once`);

  step("sign out, then sign in with a recovery code");
  await page.getByRole("button", { name: "Sign out", exact: true }).click();
  await expectPage(page, "Sign in to Dockwell");
  await page.getByRole("button", { name: "Use a code from your authenticator app" }).click();
  await page.getByLabel("Email").fill("mira@acme.dev");
  await page.getByLabel("Code").fill("000000");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expectText(page, "That code didn't work");
  await shoot(page, "sign-in-code");
  await page.getByLabel("Code").fill(codes[0] ?? "");
  await page.getByRole("button", { name: "Sign in", exact: true }).click();
  await expectText(page, "You used a recovery code");
  step("  a wrong code was refused, and the recovery code signed in");

  step("dockwell recover: a one-time link signs in a browser with no passkey");
  const recover = execFileSync(bin, ["recover", "--data-dir", data, "--log-format", "json"], {
    encoding: "utf8",
    env: { ...process.env, USER: "mira" },
  });
  const link =
    recover.match(/(http:\/\/localhost:\d+\/recover#[A-Za-z0-9_-]{43})/)?.[1] ??
    fail(`dockwell recover printed:\n${recover}`);
  const other = await browser.newContext({ viewport: { width: 390, height: 844 } });
  const phone = await other.newPage();
  await phone.goto(link);
  await expectText(phone, "You signed in with a one-time link");
  await expectPage(phone, "Profile and security");
  // Profile and security is a section of Settings, so its header leads back there.
  if ((await phone.getByRole("link", { name: "Back", exact: true }).getAttribute("href")) !== "/settings") {
    fail("the phone's profile header doesn't lead back to Settings");
  }
  await nav(phone).getByRole("link", { name: "More" }).click();
  await expectPage(phone, "More");
  await phone.getByRole("link", { name: "Profile and security Mira Chen" }).waitFor();
  await phone.getByRole("button", { name: "Sign out", exact: true }).waitFor();
  await shoot(phone, "more");
  await phone.goto(link);
  await expectText(phone, "This sign-in link didn't work");
  step("  signed in with the link once, More offers the profile and signing out; the second visit was refused");

  step("the first browser sees two sessions, and signs the other out");
  await page.reload();
  const sessions = page.getByRole("region", { name: "Sessions" });
  await sessions.getByRole("listitem").nth(1).waitFor();
  await sessions.getByRole("button", { name: "Sign out everywhere else" }).click();
  await sessions.getByRole("listitem").nth(1).waitFor({ state: "detached" });
  await phone.goto(`${origin}/more`);
  await expectPage(phone, "Sign in to Dockwell");
  await other.close();
  step("  the other browser is signed out");

  step("API tokens: make one in Settings, call REST and Connect with it, then revoke it");
  await page.getByRole("region", { name: "API tokens" }).getByRole("link", { name: "Manage" }).click();
  await expectPage(page, "API tokens");
  const create = page.getByRole("region", { name: "Create a token" });
  await create.getByRole("textbox", { name: "Name" }).fill("e2e script");
  await shoot(page, "token-create");
  await create.getByRole("button", { name: "Create token" }).click();
  const made = page.locator(".tokens-made");
  await made.waitFor();
  // Partly hidden until asked, as someone may be watching the screen.
  if ((await made.getByText(/^dwt_[0-9A-Za-z]{49}$/).count()) !== 0) fail("the new token was shown whole before asked");
  await made.getByRole("button", { name: "Show the whole token" }).click();
  const token = (await made.locator(".tokens-secret code").innerText()).trim();
  if (!/^dwt_[0-9A-Za-z]{49}$/.test(token)) fail(`the new token looks like ${JSON.stringify(token)}`);
  await shoot(page, "token-made");
  await made.getByRole("button", { name: "Done" }).click();
  if ((await page.getByText(token).count()) !== 0) fail("the token's secret stayed on the page after Done");
  // As a script calls: from outside the browser, with the token and no cookie
  // or origin, on the loopback IP, where no one can sign in.
  const withToken = async (path: string, init: RequestInit = {}) => {
    const r = await fetch(`http://127.0.0.1:${port}${path}`, {
      ...init,
      headers: { Authorization: `Bearer ${token}`, ...(init.headers as Record<string, string>) },
    });
    return { status: r.status, reason: r.headers.get("Dockwell-Error"), body: await r.text() };
  };
  const listOverConnect = () =>
    withToken("/dockwell.v1.ServerService/ListServers", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    });
  const rest = await withToken("/v1/servers");
  const restServers = rest.status === 200 ? (JSON.parse(rest.body) as { servers?: unknown[] }).servers : undefined;
  if (!restServers?.length) fail(`GET /v1/servers with the token: ${JSON.stringify(rest)}`);
  const overConnect = await listOverConnect();
  if (overConnect.status !== 200 || !overConnect.body.includes('"servers"')) {
    fail(`ListServers over Connect with the token: ${JSON.stringify(overConnect)}`);
  }
  const sessionsWithToken = await withToken("/v1/sessions");
  if (sessionsWithToken.status !== 403 || sessionsWithToken.reason !== "needs_session") {
    fail(`GET /v1/sessions with a token should need a session: ${JSON.stringify(sessionsWithToken)}`);
  }
  step(`  REST and Connect answered with the token (${restServers.length} server), and sign-in needed a session`);

  step("changes: make a project through the API with a plan, apply it, then undo it");
  const readOnly = await withToken("/v1/changes", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      summary: "Add the shop project",
      edits: [{ resource: { name: "shop" }, spec: { project: {} } }],
    }),
  });
  if (readOnly.status !== 403 || readOnly.reason !== "token_scope") {
    fail(`proposing a change with the read-only token: ${JSON.stringify(readOnly)}`);
  }
  type Change = {
    id: string;
    state: string;
    reverts?: string;
    proposedBy?: { kind: string; name: string };
    plan?: {
      fingerprint: string;
      summary?: { create?: number; destroy?: number };
      resources?: { action: string; resource: { kind: string; name: string } }[];
      servers?: unknown[];
    };
  };
  // From the panel's page, with its session, as the panel calls the API.
  const changeCall = async (path: string, body?: unknown): Promise<Change> => {
    const r = await page.evaluate(
      async ({ path, body }) => {
        const res = await fetch(
          path,
          body === undefined
            ? {}
            : { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) },
        );
        return { status: res.status, reason: res.headers.get("Dockwell-Error"), body: await res.text() };
      },
      { path, body },
    );
    if (r.status !== 200) fail(`${body === undefined ? "GET" : "POST"} ${path}: ${JSON.stringify(r)}`);
    return (JSON.parse(r.body) as { change: Change }).change;
  };
  const applied = async (change: Change): Promise<Change> => {
    await changeCall(`/v1/changes/${change.id}:apply`, {});
    for (let i = 0; i < 100; i++) {
      const now = await changeCall(`/v1/changes/${change.id}`);
      if (now.state === "CHANGE_STATE_APPLIED") return now;
      if (now.state !== "CHANGE_STATE_APPLYING")
        fail(`applying ${change.id} ended ${now.state}: ${JSON.stringify(now)}`);
      await new Promise((resolve) => setTimeout(resolve, 100));
    }
    return fail(`${change.id} didn't finish applying`);
  };
  const shop = await changeCall("/v1/changes", {
    summary: "Add the shop project",
    edits: [{ resource: { name: "shop" }, spec: { project: { displayName: "Shop" } } }],
  });
  const kinds = (shop.plan?.resources ?? []).map((r) => `${r.action} ${r.resource.kind} ${r.resource.name}`).join(", ");
  if (
    shop.state !== "CHANGE_STATE_PLANNED" ||
    shop.plan?.summary?.create !== 2 ||
    kinds !== "PLAN_ACTION_CREATE project shop, PLAN_ACTION_CREATE environment production" ||
    shop.proposedBy?.kind !== "ACTOR_KIND_USER" ||
    shop.proposedBy?.name !== "Mira Chen"
  ) {
    fail(`proposing a project planned ${JSON.stringify(shop)}`);
  }
  step(`  planned ${kinds}, fingerprint ${shop.plan?.fingerprint}`);
  await applied(shop);
  const undo = await changeCall(`/v1/changes/${shop.id}:undo`, {});
  if (undo.reverts !== shop.id || undo.plan?.summary?.destroy !== 2)
    fail(`undoing the project planned ${JSON.stringify(undo)}`);
  await applied(undo);
  const history = await page.evaluate(async () => (await fetch("/v1/changes?pageSize=3")).json());
  const ids = ((history as { changes?: Change[] }).changes ?? []).map((c) => c.id);
  if (ids[0] !== undo.id || ids[1] !== shop.id)
    fail(`GET /v1/changes lists ${JSON.stringify(ids)}, want the undo, then the project`);
  step(`  the read-only token was refused; the panel applied ${shop.id}, then undid it in ${undo.id}`);
  await page.reload();
  const row = page.getByRole("table", { name: "Your API tokens" }).getByRole("row").filter({ hasText: "e2e script" });
  await row.filter({ hasText: /from\s*127\.0\.0\.1/ }).waitFor();
  await shoot(page, "tokens");
  await row.getByRole("button", { name: "Actions for e2e script" }).click();
  await row.getByRole("menuitem", { name: "Revoke", exact: true }).click();
  await row.getByRole("button", { name: "Revoke", exact: true }).click();
  await row.waitFor({ state: "detached" });
  for (const [protocol, after] of [
    ["REST", await withToken("/v1/servers")],
    ["Connect", await listOverConnect()],
  ] as const) {
    if (after.status !== 401 || after.reason !== "token_rejected") {
      fail(`${protocol} with the revoked token: ${JSON.stringify(after)}`);
    }
  }
  step("  API tokens showed where it was last used; once revoked, REST and Connect refused it");

  step("the panel: create a project from the command bar, review and apply its plan, then undo it from Activity");
  await page.goto(`${origin}/activity`);
  await expectPage(page, "Activity");
  // The changes the token made are on the timeline already, with who made them.
  await page
    .getByRole("row", { name: /Add the shop project/ })
    .first()
    .waitFor();
  await page.keyboard.press("Control+k");
  const bar = page.getByRole("dialog", { name: "Command bar" });
  await bar.getByRole("option", { name: /^Create a project/ }).click();
  await bar.getByRole("combobox").fill("garden");
  await shoot(page, "command-bar");
  await bar.getByRole("option", { name: /^Create the project garden/ }).click();
  const review = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await review.waitFor();
  await expectText(review, "Create the project garden");
  await review.getByText("2", { exact: true }).first().waitFor();
  const plannedText = await review.innerText();
  if (!/2\s*to create/.test(plannedText) || !plannedText.includes("production")) {
    fail(`the plan sheet for a new project shows ${JSON.stringify(plannedText)}`);
  }
  await shoot(page, "plan-sheet");
  await review.getByRole("button", { name: /^Apply plan/ }).click();
  // A project runs on no server, so the change has no steps: it goes from planned to applied in the sheet.
  const done = page.getByRole("dialog", { name: "Applied" });
  await done.waitFor();
  await expectText(done, "Recorded and applied");
  await shoot(page, "plan-applied");
  await done.getByRole("button", { name: "Done" }).click();
  // The timeline has it at once, from its watch.
  const garden = page.getByRole("row", { name: /Create the project garden/ });
  await garden.waitFor();
  await garden.click();
  const detail = page.getByRole("region", { name: "Create the project garden" });
  await expectText(detail, "Mira Chen");
  await shoot(page, "activity-selected");
  await detail.getByRole("button", { name: "Undo this change" }).click();
  const undoReview = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await undoReview.waitFor();
  if (!/2\s*to delete/.test(await undoReview.innerText())) {
    fail(`the undo's plan shows ${JSON.stringify(await undoReview.innerText())}`);
  }
  await shoot(page, "plan-undo");
  await undoReview.getByRole("button", { name: /^Delete 2 resources/ }).click();
  await page.getByRole("dialog", { name: "2 resources are deleted" }).getByRole("button", { name: "Done" }).click();
  await page.getByRole("row", { name: /Undo: Create the project garden/ }).waitFor();
  await detail.getByText("Undone by").waitFor();
  if ((await detail.getByRole("button", { name: "Undo this change" }).count()) !== 0) {
    fail("Activity still offers to undo a change that was undone");
  }
  await page.getByRole("button", { name: "Close details" }).click();
  await shoot(page, "activity");
  step("  planned, applied and undone in the panel; Activity followed it live and stopped offering undo");

  step("the panel: delete a project from the command bar, and its environment goes with it");
  await page.keyboard.press("Control+k");
  await bar.getByRole("option", { name: /^Create a project/ }).click();
  await bar.getByRole("combobox").fill("orchard");
  await bar.getByRole("option", { name: /^Create the project orchard/ }).click();
  await page
    .getByRole("dialog", { name: "Review plan" })
    .getByRole("button", { name: /^Apply plan/ })
    .click();
  await page.getByRole("dialog", { name: "Applied" }).getByRole("button", { name: "Done" }).click();
  await page.keyboard.press("Control+k");
  await bar.getByRole("option", { name: /^Delete a project/ }).click();
  await bar.getByRole("option", { name: /^Delete the project orchard/ }).click();
  const leaving = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await leaving.waitFor();
  await expectText(leaving, "Delete the project orchard");
  await leaving.getByText("2", { exact: true }).first().waitFor();
  const leavingText = await leaving.innerText();
  if (!/2\s*to delete/.test(leavingText) || !leavingText.includes("production")) {
    fail(`the plan to delete a project shows ${JSON.stringify(leavingText)}`);
  }
  await leaving.getByRole("button", { name: /^Delete 2 resources/ }).click();
  await page.getByRole("dialog", { name: "2 resources are deleted" }).getByRole("button", { name: "Done" }).click();
  await page.getByRole("row", { name: /Delete the project orchard/ }).waitFor();
  await page.keyboard.press("Control+k");
  await bar.getByRole("option", { name: /^Create a project/ }).waitFor();
  // The bar opens on what it read last, then reads the projects again.
  await bar.getByRole("option", { name: /^Delete a project/ }).waitFor({ state: "detached" });
  await page.keyboard.press("Escape");
  step("  planned and applied in the panel, and the only project left isn't offered");

  step("the CLI: local access plans a project, and the panel applies it at the address the CLI gives a person");
  const cli = (...args: string[]) =>
    execFileSync(bin, [...args, "--data-dir", data, "--log-format", "json"], {
      encoding: "utf8",
      // No login of the person running this: local access, as on a fresh control server.
      env: { ...process.env, USER: "mira", DOCKWELL_URL: "", DOCKWELL_TOKEN: "", XDG_CONFIG_HOME: join(data, "cli") },
    });
  cli("login", "--local");
  const proposed = JSON.parse(
    cli("projects", "create", "tools", "--summary", "Add the tools project", "--plan-only", "--json"),
  ) as { change?: { id?: string } };
  const changeId = proposed.change?.id ?? fail(`dockwell projects create printed ${JSON.stringify(proposed)}`);
  // The CLI calls the loopback address dockwell run recorded, and sends a
  // person to the panel there on localhost, where passkeys work: the
  // origin this browser signed in on.
  const local = JSON.parse(readFileSync(join(data, "control", "local-token.json"), "utf8")) as { url?: string };
  if (local.url !== `http://127.0.0.1:${port}`)
    fail(`local access calls ${local.url}, not the panel's loopback address`);
  await page.goto(`${origin}/changes/${changeId}`);
  const fromCLI = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await fromCLI.waitFor();
  await expectText(fromCLI, "Add the tools project");
  await shoot(page, "plan-from-cli");
  await fromCLI.getByRole("button", { name: /^Apply plan/ }).click();
  const cliDone = page.getByRole("dialog", { name: "Applied" });
  await cliDone.waitFor();
  await cliDone.getByRole("button", { name: "Done" }).click();
  if (new URL(page.url()).pathname !== "/activity") fail(`closing the sheet left ${page.url()}, not Activity`);
  // Applied here, by Mira Chen from the panel; proposed by local access's token, from the CLI.
  const tools = page.getByRole("region", { name: "Add the tools project" });
  await expectText(tools, "Proposed by");
  await expectText(tools, "Mira Chen");
  await expectText(tools, "From the CLI");
  // Named by what made its token, the CLI on the control server, never by the token's name.
  await expectText(tools, "CLI on ");
  await shoot(page, "activity-from-cli");
  // Local access's token, on the timeline as the shell account that made it.
  await page
    .getByRole("row", { name: /Created the API token Local access on .*, read-write/ })
    .first()
    .waitFor();
  cli("logout", "--local");
  step(
    `  ${changeId}, planned by the CLI's local access, applied at ${origin}/changes/${changeId}; Activity names both`,
  );

  step("secrets: add one in the panel, reveal it with the passkey, and check an API token can't");
  await page.goto(`${origin}/variables`);
  await expectPage(page, "Variables");
  // By now there are several projects, so the environment goes by its project's name.
  const valueForm = page.getByRole("form", { name: /^Add a variable or secret to (default|production)$/ });
  // New opens the form when the environment has no values yet.
  const add = page.getByRole("button", { name: "New variable or secret" }).first();
  await add.waitFor();
  if (!(await valueForm.isVisible())) await add.click();
  await valueForm.getByRole("textbox", { name: "Key" }).fill("DB_PASSWORD");
  await valueForm.getByRole("switch", { name: "Secret" }).click();
  const secretValue = "e2e-s3cret-correct-horse";
  await valueForm.getByLabel("Value").fill(secretValue);
  await valueForm.getByRole("button", { name: "Add" }).click();
  const secretPlan = onTop(page.getByRole("dialog", { name: "Review plan" }));
  await secretPlan.waitFor();
  await expectText(secretPlan, "Add the secret DB_PASSWORD");
  if ((await secretPlan.innerText()).includes(secretValue)) fail("the plan sheet shows the secret's value");
  await shoot(page, "plan-secret");
  await secretPlan.getByRole("button", { name: /^Apply plan/ }).click();
  const secretDone = page.getByRole("dialog", { name: /is created$/ });
  await secretDone.waitFor();
  await secretDone.getByRole("button", { name: "Done" }).click();
  const revealButton = page.getByRole("button", { name: "Reveal DB_PASSWORD" });
  await revealButton.waitFor();
  if ((await page.content()).includes(secretValue)) fail("the page has the secret's value before it was revealed");
  await shoot(page, "variables");
  // The virtual authenticator answers the passkey prompt, as Touch ID would.
  await revealButton.click();
  await page.getByText(secretValue, { exact: true }).waitFor();
  await shoot(page, "variables-revealed");
  const listed = await page.evaluate(async () => (await fetch("/v1/variables?project=default")).json());
  const secretId =
    ((listed as { variables?: { id: string; name: string; value?: string }[] }).variables ?? []).find(
      (v) => v.name === "DB_PASSWORD",
    )?.id ?? fail(`GET /v1/variables listed ${JSON.stringify(listed)}`);
  if (JSON.stringify(listed).includes(secretValue)) fail("GET /v1/variables carries the secret's value");
  await page.getByRole("button", { name: "Hide DB_PASSWORD" }).click();
  // A script's token, even read-write, is refused, and so is its step-up.
  // Making the token takes the passkey too, so a page's script can't: the
  // panel makes it, and the browser asks.
  const withoutStepUp = await page.evaluate(async () => {
    const res = await fetch("/v1/tokens", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: "e2e sneaky", scope: "TOKEN_SCOPE_READ_WRITE" }),
    });
    return { status: res.status, reason: res.headers.get("Dockwell-Error") };
  });
  if (withoutStepUp.status !== 403 || withoutStepUp.reason !== "needs_step_up") {
    fail(`POST /v1/tokens from the page without a step-up = ${JSON.stringify(withoutStepUp)}`);
  }
  await page.goto(`${origin}/settings/api-tokens`);
  const revealCreate = page.getByRole("region", { name: "Create a token" });
  await revealCreate.getByRole("textbox", { name: "Name" }).fill("e2e reveal");
  // The card is the checkbox's label, which a person clicks.
  await revealCreate.getByText(/^Plan and apply changes that can be undone/).click();
  if (!(await revealCreate.getByRole("checkbox", { name: /write:undoable/ }).isChecked())) {
    fail("clicking the write card didn't let the token write");
  }
  await revealCreate.getByRole("button", { name: "Create token" }).click();
  const revealMade = page.locator(".tokens-made");
  await revealMade.waitFor();
  await revealMade.getByRole("button", { name: "Show the whole token" }).click();
  const revealer = (await revealMade.locator(".tokens-secret code").innerText()).trim();
  await revealMade.getByRole("button", { name: "Done" }).click();
  const revealTokenId = await page.evaluate(async () => {
    const res = await fetch("/v1/tokens");
    const body = (await res.json()) as { tokens?: { id: string; name: string }[] };
    return body.tokens?.find((t) => t.name === "e2e reveal")?.id ?? "";
  });
  for (const [path, body] of [
    [`/v1/secrets/${secretId}:reveal`, { proof: "anything" }],
    ["/v1/sessions:beginStepUp", { action: "STEP_UP_ACTION_REVEAL_SECRET", target: secretId }],
    ["/v1/sessions:beginStepUp", { action: "STEP_UP_ACTION_CREATE_TOKEN" }],
    ["/v1/sessions:beginStepUp", { action: "STEP_UP_ACTION_ADD_PASSKEY" }],
  ] as const) {
    const r = await fetch(`http://127.0.0.1:${port}${path}`, {
      method: "POST",
      headers: { Authorization: `Bearer ${revealer}`, "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    const text = await r.text();
    if (r.status !== 403 || r.headers.get("Dockwell-Error") !== "needs_session" || text.includes(secretValue)) {
      fail(`POST ${path} with a read-write token = ${r.status} ${r.headers.get("Dockwell-Error")}: ${text}`);
    }
  }
  await page.evaluate(
    async (id) =>
      fetch(`/v1/tokens/${id}:revoke`, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}" }),
    revealTokenId || fail("the token made for the reveal isn't listed"),
  );
  await page.goto(`${origin}/activity`);
  await page
    .getByRole("row", { name: /Revealed the secret DB_PASSWORD/ })
    .first()
    .waitFor();
  step(
    `  ${secretId} added through a plan, revealed with the passkey and on the timeline; a token, and a page's script, were refused`,
  );
  if (fakeSocket !== "") {
    const before = await dockerMade(fakeSocket);
    await runFlows(
      page,
      {
        origin,
        step,
        shoot,
        browser,
        context,
        docker: dockerProbe(fakeSocket),
        socket: fakeSocket,
        bin,
        data,
        env: { DOCKER_HOST: `unix://${fakeSocket}` },
        catalogDir,
        cgroups,
        stopByHand: (id) => dockerStop(fakeSocket, id),
        // A daemon that hangs, as a stuck storage driver makes Docker: it takes calls and answers none.
        hangDocker: () => {
          docker?.kill("SIGSTOP");
          return () => docker?.kill("SIGCONT");
        },
        // A control plane that stops answering and keeps its connections, as a frozen
        // process or a proxy holding them open does.
        freezeControlPlane: () => {
          server?.kill("SIGSTOP");
          return () => server?.kill("SIGCONT");
        },
      },
      values.flow,
      shard,
    );
    // What make docker-panel-e2e does at its end, where only CI could see it.
    step("Docker: what the run made comes off, networks and volumes too");
    const made = await dockerMade(fakeSocket);
    if (!values.flow && shard === undefined && made.networks.length === 0)
      fail("the flow left no network, so this shows nothing about removing one");
    const left = await removeMade(fakeSocket, before);
    if (left.length > 0) fail(`removing what the run made left ${left.join(", ")}`);
  }

  step("sign out on a phone, from More");
  await atWidth(page, { width: 390, height: 844 });
  await page.goto(`${origin}/more`);
  await expectPage(page, "More");
  await page.getByRole("button", { name: "Sign out", exact: true }).click();
  await expectPage(page, "Sign in to Dockwell");
  const left = await page.evaluate(
    async () =>
      (await fetch("/dockwell.v1.AuthService/GetAuthState", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      }).then((r) => r.json())) as { user?: unknown },
  );
  if (left.user) fail(`still signed in after signing out on More: ${JSON.stringify(left)}`);
  step("  signed out");

  try {
    const audit = execFileSync(
      "sqlite3",
      [join(data, "control", "state.db"), "SELECT action FROM audit_events ORDER BY at, id"],
      {
        encoding: "utf8",
      },
    ).trim();
    step(`audit log: ${audit.split("\n").join(", ")}`);
  } catch {
    // sqlite3 isn't installed; the audit log is covered by the Go tests.
  }
  console.log("e2e: passed");
}

try {
  await Promise.race([main(), pageError]);
} catch (err) {
  console.error(`e2e: failed: ${err instanceof Error ? err.message : String(err)}`);
  console.error(log.join("").split("\n").slice(-30).join("\n"));
  console.error(await describePages());
  process.exitCode = 1;
} finally {
  await browser?.close();
  server?.kill("SIGTERM");
  docker?.kill("SIGTERM");
  rmSync(data, { recursive: true, force: true });
  rmSync(storageFixture, { recursive: true, force: true });
  rmSync(tools, { recursive: true, force: true });
  rmSync(cgroups, { recursive: true, force: true });
}
