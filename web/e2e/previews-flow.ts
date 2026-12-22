// SPDX-License-Identifier: AGPL-3.0-only

// Pull request previews from GitHub (ADR 0139, slices 2 to 4):
// exercises configuring preview rules from the panel rules editor, marking a
// shared value, linking a GitHub account on Profile, author-authorized same-repo
// auto-deploy, approving same-repo PR with shared-values and a database
// seed (both off by default), fork hiding shared-values & requiring passkey step-up, single PR
// comment edited in place on ghtest, check runs without a deploy token, and
// automatic teardown on merge/close at 1440x900 and 390x844 (light & dark).

import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, rmSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { join } from "node:path";

import type { Page } from "playwright-core";

import { flow as connectCloudflare } from "./dns-providers-flow.ts";
import { dockerAct } from "./docker-probe.ts";
import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";

function fail(message: string): never {
  throw new Error(message);
}

/**
 * Stand-in Caddy admin Unix socket so routes (and preview routes) can apply
 * cleanly when running against scripts/fakedocker, which doesn't run a real
 * Caddy binary inside the dockwell-ingress container.
 */
export async function startFakeCaddyAdmin(dataDir: string): Promise<() => Promise<void>> {
  const runDir = join(dataDir, "ingress", "run");
  mkdirSync(runDir, { recursive: true });
  const sockPath = join(runDir, "admin.sock");
  if (existsSync(sockPath)) {
    // Another real Caddy is already listening; leave it untouched.
    return async () => {};
  }
  let servers: Record<string, { listen?: string[]; routes?: unknown[] }> = {
    dockwell: { listen: [":443"], routes: [] },
  };
  let etagSeq = 1;
  const srv: Server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (c: Buffer) => chunks.push(c));
    req.on("end", () => {
      const body = Buffer.concat(chunks).toString("utf8");
      const url = req.url ?? "/";
      const method = req.method ?? "GET";
      res.setHeader("Content-Type", "application/json");
      res.setHeader("Etag", `"fake-${etagSeq}"`);
      if (method === "GET") {
        if (url === "/config/apps/http/servers") {
          res.end(JSON.stringify(servers));
          return;
        }
        if (url === "/config/apps/http/servers/dockwell/routes") {
          res.end(JSON.stringify(servers["dockwell"]?.routes ?? []));
          return;
        }
        if (url.startsWith("/reverse_proxy/upstreams")) {
          res.end("[]");
          return;
        }
        if (url.endsWith("/policies") || url.endsWith("/load_pem") || url.endsWith("/routes")) {
          res.end("[]");
          return;
        }
        res.end("{}");
        return;
      }
      if ((method === "PATCH" || method === "POST" || method === "PUT") && url === "/config/apps/http/servers") {
        try {
          const parsed = JSON.parse(body) as Record<string, { listen?: string[]; routes?: unknown[] }>;
          if (parsed && typeof parsed === "object") {
            servers = parsed;
            etagSeq++;
          }
        } catch {
          // ignore malformed body in stand-in
        }
      }
      res.end("{}");
    });
  });
  await new Promise<void>((resolve, reject) => {
    srv.once("error", reject);
    srv.listen(sockPath, () => resolve());
  });
  return async () => {
    await new Promise<void>((resolve) => srv.close(() => resolve()));
    rmSync(sockPath, { force: true });
  };
}

async function pollUntil<T>(label: string, fn: () => Promise<T | undefined>, timeoutMs = 45_000): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const got = await fn();
    if (got !== undefined) return got;
    await new Promise((r) => setTimeout(r, 300));
  }
  fail(`timed out waiting for ${label}`);
}

