// SPDX-License-Identifier: AGPL-3.0-only

// Pull request previews from GitHub (ADR 0139, slice 2):
// exercises configuring preview rules, receiving signed pull_request webhooks
// through ghtest, waiting for approval, inspecting commit/files/capabilities in
// the approval sheet (same-repo shows disabled Shared values / Database seed;
// fork hides them and requires a passkey assertion), deploying exact commits,
// verifying GitHub check runs without a deploy token, synchronize waiting for a
// new head commit, and automatic teardown to Recently closed on merge/close at
// desktop (1440x900) and phone (390x844) sizes.

import { execFileSync } from "node:child_process";
import { mkdirSync } from "node:fs";
import { join } from "node:path";

import type { Page } from "playwright-core";

import { flow as connectCloudflare } from "./dns-providers-flow.ts";
import type { Flow } from "./flows.ts";
import { atWidth } from "./sheets.ts";

function fail(message: string): never {
  throw new Error(message);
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
      await shoot(p, name);
      if (shotDir) await p.screenshot({ path: join(shotDir, `${name}.png`), fullPage: false });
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
      "nginx:1.27",
      "--yes",
    ]);
    cli([
      "previews",
      "rules",
      "staging",
      "--project",
      project,
      "--enabled",
      "--server",
      server,
      "--zone",
      "preview.example.com",
      "--dns-provider",
      "cloudflare",
      "--repository",
      "acme/web",
      "--selection",
      "PREVIEW_SELECTION_ALL",
      "--max-previews",
      "5",
      "--ttl-days",
      "7",
      "--yes",
    ]);

    const apps = JSON.parse(cli(["services", "list", "--json"])) as {
      services: { id: string; resource: { name: string } }[];
    };
    const app = apps.services.find((s) => s.resource.name === "preview-web")?.id;
    if (!app) fail("preview-web isn't listed");

    const previewsUrl = `${origin}/apps/${app}/previews`;
    const seedPR = async (body: Record<string, unknown>) => {
      const res = await fetch(`${gh}/_pr`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ deliver: true, ...body }),
      });
      if (!res.ok) fail(`POST /_pr failed (${res.status}): ${await res.text()}`);
    };

    const shaA = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2";
    const shaB = "b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3";
    const shaFork = "f0f1f2f3f4f5f6f7f8f9f0f1f2f3f4f5f6f7f8f9";

    try {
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
      await saveShot(page, "previews-waiting");

      step("previews: open approval sheet, check commit/files/capabilities, and approve PR #42");
      const pr42Card = page.locator("article").filter({ hasText: "Add express checkout" });
      await pr42Card.getByRole("button", { name: "Approve" }).click();
      const sheet = page.getByRole("dialog", { name: "Approve pull request #42" });
      await sheet.waitFor({ timeout: 10_000 });
      await sheet.getByText(shaA).waitFor();
      await sheet.getByText("src/checkout.ts").waitFor();
      await sheet.getByText("Shared values").waitFor();
      await sheet.getByText("Database seed").waitFor();
      await saveShot(page, "previews-approve-sheet");

      await sheet.getByRole("button", { name: "Approve" }).click();
      await sheet.waitFor({ state: "hidden", timeout: 20_000 });

      await pollUntil("PR #42 becomes Active", async () => {
        if ((await pr42Card.getByText("Active", { exact: true }).count()) > 0) return true;
        await page.reload();
        return undefined;
      });
      await saveShot(page, "previews-active");

      // Verify GitHub received a preview check run with external_id preview:... without a deploy token.
      await pollUntil("preview check run on ghtest", async () => {
        const res = await fetch(`${gh}/_check-runs`);
        if (!res.ok) return undefined;
        const list = ((await res.json()) ?? []) as { head_sha: string; external_id: string }[];
        const match = list.find((r) => r.head_sha === shaA && r.external_id.startsWith("preview:"));
        return match ?? undefined;
      });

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

      step("previews: capture phone screenshots (390x844)");
      await atWidth(page, { width: 390, height: 844 });
      await page.goto(previewsUrl);
      await page.getByText("Fix docs typo from fork").waitFor({ timeout: 15_000 });
      await saveShot(page, "previews-phone");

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
      await saveShot(page, "previews-approve-sheet-phone");
      await phoneSheet.getByRole("button", { name: "Cancel" }).click();
    } finally {
      await atWidth(page, { width: 1440, height: 900 }).catch(() => {});
      // Close fork PR #99 cleanly so teardown cleans up preview resources before deleting project.
      await fetch(`${gh}/_pr`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          deliver: true,
          repo: "acme/web",
          number: 99,
          state: "closed",
          title: "Fix docs typo from fork",
          author: "outsider",
          branch: "contrib/docs",
          head_sha: "e0e1e2e3e4e5e6e7e8e9e0e1e2e3e4e5e6e7e8e9",
          base_repo_id: 100,
          head_repo_id: 9999,
          action: "closed",
        }),
      }).catch(() => {});
    }
  },
};
