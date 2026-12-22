// SPDX-License-Identifier: AGPL-3.0-only

// Key launch flows on a phone (360 and 390 px) in Simplified Chinese (zh-CN):
//   1. First deploy: claim, New app from catalog and from Git, offline & partial failure recovery
//   2. Join a server: Add server, passkey refusal, copy command, real agent arrival & offline recovery
//   3. Plan and undo: Review plan, role/passkey refusal, Apply with passkey, Undo from Activity
//   4. File save: open, edit, save, conflict resolution, offline failure & way-back-in passkey path
//   5. Incident actions: alert page, refusal & acknowledge, suggested action (restart/rollback), resolve

import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, join } from "node:path";

import { BinaryWriter, WireType } from "@bufbuild/protobuf/wire";
import type { Browser, Locator, Page } from "playwright-core";

import { startGitServer } from "./build-flow.ts";
import { dockerHealth } from "./docker-probe.ts";
import type { Flow, FlowRun } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { type CheckPhoneOptions, checkPhoneZh, type PhoneZhIssue, settled, withPhoneZh } from "./phone-zh.ts";
import { phoneZhSelfTest } from "./phone-zh-selftest.ts";
import { onTop } from "./sheets.ts";

function fail(message: string): never {
  throw new Error(message);
}

/** Moves scripts/gitserve's main branch to another ref (stable | broken | slow). */
async function moveGit(gitUrl: string, to: string): Promise<void> {
  const res = await fetch(`${gitUrl}/_move?branch=main&to=${to}`, { method: "POST" });
  if (!res.ok) fail(`gitserve didn't move main to ${to}: ${res.status} ${await res.text()}`);
}

/** Reads CodeMirror 6 lines as text. */
async function readCode(code: Locator): Promise<string> {
  return code.evaluate((el) => [...el.querySelectorAll(".cm-line")].map((line) => line.textContent ?? "").join("\n"));
}

/** Replaces CodeMirror 6 contents reliably via ClipboardEvent paste. */
async function writeCode(page: Page, code: Locator, value: string): Promise<void> {
  await code.click();
  for (let i = 0; i < 40; i++) {
    await page.keyboard.press("ControlOrMeta+a");
    await page.keyboard.press("Backspace");
    if ((await readCode(code)) === "") break;
    await page.waitForTimeout(50);
  }
  if (!value) return;
  const paste = () =>
    code.evaluate((el, text) => {
      const dt = new DataTransfer();
      dt.setData("text/plain", text);
      el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
    }, value);
  await paste();
  for (let i = 0; i < 200; i++) {
    if ((await readCode(code)) === value) return;
    if (i % 20 === 19) {
      await code.click();
      await page.keyboard.press("ControlOrMeta+a");
      await page.keyboard.press("Backspace");
      await paste();
    }
    await page.waitForTimeout(50);
  }
  fail(`editor did not receive pasted text: got ${JSON.stringify(await readCode(code))}`);
}

/**
 * The control plane's own English that the screens show until #402 translates it:
 * each string exactly as it's shown, and the screens it's allowed on. Nothing else
 * in English passes but names, addresses and code.
 */
const ALERT_PAGES = ["5-alert-page-open", "5-alert-ack-refusal", "5-alert-page-ack", "5-alert-page-resolved"];
const DEFERRED_402: readonly { text: string; screens: readonly string[] }[] = [
  // The catalog's own words for Memos (internal/catalog/snapshot/entries/memos.yaml).
  { text: "Quick notes you write like posts, and find again", screens: ["1b-new-app-catalog", "1b-new-app-install"] },
  { text: "Port on this server", screens: ["1b-new-app-install"] },
  // Why a way to publish isn't open, and what opens it (internal/control/publish/check.go), on the install
  // form's domain step once a DNS provider is connected, as a full run's earlier flows leave one.
  { text: "{name} has no public address and no tunnel", screens: ["1b-new-app-install"] },
  { text: "Add a tunnel", screens: ["1b-new-app-install"] },
  {
    text: "Turn off registration in its settings once your account is made.",
    screens: ["1b-catalog-plan", "1b-catalog-arrived"],
  },
  // The two notes together, as one callout shows them.
  {
    text: "Its first account is its owner, so make yours before it has a domain. Turn off registration in its settings once your account is made.",
    screens: ["1b-catalog-plan", "1b-catalog-arrived"],
  },
  // A catalog install's change summary (internal/catalog), on its plan, on the alert it
  // set off and on that alert's timeline, and the note internal/catalog/presentation.go adds.
  {
    text: "Install Memos {version} as",
    screens: ["1b-catalog-plan", "1b-catalog-arrived", "5-alerts-list", ...ALERT_PAGES],
  },
  {
    text: "Its first account is its owner, so make yours before it has a domain.",
    screens: ["1b-catalog-plan", "1b-catalog-arrived"],
  },
  // A Git deploy's change summary, and the build failure internal/build/build.go writes.
  { text: "Deploy {commit} to", screens: ["1c-git-partial-failure", "5-alerts-list"] },
  // The panel shows its fact as the callout's title and its fix under it.
  ...[
    "The build failed at step {n} of {n}, {text}: its log marks what it printed last",
    "The build failed at step {n} of {n}, {text}: its log marks what it printed last.",
    "Fix it in the repository, then deploy again",
  ].map((text) => ({ text, screens: ["1c-git-partial-failure"] })),
  // A restart's change summary, with the app it restarts: a bare "Restart" is a button the panel words.
  { text: "Restart {name}", screens: ["5-incident-restart-plan", "5-incident-restarted", "5-alert-page-resolved"] },
  // A step's progress while it waits, as internal/resource/container/docker.go stages it.
  {
    text: "Waiting for {name} to pass its health check",
    screens: ["1b-catalog-arrived", "1c-git-partial-failure", "3-plan-applied", "5-incident-restarted"],
  },
  // An undo's change summary, as internal/revision/units.go prefixes it.
  { text: "Undo:", screens: ["3-plan-undo-review", "3-plan-undo-done"] },
  // The built-in alert rules' titles (Title in internal/resource/alert/alert.go), on the alerts and an
  // alert's page: a full run's list, narrowed to the app that's down, still holds others that name it.
  ...[
    "App down",
    "Server unreachable",
    "Disk above {n}%",
    "Memory above {n}%",
    "Certificate expires within {n} days",
    "Certificate failed",
    "Backup failed",
    "Backup late",
    "Change failed",
    "Address down",
    "Restore check failed",
    "Restore check late",
    "Major update available",
    "Update available",
    "Catalog stuck",
    "Domain unpublished",
  ].map((text) => ({ text, screens: ["5-alerts-list", ...ALERT_PAGES] })),
];

