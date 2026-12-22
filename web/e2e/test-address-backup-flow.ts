// SPDX-License-Identifier: AGPL-3.0-only

import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { readFile } from "node:fs/promises";
import { join, resolve } from "node:path";
import { createInterface } from "node:readline";
import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { setLocale } from "./phone-zh.ts";
import { proposeFixture } from "./row-verbs-shots.ts";
import { atWidth, onTop } from "./sheets.ts";

const appName = "test-address-web";
const database = "backup-test-postgres";
const volume = "test-address-data";
const hostname = "test-address-web.203-0-113-10.sslip.io";

async function request<T>(page: Page, method: string, path: string, data?: Record<string, unknown>): Promise<T> {
  const response = await page.request.fetch(new URL(path, page.url()).toString(), {
    method,
    headers: { Origin: new URL(page.url()).origin },
    data,
  });
  if (!response.ok()) throw new Error(`${method} ${path}: ${response.status()} ${await response.text()}`);
  return (await response.json()) as T;
}

export const flow: Flow = {
  order: 9.9,
  shard: 2,
  run: async (page, { origin, step, data, bin }) => {
    const shots = process.env["DOCKWELL_TEST_ADDRESS_SHOTS"];
    const shoot = (name: string) => page.screenshot({ path: join(shots ?? "", `${name}.png`), animations: "disabled" });
    step("test address and backup download: seed an app and a database on the fake engine");
    await page.goto(`${origin}/apps`);
    const server = (await ownServerPath(page, origin)).split("/").at(-1);
    if (!server) throw new Error("the fake server wasn't found");
    await proposeFixture(page, "Test address fixture", [
      { resource: { kind: "volume", name: volume }, project: "default", spec: { volume: {} }, servers: [server] },
      {
        resource: { kind: "service", name: appName },
        project: "default",
        spec: { service: { app: { image: "nginx:1.27-alpine" } } },
        servers: [server],
      },
      {
        resource: { kind: "service", name: database },
        project: "default",
        spec: {
          service: {
            app: {
              image: "postgres:17",
              mounts: [{ volume, target: "/var/lib/postgresql/data" }],
            },
          },
        },
        servers: [server],
      },
    ]);
    const { services } = await request<{ services: { id: string; resource: { name: string; scope: string } }[] }>(
      page,
      "GET",
      "/v1/services",
    );
    const app = services.find((s) => s.resource.name === appName);
    const { resources } = await request<{ resources: { id: string; resource: { name: string } }[] }>(
      page,
      "GET",
      "/v1/resources?kind=volume",
    );
    const dataVolume = resources.find((v) => v.resource.name === volume);
    if (!app || !dataVolume) throw new Error("the test address fixture wasn't created");

    step("test address: set the public address in place, then review the HTTPS route");
    await page.goto(`${origin}/apps/${app.id}`);
    await page.getByRole("button", { name: "Add a domain" }).first().click();
    const add = page.getByRole("dialog", { name: `Add a domain to ${appName}` });
    await add.getByText("Public address unknown").waitFor();
    if (shots) {
      for (const width of [1440, 390]) {
        await atWidth(page, { width, height: width === 1440 ? 900 : 844 });
        await shoot(`after-en-domain-address-unknown-${width}`);
      }
      await atWidth(page, { width: 1440, height: 900 });
    }
    await add.getByRole("button", { name: "Set public address" }).click();
    const address = page.getByRole("dialog", { name: "Set public address" });
    await address.getByLabel("Public address", { exact: true }).fill("203.0.113.10");
    await address.getByRole("button", { name: "Set address" }).click();
    await add.getByRole("button", { name: "Add a free test address" }).click();
    await add.getByText(hostname, { exact: true }).waitFor();
    await add.getByRole("button", { name: "Don't watch" }).click();
    await add.getByRole("button", { name: /Review plan/ }).click();
    const plan = onTop(page.getByRole("dialog", { name: "Review plan" }));
    await plan.getByText(hostname, { exact: false }).first().waitFor();
    await plan.getByRole("button", { name: /^Apply plan/ }).waitFor();
    // The browser stand's Docker engine doesn't run Caddy. The control-plane
    // test applies the plan with an in-memory ingress and checks the HTTPS route.
    await plan.getByRole("button", { name: "Cancel", exact: true }).click();
    await add.getByRole("button", { name: "Cancel", exact: true }).click();

    step("backup download: confirm with a passkey and save the complete archive");
    const { backup } = await request<{ backup: { id: string } }>(page, "POST", "/v1/backups", {
      volumeId: dataVolume.id,
      stop: false,
    });
    const deadline = Date.now() + 60_000;
    for (;;) {
      const { backup: status } = await request<{ backup: { state: string; error?: string } }>(
        page,
        "GET",
        `/v1/backups/${backup.id}`,
      );
      if (status.state === "BACKUP_STATE_DONE") break;
      if (status.state === "BACKUP_STATE_FAILED" || Date.now() > deadline) {
        throw new Error(`the fixture backup didn't finish: ${status.error ?? status.state}`);
      }
      await new Promise((resolve) => setTimeout(resolve, 250));
    }
    const backupURL = `${origin}/backups/${backup.id}`;
    await page.goto(backupURL);
    await page.getByRole("button", { name: "Download", exact: true }).first().click({ timeout: 30_000 });
    const confirmation = page.getByRole("dialog", { name: "Download" });
    const saved = page.waitForEvent("download");
    await confirmation.getByRole("button", { name: "Confirm with passkey" }).click();
    const download = await saved;
    if (!new RegExp(`^${volume}_\\d{4}-\\d{2}-\\d{2}_pg-dump\\.sql\\.gz$`).test(download.suggestedFilename())) {
      throw new Error(`unexpected backup filename: ${download.suggestedFilename()}`);
    }
    const file = await download.path();
    const raw = await readFile(file);
    if (raw[0] !== 0x1f || raw[1] !== 0x8b) throw new Error("the backup wasn't a complete gzip archive");
    await download.delete();

    await page.goto(`${origin}/activity?kind=backups`);
    await page
      .getByRole("row", { name: /Downloaded a backup of test-address-data/ })
      .first()
      .waitFor();

    // Capture the two controls on a disposable stand in both widths and themes.
    if (shots) {
      for (const width of [1440, 390]) {
        await atWidth(page, { width, height: width === 1440 ? 900 : 844 });
        for (const theme of ["light", "dark"] as const) {
          await page.emulateMedia({ colorScheme: theme });
          await page.goto(backupURL);
          await page.getByRole("button", { name: "Download", exact: true }).first().waitFor();
          await shoot(`after-en-backup-detail-${width}-${theme}`);
          await page.getByRole("button", { name: "Download", exact: true }).first().click();
          await confirmation.getByText("Download an unencrypted copy").waitFor();
          await shoot(`after-en-backup-download-${width}-${theme}`);
          await page.goto(`${origin}/backups`);
          await page
            .getByRole("button", { name: `Actions for this backup of ${volume}` })
            .first()
            .click();
          await page.getByRole("menuitem", { name: "Download" }).waitFor();
          await shoot(`after-en-backups-${width}-${theme}`);
          await page.goto(`${origin}/apps/${app.id}`);
          await page.getByRole("button", { name: "Add a domain" }).first().click();
          await add.getByRole("button", { name: "Add a free test address" }).waitFor();
          await shoot(`after-en-domain-add-${width}-${theme}`);
          await add.getByRole("button", { name: "Add a free test address" }).click();
          await add.getByText(hostname, { exact: true }).waitFor();
          await shoot(`after-en-domain-address-chosen-${width}-${theme}`);
        }
      }
      await atWidth(page, { width: 1440, height: 900 });
      await page.emulateMedia({ colorScheme: "light" });
      await setLocale(page, "zh-CN");
      await page.goto(backupURL);
      await page.getByRole("button", { name: "下载", exact: true }).first().waitFor();
      await shoot("after-zh-backup-detail-1440-light");
      await page.goto(`${origin}/backups`);
      const row = page.getByRole("row").filter({ hasText: volume }).first();
      await row.locator('button[aria-haspopup="menu"]').click();
      await page.getByRole("menuitem", { name: "下载" }).waitFor();
      await shoot("after-zh-backups-1440-light");
      await page.goto(`${origin}/apps/${app.id}`);
      await page.getByRole("button", { name: "添加域名", exact: true }).first().click();
      await page.getByRole("button", { name: "添加免费测试地址", exact: true }).waitFor();
      await shoot("after-zh-domain-add-1440-light");
      await setLocale(page, null);

      const key = join(data, "download-fixture-key");
      execFileSync("ssh-keygen", ["-q", "-t", "ed25519", "-N", "", "-f", key]);
      const storage = spawn(resolve(bin, "../sftpserve"), ["127.0.0.1:0", `${key}.pub`], {
        stdio: ["ignore", "pipe", "inherit"],
      });
      const stopped = once(storage, "close");
      const lines = createInterface({ input: storage.stdout });
      try {
        const [line] = await Promise.race([
          once(lines, "line"),
          stopped.then(() => {
            throw new Error("The backup storage fixture didn't start");
          }),
        ]);
        const [address, fingerprint] = String(line).split(" ");
        const port = Number(address?.split(":").at(-1));
        if (!port || !fingerprint) throw new Error("The backup storage fixture didn't report its address");
        const destination = "download-fixture";
        await proposeFixture(page, "Set up download storage", [
          {
            resource: { kind: "backup.destination", name: destination },
            spec: {
              backupDestination: {
                passphrase: "fixture backup recovery passphrase",
                sftp: {
                  host: "127.0.0.1",
                  port,
                  user: "backups",
                  path: "/backups",
                  hostKeyFingerprint: fingerprint,
                  hostKeyAlgorithm: "ssh-ed25519",
                  privateKey: await readFile(key, "utf8"),
                },
              },
            },
          },
        ]);
        const { backup: sealed } = await request<{ backup: { id: string } }>(page, "POST", "/v1/backups", {
          volumeId: dataVolume.id,
          destination,
        });
        const until = Date.now() + 60_000;
        for (;;) {
          const { backup: status } = await request<{ backup: { copy: string; error?: string } }>(
            page,
            "GET",
            `/v1/backups/${sealed.id}`,
          );
          if (status.copy === "BACKUP_COPY_STORED") break;
          if (status.copy === "BACKUP_COPY_FAILED" || Date.now() > until) {
            throw new Error(`the sealed fixture didn't finish: ${JSON.stringify(status)}`);
          }
          await new Promise((resolve) => setTimeout(resolve, 250));
        }
        for (const width of [1440, 390]) {
          await atWidth(page, { width, height: width === 1440 ? 900 : 844 });
          await page.goto(`${origin}/backups/${sealed.id}`);
          await page.getByRole("button", { name: "Download sealed copy", exact: true }).click();
          const sheet = page.getByRole("dialog", { name: "Download sealed copy" });
          await sheet.getByText(/dockwell open-backup .*--output/).waitFor();
          await shoot(`after-en-backup-download-sealed-${width}`);
        }
        const sealedDownload = page.waitForEvent("download");
        await page
          .getByRole("dialog", { name: "Download sealed copy" })
          .getByRole("button", { name: "Confirm with passkey" })
          .click();
        const attachment = await sealedDownload;
        if (
          !attachment.suggestedFilename().endsWith(".sql.gz.sealed") ||
          !(await readFile(await attachment.path())).subarray(0, 17).toString().startsWith("dockwell-backup-")
        ) {
          throw new Error("the off-site attachment wasn't the sealed backup");
        }
        await attachment.delete();
        await request(page, "DELETE", `/v1/backups/${sealed.id}`);
        await proposeFixture(page, "Remove download storage", [
          { resource: { kind: "backup.destination", name: destination }, delete: true },
        ]);
      } finally {
        lines.close();
        storage.kill("SIGTERM");
        await stopped;
        await atWidth(page, { width: 1440, height: 900 });
      }
    }

    await request(page, "POST", `/v1/servers/${server}:setPublicAddress`, {});
    await request(page, "DELETE", `/v1/backups/${backup.id}`);
    await proposeFixture(page, "Remove the download fixture", [
      { resource: { kind: "volume", name: volume, scope: app.resource.scope }, delete: true },
      { resource: { kind: "service", name: appName, scope: app.resource.scope }, delete: true },
      { resource: { kind: "service", name: database, scope: app.resource.scope }, delete: true },
    ]);
  },
};