export const flow: Flow = {
  order: 99.9,
  shard: 3,
  run: async (page, run) => {
    const { origin, step, shoot, bin, data, env } = run;
    const gh = process.env["DOCKWELL_TEST_GITHUB"];
    if (!gh) {
      step("previews: stand-in GitHub server unavailable, skipping");
      return;
    }

    const shotDir = process.env["DOCKWELL_PREVIEWS_SHOTS"];
    if (shotDir) mkdirSync(shotDir, { recursive: true });
    const saveShot = async (p: Page, name: string) => {
      // U1: wait for any sheet slide/fade animations to settle before capturing so
      // sheets are never caught translucent mid-animation.
      const settle = async () => {
        await p.evaluate(async () => {
          const anims = document.getAnimations();
          await Promise.all(anims.map((a) => a.finished.catch(() => {})));
        });
        await p.waitForTimeout(120);
      };
      await settle();
      await shoot(p, name);
      if (shotDir) {
        const wasDark = await p.evaluate(() => window.matchMedia("(prefers-color-scheme: dark)").matches);
        for (const scheme of ["light", "dark"] as const) {
          await p.emulateMedia({ colorScheme: scheme });
          await settle();
          await p.screenshot({ path: join(shotDir, `${name}-${scheme}.png`), fullPage: false });
        }
        await p.emulateMedia({ colorScheme: wasDark ? "dark" : "light" });
      }
    };

    const config = join(data, "previews-cli");
    const cli = (args: string[]) =>
      execFileSync(bin, [...args, "--data-dir", data], {
        encoding: "utf8",
        timeout: 45_000,
        env: {
          ...process.env,
          ...env,
          USER: "mira",
          DOCKWELL_URL: "",
          DOCKWELL_TOKEN: "",
          XDG_CONFIG_HOME: config,
        },
      });
    cli(["login", "--local"]);

    const read = async <T>(path: string): Promise<T> =>
      (await (await page.request.get(`${origin}${path}`)).json()) as T;

    // 1. Ensure Cloudflare DNS provider is connected and reaches every project.
    const providers =
      (await read<{ providers?: { name?: string; everyProject?: boolean }[] }>("/v1/dnsProviders")).providers ?? [];
    if (providers.length === 0) {
      await connectCloudflare.run(page, run);
    } else if (!providers.some((p) => p.everyProject)) {
      cli([
        "dns-providers",
        "update",
        "cloudflare",
        "--provider",
        "cloudflare",
        "--zones",
        "example.com",
        "--zones",
        "example.org",
        "--every-project=true",
        "--yes",
      ]);
    }

    // 2. Ensure GitHub App on acme with acme/web is connected and has pull_requests + checks write permission.
    await atWidth(page, { width: 1440, height: 900 });
    const restorePerms = await fetch(`${gh}/_permissions`, {
      method: "POST",
      body: JSON.stringify({ contents: "read", metadata: "read", checks: "write", pull_requests: "write" }),
    });
    if (!restorePerms.ok) fail(`couldn't restore ghtest permissions: ${restorePerms.status}`);

    await page.goto(`${origin}/settings/integrations`);
    const gitRegion = page.getByRole("region", { name: "Git" });
    const ghCard = gitRegion.getByRole("article", { name: "GitHub" });
    await ghCard.waitFor({ timeout: 20_000 });
    if ((await ghCard.getByText("Not connected").count()) > 0) {
      const seeded = await fetch(`${gh}/_repos`, {
        method: "POST",
        body: JSON.stringify({
          git: "http://127.0.0.1:1",
          repositories: [{ full_name: "acme/web", path: "web.git", private: true, default_branch: "main" }],
        }),
      });
      if (!seeded.ok) fail(`couldn't seed acme/web on ghtest: ${seeded.status}`);
      await ghCard.getByRole("button", { name: "Connect" }).click();
      const ghConnect = page.getByRole("dialog", { name: "Connect GitHub" });
      await ghConnect.getByRole("radio", { name: "An organization" }).click();
      await ghConnect.getByLabel("Organization").fill("acme");
      await ghConnect.getByRole("button", { name: "Create on GitHub" }).click();
      await ghCard.getByText("Connected", { exact: true }).waitFor({ timeout: 60_000 });
    } else {
      // Refresh installations so permissions reflect pull_requests: write if an earlier flow changed them.
      await ghCard.getByRole("button", { name: "Manage" }).click();
      const manage = page.getByRole("dialog", { name: /^GitHub App / });
      const refreshBtn = manage.getByRole("button", { name: "Refresh" });
      if ((await refreshBtn.count()) > 0) {
        await refreshBtn.click();
        await page.waitForTimeout(500);
      }
      await manage.getByRole("button", { name: "Done" }).click();
    }

    // 3. Create project, staging environment, preview-web app, and enable preview rules.
    const fleet = JSON.parse(cli(["servers", "list", "--json"])) as {
      servers: { id: string; controlServer: boolean }[];
    };
    const server = fleet.servers.find((s) => s.controlServer)?.id;
    if (!server) fail("previews flow needs the control server ID");

    const project = "previews-demo";
    cli(["projects", "create", project, "--yes"]);
    cli(["environments", "create", "staging", "--project", project, "--yes"]);
    cli([
      "services",
      "create",
      "preview-web",
      "--project",
      project,
      "--environment",
      "staging",
      "--on",
      server,
      "--app-image",
      "example/preview:exit-on-restart",
      "--app-restart",
      "no",
      "--yes",
    ]);
    const apps = JSON.parse(cli(["services", "list", "--json"])) as {
      services: { id: string; resource: { name: string; scope: string } }[];
    };
    const appRec = apps.services.find((s) => s.resource.name === "preview-web");
    const app = appRec?.id;
    const stagingEnvId = appRec?.resource.scope;
    if (!app || !stagingEnvId) fail("preview-web isn't listed");

    const stopCaddy = await startFakeCaddyAdmin(data);
    const setPublicAddr = async (address: string) => {
      await page.evaluate(
        async ({ id, addr }) => {
          const res = await fetch("/dockwell.v1.ServerService/SetServerPublicAddress", {
            method: "POST",
            headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
            body: JSON.stringify({ id, address: addr }),
          });
          if (!res.ok) throw new Error(`SetServerPublicAddress: ${res.status} ${await res.text()}`);
        },
        { id: server, addr: address },
      );
    };
    const shaA = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2";
    const shaB = "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3";
    const shaFork = "f0f1f2f3f4f5f6f7f8f9f0f1f2f3f4f5f6f7f8f9";

    try {
      // Give the control server a public IPv4 so managed Cloudflare DNS accepts preview route records.
      await setPublicAddr("203.0.113.10");
      // Add a route to preview-web in staging so previews receive concrete *.preview.example.com URLs.
      const routePlan = await page.evaluate(
        async ({ envId, srv }) => {
          const res = await fetch("/dockwell.v1.ChangeService/ProposeChange", {
            method: "POST",
            headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
            body: JSON.stringify({
              summary: "Route preview-web on staging",
              edits: [
                {
                  resource: { kind: "volume", scope: envId, name: "preview-data" },
                  servers: [srv],
                  spec: { volume: {} },
                },
                {
                  resource: { kind: "service", scope: envId, name: "preview-db" },
                  servers: [srv],
                  spec: {
                    service: {
                      app: {
                        image: "postgres:17",
                        mounts: [{ volume: "preview-data", target: "/var/lib/postgresql/data" }],
                      },
                    },
                  },
                },
                {
                  resource: { kind: "route", scope: envId, name: "web" },
                  servers: [srv],
                  spec: {
                    route: {
                      domain: "staging-previews.example.com",
                      service: "preview-web",
                      port: 80,
                      tls: "off",
                    },
                  },
                },
              ],
            }),
          });
          return (await res.json()) as { change?: { id?: string; plan?: { fingerprint?: string } } };
        },
        { envId: stagingEnvId, srv: server },
      );
      const routeChangeId = routePlan.change?.id;
      if (!routeChangeId) fail("couldn't plan staging route for preview-web");
      await page.goto(`${origin}/changes/${routeChangeId}`);
      const routeDialog = page.locator(".plan-sheet");
      await routeDialog.getByRole("button", { name: /Apply plan/ }).waitFor({ timeout: 20_000 });
      await routeDialog.getByRole("button", { name: /Apply plan/ }).click();
      await routeDialog.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
      await routeDialog.getByRole("button", { name: "Done" }).click();

      const volumes = await read<{ resources: { id: string; resource: { name: string } }[] }>(
        "/v1/resources?kind=volume",
      );
      const volume = volumes.resources.find((v) => v.resource.name === "preview-data");
      if (!volume) fail("missing preview data volume");
      const { backup } = JSON.parse(cli(["backups", "create", "--volume-id", volume.id, "--yes", "--json"])) as {
        backup: { id: string };
      };
      await pollUntil("completed preview source backup", async () => {
        const { backup: status } = await read<{ backup: { state: string; error?: string } }>(
          `/v1/backups/${backup.id}`,
        );
        if (status.state.includes("FAILED")) fail(status.error ?? "preview backup failed");
        return status.state.includes("DONE") ? true : undefined;
      });
      // Set up preview rules directly from the panel rules editor, capturing
      // desktop screenshots (1440 light & dark) before applying the plan.
      const previewsUrl = `${origin}/apps/${app}/previews`;
      step("previews: configure preview rules from the panel rules editor");
      await page.goto(previewsUrl);
      await page.getByRole("button", { name: "Set up preview rules" }).click();
      const rulesEditor = page.getByRole("dialog", { name: "Preview rules" });
      await rulesEditor.waitFor({ timeout: 10_000 });
      await rulesEditor.getByLabel("Preview server").selectOption(server);
      await rulesEditor.getByLabel("Preview domain").fill("preview.example.com");
      await rulesEditor.getByLabel("DNS provider").selectOption("cloudflare");
      await pollUntil("acme/web option in rules editor", async () => {
        const opts = await rulesEditor.getByLabel("GitHub repository").locator("option").allTextContents();
        return opts.includes("acme/web") ? true : undefined;
      });
      await rulesEditor.getByLabel("GitHub repository").selectOption("acme/web");
      await rulesEditor.getByLabel("Database seed").selectOption("latest");
      if ((await rulesEditor.getByLabel("Backup size limit").inputValue()) !== "2") fail("expected a 2 GiB seed limit");
      await rulesEditor.getByLabel("Backup size limit").selectOption("4");
      if (
        (await rulesEditor.getByLabel("Sleep after").inputValue()) !== "30m" ||
        (await rulesEditor.getByLabel("Memory per server").inputValue()) !== "4"
      )
        fail("unexpected sleep defaults");
      await rulesEditor.getByLabel("Sleep after").selectOption("10m");
      await rulesEditor.getByLabel("Memory per server").selectOption("2");
      await saveShot(page, "previews-rules-editor-1440");
      await rulesEditor.getByRole("button", { name: "Review plan" }).click();
      const rulesDialog = page.locator(".plan-sheet");
      await rulesDialog.getByRole("button", { name: /Apply plan/ }).waitFor({ timeout: 20_000 });
      await rulesDialog.getByRole("button", { name: /Apply plan/ }).click();
      await rulesDialog.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
      await rulesDialog.getByRole("button", { name: "Done" }).click();

      // Add a secret on staging and mark it Shared with previews.
      const secretPlan = await page.evaluate(
        async ({ envId }) => {
          const res = await fetch("/dockwell.v1.ChangeService/ProposeChange", {
            method: "POST",
            headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1" },
            body: JSON.stringify({
              summary: "Add PREVIEW_API_KEY secret on staging",
              edits: [
                {
                  resource: { kind: "secret", scope: envId, name: "PREVIEW_API_KEY" },
                  spec: { secret: { value: "preview-shared-secret" } },
                },
              ],
            }),
          });
          return (await res.json()) as { change?: { id?: string } };
        },
        { envId: stagingEnvId },
      );
      if (!secretPlan.change?.id) fail("couldn't plan staging secret PREVIEW_API_KEY");
      await page.goto(`${origin}/changes/${secretPlan.change.id}`);
      const secDialog = page.locator(".plan-sheet");
      await secDialog.getByRole("button", { name: /Apply plan/ }).waitFor({ timeout: 20_000 });
      await secDialog.getByRole("button", { name: /Apply plan/ }).click();
      await secDialog.getByRole("button", { name: "Done" }).waitFor({ timeout: 30_000 });
      await secDialog.getByRole("button", { name: "Done" }).click();

      cli([
        "previews",
        "share",
        "staging",
        "--project",
        project,
        "--kind",
        "PREVIEW_SHARED_VALUE_KIND_SECRET",
        "--name",
        "PREVIEW_API_KEY",
        "--shared=true",
        "--yes",
      ]);

      const seedPR = async (body: Record<string, unknown>) => {
        const res = await fetch(`${gh}/_pr`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ deliver: true, ...body }),
        });
        if (!res.ok) fail(`POST /_pr failed (${res.status}): ${await res.text()}`);
      };

      step("previews: open PR #42 on GitHub and verify it waits for approval on the Previews tab");
      await seedPR({
        repo: "acme/web",
        number: 42,
        state: "open",
        title: "Add express checkout",
        author: "octocat",
        branch: "feat/checkout",
        head_sha: shaA,
        base_repo_id: 100,
        head_repo_id: 100,
        files: ["src/checkout.ts", "Dockerfile"],
        action: "opened",
      });

      await page.goto(previewsUrl);
      await pollUntil("PR #42 waiting card", async () => {
        if ((await page.getByText("Add express checkout").count()) > 0) return true;
        await page.reload();
        return undefined;
      });
      await page.getByText("Waiting for approval").first().waitFor({ timeout: 15_000 });
      await page.getByText("acme/web").first().waitFor({ timeout: 10_000 });
      await saveShot(page, "previews-waiting-1440");

      step("previews: open approval sheet, check commit/files/capabilities, and approve PR #42");
      const pr42Card = page.locator("article").filter({ hasText: "Add express checkout" });
      await pr42Card.getByRole("button", { name: "Approve" }).click();
      const sheet = page.getByRole("dialog", { name: "Approve pull request #42" });
      await sheet.waitFor({ timeout: 10_000 });
      await sheet.getByText(shaA).waitFor();
      await sheet.getByText("src/checkout.ts").waitFor();
      await sheet.getByRole("switch", { name: "Deploy" }).waitFor();
      const sharedSwitch = sheet.getByRole("switch", { name: "Shared values" });
      await sharedSwitch.waitFor();
      if ((await sharedSwitch.getAttribute("aria-checked")) === "true") {
        fail("Shared values must be off by default on the approval sheet");
      }
      const seedSwitch = sheet.getByRole("switch", { name: "Database seed" });
      if ((await seedSwitch.getAttribute("aria-checked")) !== "false") fail("Database seed must be off by default");
      await saveShot(page, "previews-approve-sheet-1440");

      await sharedSwitch.click();
      await seedSwitch.click();
      await atWidth(page, { width: 390, height: 844 });
      await seedSwitch.scrollIntoViewIfNeeded();
      await saveShot(page, "previews-seed-approval-390");
      await atWidth(page, { width: 1440, height: 900 });
      await sheet.getByRole("button", { name: "Approve" }).click();
      await sheet.waitFor({ state: "hidden", timeout: 20_000 });

      await pollUntil("PR #42 becomes Active", async () => {
        if ((await pr42Card.getByText("Active", { exact: true }).count()) > 0) return true;
        await page.reload();
        return undefined;
      });
      // Active preview card MUST show its live preview URL link and Open action (U1).
      const urlLink = pr42Card.locator("a.preview-card-url");
      await urlLink.waitFor({ timeout: 10_000 });
      const href = await urlLink.getAttribute("href");
      if (!href?.startsWith("https://") || !href.includes(".preview.example.com")) {
        fail(`active preview card URL link missing or wrong: ${href}`);
      }
      await pr42Card.getByRole("link", { name: "Open" }).waitFor({ timeout: 10_000 });
      await pr42Card.getByText("Deploy, Seed, Shared values").waitFor({ timeout: 10_000 });
      if ((await pr42Card.getByText("Assigned when deployed").count()) > 0) {
        fail("active preview card still says 'Assigned when deployed'");
      }
      await pr42Card.getByText(/staging backup ·/).waitFor({ timeout: 10000 });
      await saveShot(page, "previews-active-1440");
      await atWidth(page, { width: 390, height: 844 });
      await pr42Card.getByText(/staging backup ·/).scrollIntoViewIfNeeded();
      await saveShot(page, "previews-seeded-390");
      await atWidth(page, { width: 1440, height: 900 });

      const actions = pr42Card.getByRole("button", { name: "More actions for pull request 42" });
      step("previews: show the crash exit code and keep redeploy bound to PR #42");
      // The new run exits 1 on its own after Docker restarts the container.
      const previewWeb = (await run.docker()).find(
        (c) => c.service === "preview-web" && c.project !== stagingEnvId.toLowerCase() && c.running,
      );
      if (!previewWeb) fail("preview-web is not running in the preview");
      await dockerAct(run.socket, previewWeb.id, "restart");
      await actions.press("Enter");
      await page.getByRole("menuitem", { name: "Sleep", exact: true }).press("Enter");
      await pr42Card.getByText("Crashed", { exact: true }).waitFor({ timeout: 20_000 });
      await pr42Card.getByText("Exit code 1").waitFor();
      await saveShot(page, "previews-crashed");
      await pr42Card.getByRole("button", { name: "Redeploy" }).press("Enter");
      await sheet.getByText(shaA).waitFor();
      await page.keyboard.press("Escape");
      await sheet.waitFor({ state: "hidden" });
      await actions.press("Enter");
      await page.getByRole("menuitem", { name: "Wake", exact: true }).press("Enter");
      await pr42Card.getByText(/Awake, sleeps at/).waitFor({ timeout: 30_000 });

      step("previews: put PR #42 to sleep, then wake it from the phone menu");
      await actions.press("Enter");
      await page.getByRole("menuitem", { name: "Sleep", exact: true }).press("Enter");
      await pr42Card.getByText("Asleep, wakes on request").waitFor({ timeout: 20_000 });
      await saveShot(page, "previews-asleep-1440");
      await atWidth(page, { width: 390, height: 844 });
      await saveShot(page, "previews-asleep-390");
      await actions.click();
      await page.getByRole("menuitem", { name: "Wake", exact: true }).click();
      await pr42Card.getByText(/Awake, sleeps at/).waitFor({ timeout: 30_000 });
      await saveShot(page, "previews-awake-390");
      await atWidth(page, { width: 1440, height: 900 });
      await saveShot(page, "previews-awake-1440");

      // Verify GitHub received a preview check run with external_id preview:... without a deploy token.
      await pollUntil("preview check run on ghtest", async () => {
        const res = await fetch(`${gh}/_check-runs`);
        if (!res.ok) return undefined;
        const list = ((await res.json()) ?? []) as { head_sha: string; external_id: string }[];
        const match = list.find((r) => r.head_sha === shaA && r.external_id.startsWith("preview:"));
        return match ?? undefined;
      });

      // Verify exactly ONE PR comment was posted for PR #42 and edited in place with Active status.
      await pollUntil("single PR #42 comment on ghtest", async () => {
        const res = await fetch(`${gh}/_comments`);
        if (!res.ok) return undefined;
        const list = ((await res.json()) ?? []) as { number: number; body: string }[];
        const for42 = list.filter((c) => c.number === 42);
        if (for42.length > 1) fail(`expected 1 comment for PR #42, found ${for42.length}`);
        return for42.length === 1 &&
          for42[0]?.body.includes("Active") &&
          for42[0].body.includes("Sleeps after 10 minutes")
          ? for42[0]
          : undefined;
      });

      step("previews: link GitHub account on Profile and verify same-repo author push deploys automatically");
      await fetch(`${gh}/_user`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id: 4242, login: "mira-gh" }),
      });
      await page.goto(`${origin}/profile`);
      const linkBtn = page.getByRole("button", { name: "Link GitHub account" });
      await linkBtn.waitFor({ timeout: 15_000 });
      await linkBtn.scrollIntoViewIfNeeded();
      await saveShot(page, "profile-github-unlinked-1440");
      await linkBtn.click();
      const linkedHandle = page.getByText("@mira-gh");
      await linkedHandle.waitFor({ timeout: 20_000 });
      await linkedHandle.scrollIntoViewIfNeeded();
      await saveShot(page, "profile-github-linked-1440");

      const shaAuthor = "c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4";
      await seedPR({
        repo: "acme/web",
        number: 105,
        state: "open",
        title: "Author auto-deploy PR",
        author: "mira-gh",
        author_id: 4242,
        sender_login: "mira-gh",
        sender_id: 4242,
        branch: "feat/linked-author",
        head_sha: shaAuthor,
        base_repo_id: 100,
        head_repo_id: 100,
        files: ["src/index.ts"],
        action: "opened",
      });
      await page.goto(previewsUrl);
      const pr105Card = page.locator("article").filter({ hasText: "Author auto-deploy PR" });
      await pollUntil("PR #105 auto-deploys to Active for linked author", async () => {
        if ((await pr105Card.getByText("Active", { exact: true }).count()) > 0) return true;
        await page.reload();
        return undefined;
      });

      await pr105Card.getByText(/Empty · Seed access/).waitFor({ timeout: 10000 });
      await saveShot(page, "previews-empty-1440");
      await atWidth(page, { width: 390, height: 844 });
      await pr105Card.getByText(/Empty · Seed access/).scrollIntoViewIfNeeded();
      await saveShot(page, "previews-empty-390");
      await atWidth(page, { width: 1440, height: 900 });
      step("previews: synchronize PR #42 to new commit and verify it waits for approval again");
      await seedPR({
        repo: "acme/web",
        number: 42,
        state: "open",
        title: "Add express checkout",
        author: "octocat",
        branch: "feat/checkout",
        head_sha: shaB,
        base_repo_id: 100,
        head_repo_id: 100,
        files: ["src/checkout.ts", "src/cart.ts"],
        action: "synchronize",
      });
      await pollUntil("PR #42 shows new commit waiting", async () => {
        if ((await pr42Card.getByText(/New commit b2c3d4e waiting/).count()) > 0) return true;
        await page.reload();
        return undefined;
      });

      step("previews: fork PR #99 hides shared values / seed and approves with passkey step-up");
      await seedPR({
        repo: "acme/web",
        number: 99,
        state: "open",
        title: "Fix docs typo from fork",
        author: "outsider",
        branch: "contrib/docs",
        head_sha: shaFork,
        base_repo_id: 100,
        head_repo_id: 9999,
        files: ["README.md"],
        action: "opened",
      });
      await pollUntil("fork PR #99 card", async () => {
        if ((await page.getByText("Fix docs typo from fork").count()) > 0) return true;
        await page.reload();
        return undefined;
      });
      const pr99Card = page.locator("article").filter({ hasText: "Fix docs typo from fork" });
      await pr99Card.getByText("Fork", { exact: true }).waitFor();

      await pr99Card.getByRole("button", { name: "Approve" }).click();
      const forkSheet = page.getByRole("dialog", { name: "Approve pull request #99" });
      await forkSheet.waitFor({ timeout: 10_000 });
      if ((await forkSheet.getByText("Shared values").count()) > 0) {
        fail("fork approval sheet must hide Shared values");
      }
      if ((await forkSheet.getByText("Database seed").count()) > 0) {
        fail("fork approval sheet must hide Database seed");
      }
      await forkSheet.getByText("Every fork commit needs a passkey before it deploys.").waitFor();
      await forkSheet.getByRole("button", { name: "Approve with passkey" }).click();
      await forkSheet.waitFor({ state: "hidden", timeout: 20_000 });

      await pollUntil("fork PR #99 becomes Active", async () => {
        if ((await pr99Card.getByText("Active", { exact: true }).count()) > 0) return true;
        await page.reload();
        return undefined;
      });

      step("previews: merge PR #42 and verify automatic teardown to Recently closed");
      await seedPR({
        repo: "acme/web",
        number: 42,
        state: "closed",
        merged: true,
        title: "Add express checkout",
        author: "octocat",
        branch: "feat/checkout",
        head_sha: shaB,
        base_repo_id: 100,
        head_repo_id: 100,
        action: "closed",
      });
      await pollUntil("PR #42 moves to Recently closed", async () => {
        const closedSection = page.locator("section").filter({ hasText: "Recently closed" });
        if ((await closedSection.getByText("Add express checkout").count()) > 0) return true;
        await page.reload();
        return undefined;
      });

      step("previews: capture phone screenshots (390x844, light and dark)");
      await atWidth(page, { width: 390, height: 844 });
      await page.goto(previewsUrl);
      await page.getByText("Fix docs typo from fork").waitFor({ timeout: 15_000 });
      await saveShot(page, "previews-active-390");

      // Push a second commit on PR #99 so we can capture the approval sheet on phone too.
      await seedPR({
        repo: "acme/web",
        number: 99,
        state: "open",
        title: "Fix docs typo from fork",
        author: "outsider",
        branch: "contrib/docs",
        head_sha: "e0e1e2e3e4e5e6e7e8e9e0e1e2e3e4e5e6e7e8e9",
        base_repo_id: 100,
        head_repo_id: 9999,
        files: ["README.md"],
        action: "synchronize",
      });
      await pollUntil("PR #99 Approve button on phone", async () => {
        if ((await pr99Card.getByRole("button", { name: "Approve" }).count()) > 0) return true;
        await page.reload();
        return undefined;
      });
      await pr99Card.getByRole("button", { name: "Approve" }).click();
      const phoneSheet = page.getByRole("dialog", { name: "Approve pull request #99" });
      await phoneSheet.waitFor({ timeout: 10_000 });
      await saveShot(page, "previews-approve-sheet-390");
      await phoneSheet.getByRole("button", { name: "Cancel" }).click();

      // Capture rules editor and profile GitHub link at 390px (light & dark).
      await page.getByRole("button", { name: "Edit" }).click();
      const phoneRules = page.getByRole("dialog", { name: "Preview rules" });
      await phoneRules.waitFor({ timeout: 10_000 });
      await phoneRules.getByLabel("Backup size limit").scrollIntoViewIfNeeded();
      await saveShot(page, "previews-rules-editor-390");
      await phoneRules.getByRole("button", { name: "Cancel" }).click();

      await page.goto(`${origin}/profile`);
      const phoneHandle = page.getByText("@mira-gh");
      await phoneHandle.waitFor({ timeout: 15_000 });
      await phoneHandle.scrollIntoViewIfNeeded();
      await saveShot(page, "profile-github-linked-390");
    } finally {
      await atWidth(page, { width: 1440, height: 900 }).catch(() => {});
      // Close open test PRs cleanly so teardown cleans up preview resources before stopping stand-in Caddy.
      for (const num of [99, 105]) {
        await fetch(`${gh}/_pr`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            deliver: true,
            repo: "acme/web",
            number: num,
            state: "closed",
            title: num === 99 ? "Fix docs typo from fork" : "Author auto-deploy PR",
            author: num === 99 ? "outsider" : "mira-gh",
            branch: num === 99 ? "contrib/docs" : "feat/linked-author",
            head_sha:
              num === 99 ? "e0e1e2e3e4e5e6e7e8e9e0e1e2e3e4e5e6e7e8e9" : "c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4",
            base_repo_id: 100,
            head_repo_id: num === 99 ? 9999 : 100,
            action: "closed",
          }),
        }).catch(() => {});
      }
      await page.waitForTimeout(1500).catch(() => {});
      await setPublicAddr("").catch(() => {});
      await stopCaddy().catch(() => {});
    }
  },
};