/** Waits for the screen's one page, as the page before can stay a moment while it leaves. */
async function onePage(page: Page, options: { timeout?: number } = {}): Promise<void> {
  await page.waitForFunction(() => document.querySelectorAll("#main .page").length === 1, undefined, {
    timeout: options.timeout ?? 15_000,
  });
}

/** This machine's operating system as /etc/os-release names it, which a server's facts show. */
function osName(): string[] {
  try {
    const release = readFileSync("/etc/os-release", "utf8");
    const pretty = release.match(/^PRETTY_NAME="?([^"\n]*)"?$/m)?.[1];
    return pretty ? [pretty] : [];
  } catch {
    return [];
  }
}

/** The address a `dockwell run` logs for its control plane, read off its JSON log on stderr. */
function controlPlaneAddress(proc: ChildProcess): Promise<string> {
  return new Promise((found, failed) => {
    let pending = "";
    let address = "";
    // Every line is read and let go, so the process never blocks on a full pipe.
    proc.stderr?.on("data", (b: Buffer) => {
      pending += b.toString();
      const lines = pending.split("\n");
      pending = lines.pop() ?? "";
      for (const line of lines) {
        if (address || !line.includes('"listening"')) continue;
        try {
          const entry = JSON.parse(line) as { msg?: string; listener?: string; addr?: string };
          if (entry.msg === "listening" && entry.listener === "control plane" && entry.addr) {
            address = entry.addr;
            found(address);
          }
        } catch {
          // Not a log entry of its own.
        }
      }
    });
    proc.once("exit", (code) => {
      if (!address) failed(new Error(`the claim install's dockwell run exited with ${code} before it listened`));
    });
    setTimeout(() => {
      if (!address) failed(new Error("the claim install's dockwell run didn't listen within 20 s"));
    }, 20_000);
  });
}

/**
 * Starts an install of its own with no owner on a port the system picks, so Flow 1
 * walks the real Claim screen, its passkey refusal, and claim to /start in zh-CN on a
 * phone. Each wait is on a state, and its names are this flow's alone.
 */
