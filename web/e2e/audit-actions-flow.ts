// SPDX-License-Identifier: AGPL-3.0-only

import { mkdirSync, mkdtempSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { BinaryReader } from "@bufbuild/protobuf/wire";
import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { atWidth } from "./sheets.ts";
import { bytes, number } from "./wire.ts";

const siteId = "prj_audit_actions";
const environment = "env_audit_actions";
const domain = "docs.example.com";
const serverName = "web-1";
const changeId = "chg_ingress_offline";
const concat = (...parts: Buffer[]) => Buffer.concat(parts);

function envelope(payload: Buffer, flags = 0): Buffer {
  const header = Buffer.alloc(5);
  header[0] = flags;
  header.writeUInt32BE(payload.length, 1);
  return concat(header, payload);
}

async function stub(page: Page, service: string, method: string, body: () => Buffer) {
  await page.route(new RegExp(`/dockwell\\.v1\\.${service}/${method}(?:\\?|$)`), (route) =>
    route.fulfill({ contentType: "application/proto", body: body() }),
  );
}

async function checkIngressLayout(page: Page) {
  const callout = page.locator(".plan-ingress-failure");
  const layout = await callout.evaluate((box) => {
    const body = box.querySelector(".dw-callout-body");
    const actions = box.querySelector(".dw-callout-actions");
    const server = box.querySelector(".dw-callout-title code");
    if (!body || !actions || !server) throw new Error("the ingress callout is missing its text or actions");
    const text = body.getBoundingClientRect();
    return {
      textWidth: text.width,
      calloutWidth: box.getBoundingClientRect().width,
      stacked: actions.getBoundingClientRect().top >= text.bottom,
      serverWrap: getComputedStyle(server).whiteSpace,
    };
  });
  if (!layout.stacked || layout.calloutWidth - layout.textWidth > 80 || layout.serverWrap !== "nowrap") {
    throw new Error(`the ingress callout squeezes its text: ${JSON.stringify(layout)}`);
  }
}

export const flow: Flow = {
  order: 67,
  shard: 1,
  async run(page, { origin, step }) {
    const shots = process.env["DOCKWELL_AUDIT_D_SHOTS"];
    const before = Boolean(shots && process.env["DOCKWELL_AUDIT_D_BEFORE"]);
    const at = await ownServerPath(page, origin);
    const serverId = at.split("/").at(-1) ?? "";
    const folder = mkdtempSync(join(tmpdir(), "dockwell-site-"));
    const root = join(folder, "www", "docs");
    const probe = await page.context().newPage();
    const saved = await page.evaluate(() => ({
      theme: localStorage.getItem("dockwell.theme"),
      locale: localStorage.getItem("dockwell.locale"),
    }));
    let sentWebsiteId = false;
    let hasBackup = false;
    let hasSchedule = false;
    const activityPath = `/changes/${changeId}`;
    const websitePath = `/websites/${siteId}`;
    const title = `Caddy didn't start on ${serverName}`;
    const missing = `The folder isn't on ${serverName} yet`;
    try {
      await stub(probe, "WebsiteService", "ListWebsites", () =>
        bytes(
          1,
          concat(
            bytes(1, siteId),
            bytes(2, "docs"),
            bytes(3, domain),
            bytes(4, bytes(2, bytes(1, root))),
            bytes(5, environment),
            bytes(9, serverId),
            bytes(10, serverName),
          ),
        ),
      );
      if (!before) {
        // This fixture supplies a website the fake engine can't serve. Verify
        // the panel asks for that saved site, then make the folder on the stand.
        // The control-plane Files test exercises the real saved-site lookup.
        await probe.route("**/dockwell.v1.FileService/MakeFile", async (route) => {
          const request = route.request().postDataBuffer();
          if (!request) throw new Error("MakeFile sent no request");
          const reader = new BinaryReader(request);
          let path = "";
          let site = "";
          while (reader.pos < reader.len) {
            const [field, wire] = reader.tag();
            if (field === 2 && wire === 2) path = reader.string();
            else if (field === 5 && wire === 2) site = reader.string();
            else reader.skip(wire);
          }
          if (path !== root) {
            if (site) throw new Error("MakeFile sent a website ID while creating an ancestor");
            await route.continue();
            return;
          }
          if (site !== siteId) throw new Error(`MakeFile sent website ${site}, wanted ${siteId}`);
          sentWebsiteId = true;
          await route.continue({ postData: concat(bytes(1, serverId), bytes(2, root), number(3, 2)) });
        });
      }
      await stub(probe, "BackupService", "ListBackups", () =>
        hasBackup
          ? bytes(
              1,
              concat(bytes(1, "bkp_docs"), number(7, 2), bytes(12, number(1, Math.floor(Date.now() / 1000) - 7_500))),
            )
          : Buffer.alloc(0),
      );
      await stub(probe, "BackupService", "ListBackupPolicies", () =>
        hasSchedule
          ? bytes(
              1,
              concat(
                bytes(1, "bkp_daily"),
                bytes(2, "daily"),
                bytes(3, environment),
                bytes(4, concat(number(2, 2), bytes(3, "03:00"), number(81, 1))),
              ),
            )
          : Buffer.alloc(0),
      );
      await stub(probe, "BackupService", "PreviewBackup", () => Buffer.alloc(0));
      await stub(probe, "AlertService", "ListAlerts", () =>
        concat(
          bytes(
            1,
            concat(
              bytes(1, "alt_audit"),
              number(5, 2),
              number(6, 1),
              bytes(7, "The website is down"),
              bytes(14, number(1, Math.floor(Date.now() / 1000) - 480)),
            ),
          ),
          number(3, 1),
        ),
      );
      await stub(probe, "AlertService", "ListAlertChannels", () => Buffer.alloc(0));
      await stub(probe, "ChangeService", "GetChange", () =>
        bytes(
          1,
          concat(
            bytes(1, changeId),
            bytes(2, "Publish docs.example.com"),
            number(3, 4),
            bytes(7, bytes(4, concat(bytes(1, serverId), bytes(2, serverName)))),
            bytes(
              14,
              before
                ? `${title}. See why with docker logs dockwell-ingress; another process on port 80 or 443 is the usual reason.`
                : "The route could not start.",
            ),
            bytes(15, concat(bytes(1, serverId), number(5, 4), bytes(11, "ingress_admin_timeout"))),
          ),
        ),
      );
      await probe.route("**/dockwell.v1.ChangeService/WatchChange", (route) => route.abort());
      await stub(probe, "LogService", "ReadLogs", () =>
        bytes(1, concat(bytes(1, "caddy"), bytes(3, bytes(4, "admin endpoint stopped responding")))),
      );
      await stub(probe, "ProcessService", "ListSockets", () =>
        bytes(
          2,
          concat(
            bytes(1, "tcp"),
            bytes(2, "0.0.0.0"),
            number(3, 443),
            bytes(6, "LISTEN"),
            number(7, 42),
            bytes(9, "nginx"),
          ),
        ),
      );
      const watch = concat(
        envelope(bytes(1, concat(bytes(1, serverId), bytes(2, serverName), number(4, 1)))),
        envelope(number(3, 1)),
        envelope(Buffer.from("{}"), 2),
      );
      await probe.route("**/dockwell.v1.ServerService/WatchServers", (route) =>
        route.fulfill({ contentType: "application/connect+proto", body: watch }),
      );

      if (shots) {
        // The real stand's sign-in and CLI actions carry machine data on the Activity page.
        await stub(probe, "EventService", "ListEvents", () => Buffer.alloc(0));
        await stub(probe, "EventService", "CountEvents", () => Buffer.alloc(0));
        await stub(probe, "ServerService", "GetServerDiskUse", () => Buffer.alloc(0));
        await probe.route("**/dockwell.v1.EventService/WatchEvents", (route) =>
          route.fulfill({
            contentType: "application/connect+proto",
            body: concat(envelope(number(3, 1)), envelope(Buffer.from("{}"), 2)),
          }),
        );
      }

      if (!before) {
        step("audit actions: create the configured website's missing folder on the server");
        await probe.goto(`${origin}${websitePath}/configuration`);
        await probe.getByText(missing).waitFor();
        await probe.goto(`${origin}${websitePath}/files`);
        await probe.getByText(missing, { exact: true }).waitFor();
        if (!shots) {
          await probe.getByRole("button", { name: "Make the folder" }).click();
          await probe.getByRole("heading", { name: "The folder is empty" }).waitFor();
          if (!sentWebsiteId || !statSync(root).isDirectory()) {
            throw new Error("the website's folder was not made on disk with a request for its saved website ID");
          }
        }

        step("audit actions: bring Caddy's log and listener check into the failed change");
        await probe.goto(`${origin}${activityPath}`);
        for (const width of [1440, 390]) {
          await atWidth(probe, { width, height: 900 });
          await probe.getByText(title, { exact: true }).waitFor();
          await checkIngressLayout(probe);
        }
        await probe.getByRole("button", { name: "Show Caddy's log" }).click();
        await probe.getByText("admin endpoint stopped responding").waitFor();
        await probe.getByRole("button", { name: "Check ports 80 and 443" }).click();
        await probe.getByText("nginx", { exact: true }).waitFor();

        step("audit actions: add a channel directly from an open alert");
        await probe.goto(`${origin}/alerts`);
        await probe.getByText("Nothing sent: no channel yet").waitFor();
        await probe.getByRole("button", { name: "Add a channel" }).click();
        await probe.getByRole("dialog", { name: "Add a channel" }).waitFor();

        step("audit actions: set an unknown public address from the phone's server overview");
        await atWidth(probe, { width: 390, height: 844 });
        await probe.goto(`${origin}${at}`);
        const status = probe.getByRole("region", { name: "Status" });
        const publicLabel = await status.getByText("Public IP", { exact: true }).boundingBox();
        const privateLabel = await status.getByText("Private IP", { exact: true }).boundingBox();
        if (!publicLabel || !privateLabel || Math.abs(publicLabel.y - privateLabel.y) > 2) {
          throw new Error("the phone's public and private address labels don't line up");
        }
        await status.getByRole("button", { name: "Set public address" }).click();
        await probe.getByRole("dialog", { name: "Set public address" }).waitFor();

        step("audit actions: open the website's backup and schedule sheets");
        await atWidth(probe, { width: 1440, height: 900 });
        await probe.goto(`${origin}${websitePath}`);
        const backups = probe.getByRole("region", { name: "Backups" });
        await backups.getByText("Not backed up yet").waitFor();
        await backups.getByRole("button", { name: "Back up now" }).click();
        const backUp = probe.getByRole("dialog", { name: `Back up ${domain}` });
        await backUp.getByRole("button", { name: "Cancel" }).click();
        await backups.getByRole("button", { name: "Add a schedule" }).click();
        await probe.getByRole("dialog", { name: "Back up on a schedule" }).waitFor();
        hasBackup = hasSchedule = true;
        await probe.reload();
        await backups.getByText("Newest 2 h ago · Daily at 03:00").waitFor();
      }
      if (!shots) return;
      if (before) await probe.goto(`${origin}/activity`);
      mkdirSync(shots, { recursive: true });
      for (const [lang, width, theme] of [
        ["en", 1440, "light"],
        ["en", 1440, "dark"],
        ["en", 390, "light"],
        ["en", 390, "dark"],
        ["zh", 1440, "light"],
      ] as const) {
        await atWidth(probe, { width, height: width === 390 ? 844 : 960 });
        await probe.evaluate(
          ({ lang, theme }) => {
            localStorage.setItem("dockwell.locale", lang === "zh" ? "zh-CN" : "en");
            localStorage.setItem("dockwell.theme", theme);
          },
          { lang, theme },
        );
        const shot = async (name: string) => {
          await probe.evaluate(() => document.fonts.ready.then(() => undefined));
          await probe.screenshot({
            path: join(shots, `${lang}-${name}-${width}-${theme}.png`),
            fullPage: !name.startsWith("activity-"),
          });
        };
        hasBackup = hasSchedule = false;
        const screens: readonly [string, string, string, string][] = before
          ? [
              [`${websitePath}/configuration`, "website-configuration", "Not on the server yet.", "服务器上还没有。"],
              [`${websitePath}/files`, "website-files", "The folder isn't on the server", "服务器上没有这个文件夹"],
              [activityPath, "activity-plan-sheet", "See why with docker logs", "See why with docker logs"],
              ["/alerts", "alerts", "Nothing sent", "未发送"],
              [at, "server-overview", "Not known", "未知"],
              [
                websitePath,
                "website-overview",
                "Back up this website's folder on demand",
                "按需或定时备份此网站的文件夹",
              ],
            ]
          : [
              [`${websitePath}/configuration`, "website-configuration", missing, "web-1 上还没有此文件夹"],
              [`${websitePath}/files`, "website-files", missing, "web-1 上还没有此文件夹"],
              [activityPath, "activity-plan-sheet", title, "web-1 上的 Caddy 未能启动"],
              ["/alerts", "alerts", "Nothing sent: no channel yet", "未发送：尚未添加渠道"],
              [at, "server-overview", "Not known", "未知"],
              [websitePath, "website-overview", "Not backed up yet", "尚未备份"],
            ];
        for (const [path, name, english, chinese] of screens) {
          await probe.goto(`${origin}${path}`);
          await probe
            .getByText(lang === "zh" ? chinese : english, { exact: !before && name !== "website-configuration" })
            .first()
            .waitFor();
          if (!before && name === "activity-plan-sheet") await checkIngressLayout(probe);
          await shot(name);
          if (!before && name === "activity-plan-sheet") {
            await probe.getByRole("button", { name: lang === "zh" ? "查看 Caddy 日志" : "Show Caddy's log" }).click();
            await probe.getByText("admin endpoint stopped responding").waitFor();
            await shot("activity-caddy-log");
            await probe
              .getByRole("button", { name: lang === "zh" ? "检查 80 和 443 端口" : "Check ports 80 and 443" })
              .click();
            await probe.getByText("nginx", { exact: true }).waitFor();
            await shot("activity-ingress-ports");
          }
        }
        if (before) continue;
        hasBackup = hasSchedule = true;
        await probe.reload();
        await probe.getByText(lang === "zh" ? /最近一次备份.*每天/ : "Newest 2 h ago · Daily at 03:00").waitFor();
        await shot("website-overview-scheduled");
      }
    } finally {
      await probe.close();
      await page.evaluate((saved) => {
        for (const [key, value] of Object.entries(saved)) {
          if (value === null) localStorage.removeItem(`dockwell.${key}`);
          else localStorage.setItem(`dockwell.${key}`, value);
        }
      }, saved);
      rmSync(folder, { recursive: true, force: true });
    }
  },
};