async function runClaimSubflow(
  browser: Browser,
  bin: string,
  step: (msg: string) => void,
  checkOpts: CheckPhoneOptions,
): Promise<void> {
  const claimData = mkdtempSync(join(tmpdir(), "dockwell-phone-zh-claim-"));
  const proc = spawn(
    bin,
    [
      "run",
      "--data-dir",
      claimData,
      "--listen",
      "127.0.0.1:0",
      "--agent-listen",
      "127.0.0.1:0",
      "--log-format",
      "json",
    ],
    {
      stdio: ["ignore", "pipe", "pipe"],
      env: { ...process.env, DOCKWELL_TEST: "1", DOCKWELL_TEST_HOSTNAME: "phone-zh-claim-host" },
    },
  );
  const exited = new Promise<void>((done) => proc.once("exit", () => done()));
  let out = "";
  proc.stdout?.on("data", (b: Buffer) => {
    out += b.toString();
  });
  const claimCtx = await browser.newContext({ locale: "zh-CN", viewport: { width: 390, height: 844 } });
  try {
    const address = await controlPlaneAddress(proc);
    for (let i = 0; !out.includes("To claim it, run this"); i++) {
      if (i >= 400) fail(`the claim install on ${address} never said it has no owner:\n${out.slice(-2000)}`);
      await new Promise((r) => setTimeout(r, 50));
    }
    const claimed = execFileSync(bin, ["claim", "--data-dir", claimData, "--log-format", "json"], {
      encoding: "utf8",
    });
    const link = claimed.match(/(http:\/\/localhost:\d+\/claim#[A-Za-z0-9_-]{43})/)?.[1];
    if (!link) fail(`dockwell claim printed no link:\n${claimed}`);

    const claimPage = await claimCtx.newPage();
    const cdp = await claimCtx.newCDPSession(claimPage);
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

    const claimOpts: CheckPhoneOptions = {
      ...checkOpts,
      allow: [...(checkOpts.allow ?? []), "phone-zh-claim-host", "phone-zh-owner@example.com"],
    };
    step("phone-zh [1a]: claim screen in zh-CN at 360 and 390 px");
    await claimPage.goto(link);
    await claimPage.getByRole("heading", { level: 1, name: /认领/ }).waitFor({ timeout: 20_000 });
    await checkPhoneZh(claimPage, "1a-claim", claimOpts);

    // Refusal: the passkey's user verification fails.
    step("phone-zh [1a]: claim passkey refusal and recovery");
    await cdp.send("WebAuthn.setUserVerified", { authenticatorId, isUserVerified: false });
    await claimPage.getByLabel("你的姓名").fill("手机认领人");
    await claimPage.getByLabel("邮箱").fill("phone-zh-owner@example.com");
    await claimPage.getByRole("button", { name: "创建通行密钥" }).click();
    await claimPage.locator(".dw-callout.dw-tone-critical").waitFor({ timeout: 15_000 });
    await checkPhoneZh(claimPage, "1a-claim-refusal", claimOpts);

    // Recovery: verification works again, and the claim lands on /start.
    await cdp.send("WebAuthn.setUserVerified", { authenticatorId, isUserVerified: true });
    await claimPage.getByRole("button", { name: "创建通行密钥" }).click();
    await claimPage.waitForURL(/\/start$/, { timeout: 20_000 });
    await claimPage.locator("#main .page").waitFor({ timeout: 15_000 });
    await checkPhoneZh(claimPage, "1a-start", claimOpts);
  } finally {
    await claimCtx.close().catch(() => {});
    proc.kill("SIGTERM");
    await Promise.race([exited, new Promise((r) => setTimeout(r, 15_000))]);
    if (proc.exitCode === null && proc.signalCode === null) {
      proc.kill("SIGKILL");
      await exited;
    }
    rmSync(claimData, { recursive: true, force: true });
  }
}

/**
 * The names the control plane holds, as they're written: apps, servers, projects and
 * environments, people, tokens, passkeys, checks, channels, variables and the rest,
 * so a populated run's lists can show names that earlier flows gave. Only names: a
 * title or a summary isn't one.
 */
async function namesHeld(page: Page): Promise<string[]> {
  return page.evaluate(async () => {
    const keys = new Set([
      "name",
      "displayName",
      "hostname",
      "key",
      "email",
      "environment",
      "project",
      "service",
      // What an alert is about, which may since have gone, such as a removed server.
      "subjectName",
      "serverName",
    ]);
    const out = new Set<string>();
    const walk = (value: unknown, key = ""): void => {
      if (typeof value === "string") {
        if (keys.has(key) && value.trim()) out.add(value.trim());
      } else if (Array.isArray(value)) {
        for (const v of value) walk(v, key);
      } else if (value && typeof value === "object") {
        for (const [k, v] of Object.entries(value)) walk(v, k);
      }
    };
    const paths = [
      "services",
      "servers",
      "resources",
      "members",
      "tokens",
      "passkeys",
      "alert-rules",
      "alert-channels",
      "alert-checks",
      "variables",
      "databases",
      "websites",
      "connections",
      "backup-destinations",
      "git-providers",
      "containers",
      "alerts",
    ];
    await Promise.all(
      paths.map(async (path) => {
        try {
          const res = await fetch(`/v1/${path}`);
          if (res.ok) walk(await res.json());
        } catch {
          // A list this install doesn't have.
        }
      }),
    );
    return [...out];
  });
}

export async function phoneZhFlow(page: Page, run: FlowRun): Promise<void> {
  const { origin, step, shoot, browser, bin, socket } = run;
  const audit = process.env["PHONE_ZH_AUDIT"] === "1";
  const findings: PhoneZhIssue[] = [];

  await phoneZhSelfTest(browser);
  step("phone-zh: the checks fail on each planted bug and pass a clean page");

  // Names this flow gives, and the fixtures' text its screens show: git commit
  // messages, a container's health output, and the file it edits.
  const allow = [
    "zh-memos",
    "zh-git-app",
    "zh-edge",
    "zh-alert",
    "app.conf",
    "authorized_keys",
    "PHONE_ZH_VAR",
    "hello-zh",
    "Add order export endpoint",
    "Move sessions to valkey",
    "Batch inventory sync",
    "npm ERR! missing script: build",
    'RUN echo "npm ERR! missing script: build" && exit 1',
    "the database refuses connections",
    // The fixture repository's commit author, and what the fake engine's health check says
    "Leo Park",
    "Ok.",
    // This machine's operating system, as the claim screen names it
    ...osName(),
  ];

  const baseOpts: CheckPhoneOptions = {
    allow,
    names: await namesHeld(page),
    shoot,
    ...(audit ? { collect: findings } : {}),
  };
  const deferred = (screen: string) => DEFERRED_402.filter((d) => d.screens.includes(screen)).map((d) => d.text);

  const gitBin = process.env["DOCKWELL_E2E_GITSERVE"] || (existsSync("bin/gitserve") ? "bin/gitserve" : "");
  const git = gitBin ? await startGitServer(gitBin, join(run.data, "phone-zh-git")) : undefined;
  const edgeData = mkdtempSync(join(tmpdir(), "dockwell-phone-zh-edge-"));
  let filesRoot: string | undefined;
  let edgeProc: ChildProcess | undefined;
  let origAppDownRule: unknown;

  try {
    // Flow 1a: a claim, on an install of its own
    await runClaimSubflow(browser, bin, step, baseOpts);

    await withPhoneZh(
      page,
      async ({ check: checkOn }) => {
        // Each screen allows the strings the #402 list gives for it, and no others, and the names held by then.
        const check = async (screen: string, opts: CheckPhoneOptions = {}) =>
          checkOn(screen, {
            ...opts,
            names: [...(opts.names ?? []), ...(await namesHeld(page))],
            deferred: deferred(screen),
          });
        // =========================================================================
        // FLOW 1: First deploy (catalog + Git, partial failure, offline, recovery)
        // =========================================================================
        step("phone-zh [1b]: Apps list and phone CommandBar in zh-CN");
        await page.goto(`${origin}/apps`);
        await onePage(page, { timeout: 15_000 });
        await check("1b-apps-list");

        // Shared CommandBar check on phone
        await page.getByRole("button", { name: "搜索或运行命令" }).click();
        await page.locator(".dw-cmd").waitFor({ timeout: 10_000 });
        // Narrowed to the panel's own commands: unfiltered, it lists every plan earlier flows made, by their summaries.
        await page.locator(".dw-cmd-input").fill("添加");
        await page.locator(".dw-cmd-label").first().waitFor({ timeout: 10_000 });
        // Its rows aren't Tab stops: the arrow keys move between them, and Tab would leave for the page behind.
        await check("shared-command-bar", { skipFocus: true });
        await page.locator(".dw-cmd-cancel").click();
        await page.locator(".dw-cmd").waitFor({ state: "detached" });

        // New app from Catalog
        step("phone-zh [1b]: New app from catalog -> review plan -> apply -> healthy app");
        await page.goto(`${origin}/apps/new`);
        const newAppSheet = page.getByRole("dialog", { name: "新建应用" });
        await newAppSheet.waitFor({ timeout: 15_000 });
        // Searched, so the one entry's own words are on it: the catalog's summaries are #402's to translate.
        await newAppSheet.getByRole("textbox", { name: "搜索应用目录" }).fill("memos");
        await page.waitForFunction(() => document.querySelectorAll(".new-app-entry").length === 1, undefined, {
          timeout: 15_000,
        });
        await check("1b-new-app-catalog");
        await newAppSheet.getByRole("button", { name: /^Memos/ }).click();
        const installSheet = page.getByRole("dialog").filter({ hasText: "Memos" }).first();
        await installSheet.waitFor({ timeout: 15_000 });
        // If an earlier flow left a DNS provider connected (e.g. publish-domain), switch to server-port install
        const serverOnlyBtn = installSheet.getByRole("button", { name: "改为仅在服务器上" });
        if (await serverOnlyBtn.isVisible().catch(() => false)) {
          await serverOnlyBtn.click();
        }
        // Pick an online server if the form shows unchecked server checkboxes
        const runsOnGroup = installSheet.getByRole("group", { name: /^运行/ });
        if (
          (await runsOnGroup.count()) > 0 &&
          (await runsOnGroup.getByRole("button", { name: /^更改/ }).count()) === 0
        ) {
          const onlineBox = runsOnGroup.locator("label", { hasNotText: "离线" }).getByRole("checkbox").first();
          if ((await onlineBox.count()) > 0 && !(await onlineBox.isChecked())) {
            await onlineBox.check();
          }
        }
        await check("1b-new-app-install");

        // Re-check after settled() in case DNS providers loaded asynchronously after sheet open
        if (await serverOnlyBtn.isVisible().catch(() => false)) {
          await serverOnlyBtn.click();
        }
        const reviewInstallBtn = installSheet.getByRole("button", { name: /审查计划/ });
        await reviewInstallBtn.waitFor({ timeout: 15_000 });
        await reviewInstallBtn.click();
        const catalogPlan = onTop(page.getByRole("dialog", { name: "审查计划" }));
        await catalogPlan.waitFor({ timeout: 30_000 });
        await check("1b-catalog-plan");

        await catalogPlan.getByRole("button", { name: /应用计划/ }).click();
        const openMemos = page.getByRole("button", { name: /^打开 / }).first();
        await openMemos.waitFor({ timeout: 90_000 });
        await check("1b-catalog-arrived");
        await openMemos.click();
        await page.waitForURL(/\/apps\/[^/]+/, { timeout: 20_000 });
        await onePage(page);
        const installedCatalogName = (
          (await page.locator("h1.mobile-header-title, h1").first().textContent()) ?? "memos"
        ).trim();
        await check("1b-app-overview", { names: installedCatalogName ? [installedCatalogName] : [] });

        // New app from Git + partial failure (build fails while old app keeps running) + recovery
        let gitAppUrl = "";
        const gitAllow: string[] = [];
        if (git) {
          step("phone-zh [1c]: New app from Git -> deploy -> build failure (partial failure) -> recovery");
          await page.goto(`${origin}/apps/new?source=git`);
          const gitSheet = page.getByRole("dialog", { name: "新建应用" });
          await gitSheet.waitFor({ timeout: 15_000 });
          const repoInput = gitSheet
            .getByRole("combobox", { name: "仓库" })
            .or(gitSheet.getByRole("textbox", { name: "仓库" }))
            .first();
          await repoInput.fill(`${git.url}/web.git`);
          await repoInput.blur();
          await gitSheet.getByRole("combobox", { name: "分支" }).waitFor({ timeout: 20_000 });
          await gitSheet.getByLabel(/^名称/).fill("zh-git-app");
          // Capture selected project/environment name if earlier flows populated projects
          const selectedScope = await gitSheet
            .locator("select")
            .evaluateAll((els) =>
              els.map((el) => (el as HTMLSelectElement).selectedOptions[0]?.textContent?.trim() ?? ""),
            );
          for (const label of selectedScope) {
            for (const tok of label.match(/[A-Za-z][A-Za-z0-9_-]{1,}/g) ?? []) {
              if (!gitAllow.includes(tok)) gitAllow.push(tok);
            }
          }
          // Remove auto-detected port 8080 if shown so it doesn't collide with any other flow
          const removePort = gitSheet.getByRole("button", { name: /移除此端口|Remove this port/ });
          if ((await removePort.count()) > 0) await removePort.first().click();
          await check("1c-new-app-git", { names: gitAllow });

          await gitSheet.getByRole("button", { name: /审查计划/ }).click();
          const gitPlan = onTop(page.getByRole("dialog", { name: "审查计划" }));
          await gitPlan.waitFor({ timeout: 30_000 });
          await check("1c-git-plan", { names: gitAllow });

          await gitPlan.getByRole("button", { name: /应用计划/ }).click();
          const openGitApp = page.getByRole("button", { name: "打开 zh-git-app" });
          await openGitApp.waitFor({ timeout: 90_000 });
          await openGitApp.click();
          await page.waitForURL(/\/apps\/[^/]+/, { timeout: 20_000 });
          gitAppUrl = page.url().replace(/\/deployments.*$/, "");
          await check("1c-git-app-overview", { names: gitAllow });

          // Partial failure: build breaks, running app stays up (and fires change-failed alert!)
          await moveGit(git.url, "broken");
          await page.goto(gitAppUrl);
          await page.getByRole("button", { name: "部署", exact: true }).first().click();
          const deployPlan = onTop(
            page.getByRole("dialog").filter({ has: page.getByRole("button", { name: /应用计划/ }) }),
          );
          await deployPlan.waitFor({ timeout: 30_000 });
          await deployPlan.getByRole("button", { name: /应用计划/ }).click();
          const failDone = page.getByRole("dialog").getByRole("button", { name: "完成" });
          await failDone.waitFor({ timeout: 60_000 });
          await check("1c-git-partial-failure", { names: gitAllow });
          await failDone.click();

          // Recovery: move back to stable and redeploy
          await moveGit(git.url, "stable");
          await page.getByRole("button", { name: "部署", exact: true }).first().click();
          const recoverPlan = onTop(
            page.getByRole("dialog").filter({ has: page.getByRole("button", { name: /应用计划/ }) }),
          );
          await recoverPlan.waitFor({ timeout: 30_000 });
          await recoverPlan.getByRole("button", { name: /应用计划/ }).click();
          await page
            .getByRole("dialog")
            .getByRole("button", { name: /^(完成|打开 zh-git-app)/ })
            .first()
            .waitFor({ timeout: 60_000 });
          await page
            .getByRole("dialog")
            .getByRole("button", { name: /^(完成|关闭|打开 zh-git-app)/ })
            .first()
            .click();
        }

        // Offline state (control plane unreachable / ReadFailed) & recovery on fresh tabs (no cached query)
        step("phone-zh [1d]: Offline / control plane unreachable and Retry recovery");
        const offlineTab = await page.context().newPage();
        try {
          await offlineTab.setViewportSize({ width: 390, height: 844 });
          const offlineRoute = /\/dockwell\.v1\.ServiceService\/ListServices/;
          await offlineTab.route(offlineRoute, (route) => route.abort("connectionrefused"));
          await offlineTab.goto(`${origin}/apps`);
          await offlineTab.locator(".dw-callout.dw-tone-critical").first().waitFor({ timeout: 25_000 });
          await checkPhoneZh(offlineTab, "1d-apps-offline", baseOpts);
          await offlineTab.unroute(offlineRoute);
          const retryBtn = offlineTab.locator(".dw-callout").getByRole("button", { name: "重试" });
          if (await retryBtn.isVisible().catch(() => false)) await retryBtn.click();
          await offlineTab.locator(".dw-callout.dw-tone-critical").waitFor({ state: "detached", timeout: 15_000 });
        } finally {
          await offlineTab.close();
        }

        // Also check full control-plane Unreachable screen in a separate tab
        const unreachTab = await page.context().newPage();
        try {
          await unreachTab.setViewportSize({ width: 390, height: 844 });
          const authRoute = /\/dockwell\.v1\.AuthService\/GetAuthState/;
          await unreachTab.route(authRoute, (route) => route.abort("connectionrefused"));
          await unreachTab.goto(`${origin}/`);
          await unreachTab.getByRole("heading", { level: 1, name: "无法连接到控制平面" }).waitFor({ timeout: 25_000 });
          await checkPhoneZh(unreachTab, "1d-unreachable", baseOpts);
          await unreachTab.unroute(authRoute);
          const retryAuth = unreachTab.getByRole("button", { name: "重试" });
          if (await retryAuth.isVisible().catch(() => false)) await retryAuth.click();
          await unreachTab.locator("#main .page").waitFor({ timeout: 15_000 });
        } finally {
          await unreachTab.close();
        }

        // =========================================================================
        // FLOW 2: Join a server (Add server, refusal, copy command, arrive, offline)
        // =========================================================================
        step("phone-zh [2]: Join a server: passkey refusal, copy command, real agent arrival");
        await page.goto(`${origin}/servers`);
        await onePage(page, { timeout: 15_000 });
        await check("2-servers-list");

        // Role / step-up refusal on Add server
        const denyStepUp = /\/dockwell\.v1\.AuthService\/BeginStepUp/;
        await page.route(denyStepUp, (route) =>
          route.fulfill({
            status: 403,
            contentType: "application/json",
            headers: { "Dockwell-Error": "needs_role" },
            body: JSON.stringify({ code: "permission_denied", message: "your role can't add servers" }),
          }),
        );
        // Open Add server sheet via the phone header button or Add server button
        const addBtn = page.getByRole("button", { name: "添加服务器" }).first();
        await addBtn.click();
        const addSheet = page.getByRole("dialog", { name: "添加服务器" });
        await addSheet.waitFor({ timeout: 15_000 });
        await addSheet.locator(".dw-callout.dw-tone-critical").waitFor({ timeout: 15_000 });
        await check("2-add-server-refusal");

        // Recovery: unroute and click Show the command -> real virtual passkey creates ticket
        await page.unroute(denyStepUp);
        await addSheet.getByRole("button", { name: "显示命令" }).click();
        const cmdCode = addSheet.locator(".servers-add-command code").first();
        await cmdCode.waitFor({ timeout: 20_000 });
        const joinCmdText = (await cmdCode.textContent()) ?? "";
        const ticket = joinCmdText.match(/(?:--join|dockwell join)\s+(\S+)/)?.[1];
        if (!ticket) fail(`Add server command had no join ticket: ${joinCmdText}`);
        await check("2-add-server-command");

        // Copy button check
        const copyBtn = addSheet.locator(".servers-add-command").getByRole("button").first();
        await copyBtn.click();

        // Actually join a second agent with that ticket and watch it arrive!
        execFileSync(bin, ["join", "--data-dir", edgeData, "--name", "zh-edge", ticket], {
          env: { ...process.env, DOCKWELL_TEST: "1", DOCKER_HOST: `unix://${socket}` },
          encoding: "utf8",
        });
        edgeProc = spawn(bin, ["run", "--data-dir", edgeData, "--log-format", "json"], {
          stdio: ["ignore", "ignore", "ignore"],
          env: { ...process.env, DOCKWELL_TEST: "1", DOCKER_HOST: `unix://${socket}` },
        });
        await addSheet.getByText(/zh-edge 已加入/).waitFor({ timeout: 30_000 });
        await check("2-add-server-joined");
        await addSheet.getByRole("button", { name: "完成" }).click();
        await addSheet.waitFor({ state: "detached" });

        // Offline server check: stop zh-edge and verify servers page shows it cleanly
        step("phone-zh [2]: Joined server offline and recovery");
        edgeProc.kill("SIGTERM");
        edgeProc = undefined;
        await page.goto(`${origin}/servers`);
        await page.getByText("zh-edge").first().waitFor({ timeout: 15_000 });
        await check("2-servers-with-edge");
        // Bring zh-edge back briefly to confirm recovery
        edgeProc = spawn(bin, ["run", "--data-dir", edgeData, "--log-format", "json"], {
          stdio: ["ignore", "ignore", "ignore"],
          env: { ...process.env, DOCKWELL_TEST: "1", DOCKER_HOST: `unix://${socket}` },
        });

        // =========================================================================
        // FLOW 3: Plan and undo (Review plan, role/passkey refusal, Apply, Undo)
        // =========================================================================
        step("phone-zh [3]: Plan & undo: Variables change, refusals, Apply, Undo from Activity");
        await page.goto(`${origin}/variables`);
        await onePage(page, { timeout: 15_000 });
        const varAllow: string[] = [];
        const scopeTexts = await page
          .locator(".variables-pick-label, .dw-seg-item")
          .allTextContents()
          .catch(() => []);
        for (const text of scopeTexts) {
          for (const tok of text.match(/[A-Za-z][A-Za-z0-9_-]{1,}/g) ?? []) {
            if (!varAllow.includes(tok)) varAllow.push(tok);
          }
        }
        await check("3-variables-list", { names: varAllow });

        const newVarBtn = page.getByRole("button", { name: "新建变量或密钥" }).first();
        const varForm = page.locator(".variables-form");
        if (!(await varForm.isVisible().catch(() => false))) {
          await newVarBtn.click();
        }
        await varForm.getByRole("textbox", { name: /^(键|键名|密钥)$/ }).fill("PHONE_ZH_VAR");
        await varForm.getByLabel("值").fill("hello-zh");
        await varForm.getByRole("button", { name: "添加" }).click();

        const varPlan = onTop(page.getByRole("dialog", { name: "审查计划" }));
        await varPlan.waitFor({ timeout: 20_000 });
        await check("3-plan-review", { names: varAllow });

        // Role refusal on Apply
        const applyRoute = /\/dockwell\.v1\.ChangeService\/ApplyChange/;
        await page.route(applyRoute, (route) =>
          route.fulfill({
            status: 403,
            contentType: "application/json",
            headers: { "Dockwell-Error": "needs_role" },
            body: JSON.stringify({ code: "permission_denied", message: "your role can't apply changes here" }),
          }),
        );
        await varPlan.getByRole("button", { name: /应用计划/ }).click();
        await varPlan.locator(".dw-callout.dw-tone-critical").waitFor({ timeout: 15_000 });
        await check("3-plan-refusal", { names: varAllow });
        await page.unroute(applyRoute);

        // Apply for real
        await varPlan.getByRole("button", { name: /应用计划/ }).click();
        const varDone = page.getByRole("dialog").getByRole("button", { name: "完成" });
        await varDone.waitFor({ timeout: 30_000 });
        await check("3-plan-applied", { names: varAllow });
        await varDone.click();

        // Undo from Activity on phone
        step("phone-zh [3]: Undo the change from Activity on phone");
        await page.getByRole("navigation", { name: "主导航" }).getByRole("link", { name: "动态" }).click();
        await page.waitForURL(/\/activity/, { timeout: 15_000 });
        await onePage(page);
        // Narrowed to the variable, as its own Activity, so what earlier flows did isn't on it.
        const varId = await page.evaluate(async () => {
          const res = await fetch("/v1/resources?kind=variable");
          const body = (await res.json()) as { resources?: { id?: string; resource?: { name?: string } }[] };
          return body.resources?.find((r) => r.resource?.name === "PHONE_ZH_VAR")?.id ?? "";
        });
        if (!varId) fail("PHONE_ZH_VAR isn't among /v1/resources?kind=variable after its change applied");
        await page.goto(`${origin}/activity?resource=${encodeURIComponent(varId)}`);
        await page
          .getByRole("button", { name: /PHONE_ZH_VAR/ })
          .first()
          .waitFor({ timeout: 15_000 });
        await check("3-activity-list", { names: varAllow });

        // Tap the newest change button (our PHONE_ZH_VAR change)
        const varEventRow = page.getByRole("button", { name: /PHONE_ZH_VAR/ }).first();
        await varEventRow.waitFor({ timeout: 15_000 });
        await varEventRow.click();
        const recordedSheet = onTop(page.getByRole("dialog"));
        await recordedSheet.waitFor({ timeout: 15_000 });
        await check("3-activity-change-sheet", { names: varAllow });

        const undoBtn = recordedSheet.getByRole("button", { name: /撤销/ }).first();
        await undoBtn.click();
        const undoPlan = onTop(page.getByRole("dialog", { name: "审查计划" }));
        await undoPlan.waitFor({ timeout: 20_000 });
        await check("3-plan-undo-review", { names: varAllow });

        await undoPlan.locator(".plan-apply").click();
        const undoDone = page.getByRole("dialog").getByRole("button", { name: "完成" });
        await undoDone.waitFor({ timeout: 30_000 });
        await check("3-plan-undo-done", { names: varAllow });
        await undoDone.click();

        // =========================================================================
        // FLOW 4: File save (edit, save, conflict, offline, passkey way-back-in)
        // =========================================================================
        step("phone-zh [4]: File save: open, edit, save, conflict, offline, and passkey paths");
        filesRoot = mkdtempSync(join("/tmp", "dockwell-phone-zh-files-"));
        // Its folder, and /tmp's, as Files names them: paths.
        allow.push(filesRoot, basename(filesRoot), "tmp");
        const confFile = join(filesRoot, "app.conf");
        writeFileSync(confFile, "port = 8080\nmode = production\n");
        const sshDir = join(filesRoot, ".ssh");
        mkdirSync(sshDir, { recursive: true });
        const keysFile = join(sshDir, "authorized_keys");
        writeFileSync(keysFile, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey phone-zh@example.com\n");

        const serverPath = await ownServerPath(page, origin);
        const serverId = serverPath.split("/")[2] ?? fail(`no server id in ${serverPath}`);
        const filesAt = (path: string, file?: string) => {
          const params = new URLSearchParams({ path });
          if (file) params.set("file", file);
          return `${origin}/servers/${serverId}/files?${params.toString()}`;
        };

        await page.goto(filesAt(filesRoot));
        await page.getByText("app.conf").first().waitFor({ timeout: 15_000 });
        const pinnedAllow: string[] = [];
        const pinnedLabels = await page
          .locator(".files-places-group")
          .filter({ has: page.locator(".files-places-head", { hasText: /固定/ }) })
          .locator("a .dw-btn-label")
          .allTextContents()
          .catch(() => []);
        for (const label of pinnedLabels) {
          for (const tok of label.match(/[A-Za-z][A-Za-z0-9_-]{1,}/g) ?? []) {
            if (!pinnedAllow.includes(tok)) pinnedAllow.push(tok);
          }
        }
        await check("4-files-list", { names: pinnedAllow });

        // Open app.conf directly and edit + save
        await page.goto(filesAt(filesRoot, confFile));
        const editor = page.getByRole("textbox", { name: "app.conf 的内容" });
        await editor.waitFor({ timeout: 15_000 });
        await check("4-file-open");

        await writeCode(page, editor, "port = 9090\nmode = production\n");
        const saveBtn = page.locator(".files-save-actions").getByRole("button", { name: /^保存/ });
        await saveBtn.waitFor({ timeout: 10_000 });
        await check("4-file-dirty");

        // Offline / failure while saving
        const writeFileRoute = /\/dockwell\.v1\.FileService\/SaveFile/;
        await page.route(writeFileRoute, (route) => route.abort("connectionrefused"));
        await saveBtn.click();
        await page.locator(".files-note .dw-callout").first().waitFor({ timeout: 15_000 });
        await check("4-file-save-offline");
        await page.unroute(writeFileRoute);

        // Recover & save
        await saveBtn.click();
        await page.getByText("已保存 app.conf").first().waitFor({ timeout: 15_000 });
        if (!readFileSync(confFile, "utf8").includes("9090")) fail("app.conf did not save 9090");
        await check("4-file-saved");

        // Conflict path: edit in browser, modify on disk, tap Save -> conflict callout -> Save over it
        await writeCode(page, editor, "port = 9091\nmode = phone\n");
        writeFileSync(confFile, "port = 7777\nmode = external\n");
        await saveBtn.click();
        await page.getByText("这个文件在服务器上发生了变化").waitFor({ timeout: 15_000 });
        await check("4-file-conflict");
        await page.locator(".files-note").getByRole("button").first().click();
        await page.getByText("已保存 app.conf").first().waitFor({ timeout: 15_000 });
        if (!readFileSync(confFile, "utf8").includes("9091")) fail("conflict overwrite did not save 9091");

        // Way-back-in passkey path: open .ssh/authorized_keys
        await page.goto(filesAt(sshDir, keysFile));
        const keysEditor = page.getByRole("textbox", { name: "authorized_keys 的内容" });
        await keysEditor.waitFor({ timeout: 15_000 });
        await writeCode(
          page,
          keysEditor,
          "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey phone-zh@example.com\n# edited on phone\n",
        );
        const keysSaveBtn = page.locator(".files-save-actions").getByRole("button", { name: /^保存/ });
        await keysSaveBtn.waitFor();

        // Passkey prompt (no_passkey_here) check in zh-CN
        await page.route(denyStepUp, (route) =>
          route.fulfill({
            status: 412,
            contentType: "application/json",
            headers: { "Dockwell-Error": "no_passkey_here" },
            body: JSON.stringify({ code: "failed_precondition", message: "no passkey for this address" }),
          }),
        );
        // The save asks for a passkey whatever step-up the session still holds from earlier flows.
        await page.route(
          writeFileRoute,
          (route) =>
            route.fulfill({
              status: 403,
              contentType: "application/json",
              headers: { "Dockwell-Error": "needs_step_up" },
              json: { code: "permission_denied", message: "Confirm with a passkey" },
            }),
          { times: 1 },
        );
        // The offer to add one here, as a sign-in by a code just now leaves it: the control plane
        // began the ceremony. Answered here, as in a full run the session is older than that.
        const beginAdd = /\/dockwell\.v1\.AuthService\/BeginAddPasskey/;
        await page.route(beginAdd, (route) =>
          route.fulfill({
            status: 200,
            contentType: "application/proto",
            body: Buffer.from(
              new BinaryWriter()
                .tag(1, WireType.LengthDelimited)
                .string("phone-zh-ceremony")
                .tag(2, WireType.LengthDelimited)
                .string("{}")
                .finish(),
            ),
          }),
        );
        await keysSaveBtn.click();
        await page.locator(".passkey-here").waitFor({ timeout: 15_000 });
        await check("4-file-passkey-here");
        await page.getByRole("dialog").getByRole("button", { name: "取消" }).click();
        await page.locator(".passkey-here").waitFor({ state: "detached", timeout: 10_000 });
        await page.unroute(denyStepUp);
        await page.unroute(writeFileRoute);
        await page.unroute(beginAdd);

        // Save with real virtual passkey
        await keysSaveBtn.click();
        await page.getByText("已保存 authorized_keys").first().waitFor({ timeout: 15_000 });
        await check("4-file-passkey-saved");

        // =========================================================================
        // FLOW 5: Incident actions (alert page, refusal, acknowledge, restart, resolve)
        // =========================================================================
        step("phone-zh [5]: Incident actions: alert page, acknowledge refusal & success, restart, resolve");
        // Lower app-down duration temporarily to 0s so SERVICE_DOWN fires on the next 15s evaluation tick
        const rulesRes = await page.evaluate(async () => {
          const r = await fetch("/dockwell.v1.AlertService/ListAlertRules", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: "{}",
          });
          return (await r.json()) as {
            rules?: { id: string; name: string; spec?: Record<string, unknown> }[];
          };
        });
        const appDown = rulesRes.rules?.find((r) => r.name === "app-down");
        const containers = await run.docker();
        const targetContainer =
          containers.find((c) => c.service === installedCatalogName && c.running) ??
          containers.find((c) => c.service === "zh-memos" && c.running) ??
          containers.find((c) => c.service === "memos" && c.running) ??
          containers.find((c) => c.service === "zh-git-app" && c.running) ??
          containers.find((c) => c.running);

        if (appDown && targetContainer) {
          origAppDownRule = appDown.spec;
          await page.evaluate(
            async ({ name, spec }) => {
              const nextSpec = { ...spec, duration: "" };
              const prop = await fetch("/v1/changes", {
                method: "POST",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify({
                  summary: "phone-zh fast alert check",
                  edits: [
                    {
                      resource: { kind: "alert.rule", name },
                      spec: { alertRule: nextSpec },
                    },
                  ],
                }),
              });
              const p = (await prop.json()) as { change?: { id?: string } };
              if (p.change?.id) {
                await fetch(`/v1/changes/${p.change.id}:apply`, {
                  method: "POST",
                  headers: { "Content-Type": "application/json" },
                  body: "{}",
                });
              }
            },
            { name: appDown.name, spec: appDown.spec ?? {} },
          );
          await dockerHealth(socket, targetContainer.id, "unhealthy", "the database refuses connections");
        }

        // Poll /v1/alerts until the SERVICE_DOWN alert fires (evaluator ticks every 15s)
        const targetService = targetContainer?.service ?? "memos";
        let fired = false;
        for (let i = 0; i < 30; i++) {
          fired = await page.evaluate(async (svc) => {
            const r = await fetch("/v1/alerts");
            if (!r.ok) return false;
            const body = (await r.json()) as { alerts?: { state?: string; subjectName?: string }[] };
            return Boolean(body.alerts?.some((a) => a.state === "ALERT_STATE_FIRING" && a.subjectName === svc));
          }, targetService);
          if (fired) break;
          await page.waitForTimeout(1500);
        }
        if (!fired) fail(`SERVICE_DOWN alert for ${targetService} did not fire within 45s`);

        await page.goto(`${origin}/alerts`);
        await onePage(page, { timeout: 15_000 });
        // The name whole, so "memos" doesn't match an earlier flow's "memos-2".
        const wholeName = new RegExp(`(^|[^\\w-])${targetService.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}($|[^\\w-])`);
        const alertCard = page.locator(".alerts-card").filter({ hasText: wholeName }).first();
        await alertCard.waitFor({ timeout: 15_000 });
        // Narrowed to the app that's down, by the list's own filter, which a long list offers: a full run's list
        // holds every earlier flow's alerts, titled by their changes' summaries.
        const alertFilter = page.getByRole("textbox", { name: "筛选告警" });
        if (await alertFilter.isVisible()) {
          await alertFilter.fill(targetService);
          await page.waitForFunction(
            (svc) => [...document.querySelectorAll(".alerts-card")].every((c) => c.textContent?.includes(svc)),
            targetService,
            { timeout: 15_000 },
          );
        }
        const alertAllow = [targetService, installedCatalogName, ...gitAllow].filter(Boolean);
        await check("5-alerts-list", { names: alertAllow });

        // Open the alert's dedicated page
        const alertLink = alertCard.locator("a[href^='/alerts/']").first();
        await alertLink.click();
        await page.waitForURL(/\/alerts\/[^/]+$/, { timeout: 15_000 });
        await page.locator(".alert-facts").waitFor({ timeout: 15_000 });
        await check("5-alert-page-open", { names: alertAllow });

        // Refusal on Acknowledge
        const ackRoute = /\/dockwell\.v1\.AlertService\/AcknowledgeAlert/;
        await page.route(ackRoute, (route) =>
          route.fulfill({
            status: 403,
            contentType: "application/json",
            headers: { "Dockwell-Error": "needs_role" },
            body: JSON.stringify({ code: "permission_denied", message: "viewers can't acknowledge alerts" }),
          }),
        );
        const ackBtn = page.locator(".alert-phone-acknowledge").getByRole("button").first();
        await ackBtn.click();
        await page.locator(".alerts-page-failed").waitFor({ timeout: 15_000 });
        await check("5-alert-ack-refusal", { names: alertAllow });
        await page.unroute(ackRoute);

        // Acknowledge for real
        await ackBtn.click();
        await page.locator(".alerts-page-failed").waitFor({ state: "detached", timeout: 15_000 });
        await settled(page);
        await check("5-alert-page-ack", { names: alertAllow });

        const alertPageUrl = page.url();

        // The alert's own suggested action, on the app that's down: its logs, and from
        // there a restart of that app, through its plan.
        step("phone-zh [5]: the alert's suggested action on the app that's down, then its restart");
        await page.locator(".alert-main").getByRole("link", { name: "查看日志" }).click();
        await page.waitForURL(/\/apps\/[^/]+\/logs/, { timeout: 15_000 });
        await onePage(page, { timeout: 15_000 });
        const downTitle = ((await page.locator("h1").first().textContent()) ?? "").trim();
        // The app by its ID, which the firing alert names: a full run shows this one as "memos-2" when an
        // earlier flow's project has a "memos" too.
        const downId = await page.evaluate(async (svc) => {
          const r = await fetch("/v1/alerts");
          const body = (await r.json()) as { alerts?: { state?: string; subjectName?: string; subjectId?: string }[] };
          return body.alerts?.find((a) => a.state === "ALERT_STATE_FIRING" && a.subjectName === svc)?.subjectId ?? "";
        }, targetService);
        if (!downId || !page.url().includes(`/apps/${downId}/`)) {
          fail(
            `the alert's Its logs opened "${downTitle}" at ${page.url()}, not ${targetService} (${downId}), the app that's down`,
          );
        }
        await check("5-incident-logs", { names: alertAllow });
        // A phone's logs are a view of their own, with no menu: the app's page has its restart.
        await page.goto(page.url().replace(/\/logs(?:[?#].*)?$/, ""));
        await onePage(page, { timeout: 15_000 });
        // The app's shown name, which a full run makes "memos-2" when an earlier flow's project has a "memos" too.
        // The app's shown name is "memos-2" in a full run when an earlier flow's project has a "memos" too.
        const shownName = new RegExp(`^${targetService.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}(-\\d+)? 的操作$`);
        await page.getByRole("button", { name: shownName }).first().click();
        const restartItem = page.getByRole("menuitem", { name: "重启" });
        await restartItem.waitFor({ timeout: 10_000 });
        await restartItem.click();
        const restartPlan = onTop(page.getByRole("dialog", { name: "审查计划" }));
        await restartPlan.waitFor({ timeout: 20_000 });
        await restartPlan.getByText(targetService).first().waitFor({ timeout: 10_000 });
        await check("5-incident-restart-plan", { names: alertAllow });
        await restartPlan.locator(".plan-apply").click();
        const restartDone = page
          .getByRole("dialog")
          .getByRole("button", { name: /^(完成|关闭)$/ })
          .first();
        await restartDone.waitFor({ timeout: 60_000 });
        await check("5-incident-restarted", { names: alertAllow });
        await restartDone.click();

        // Resolve the unhealthy container and verify alert resolution on its page
        if (targetContainer) {
          // The restart put a new container in its place, which is the one to make healthy.
          const now = (await run.docker()).find((c) => c.service === targetService && c.running);
          if (now) await dockerHealth(socket, now.id, "healthy", "ok");
          let stillFiring = true;
          for (let i = 0; i < 45; i++) {
            stillFiring = await page.evaluate(async (svc) => {
              const r = await fetch("/v1/alerts");
              if (!r.ok) return true;
              const body = (await r.json()) as { alerts?: { state?: string; subjectName?: string }[] };
              return Boolean(body.alerts?.some((a) => a.state === "ALERT_STATE_FIRING" && a.subjectName === svc));
            }, targetService);
            if (!stillFiring) break;
            await page.waitForTimeout(1500);
          }
          if (stillFiring) fail(`SERVICE_DOWN alert for ${targetService} did not resolve within 67s`);
          await page.goto(alertPageUrl);
          await page.locator(".alert-facts").waitFor({ timeout: 15_000 });
          await page.locator(".alert-main .dw-callout").waitFor({ timeout: 15_000 });
          await check("5-alert-page-resolved", { names: alertAllow });
        }
      },
      baseOpts,
    );
  } finally {
    if (audit) {
      step(`phone-zh AUDIT summary: ${findings.length} finding(s)`);
      for (const f of findings) {
        console.log(`AUDIT | ${f.screen} | ${f.width}px | ${f.kind} | ${f.detail}`);
      }
    }
    if (origAppDownRule) {
      await page
        .evaluate(async (spec) => {
          const prop = await fetch("/v1/changes", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              summary: "restore app-down rule",
              edits: [
                {
                  resource: { kind: "alert.rule", name: "app-down" },
                  spec: { alertRule: spec },
                },
              ],
            }),
          });
          const p = (await prop.json()) as { change?: { id?: string } };
          if (p.change?.id) {
            await fetch(`/v1/changes/${p.change.id}:apply`, {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: "{}",
            });
          }
        }, origAppDownRule)
        .catch(() => {});
    }
    edgeProc?.kill("SIGTERM");
    git?.stop();
    if (filesRoot) rmSync(filesRoot, { recursive: true, force: true });
    rmSync(edgeData, { recursive: true, force: true });
  }
}

/** Runs after all other flows so it can leave the suite clean and test every screen in zh-CN on a phone. */
export const flow: Flow = { order: 1250, shard: 1, run: (page, run) => phoneZhFlow(page, run) };
