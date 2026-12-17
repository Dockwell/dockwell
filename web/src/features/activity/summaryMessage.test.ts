// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { URL as FileURL } from "node:url";
import { create } from "@bufbuild/protobuf";
import {
  ChangeSchema,
  type ChangeSummary,
  EventKind,
  EventSchema,
  ChangeSummaryKind as Kind,
  TokenScope,
} from "@dockwell/api";
import { i18n } from "@lingui/core";
import { expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { renderHookWithApi } from "../../test/render";
import { shownSummary, useDescribe } from "./describe";

const cases: [Kind, Record<string, string>, string][] = [
  [
    Kind.UPGRADE_DOCKER,
    { servers: "alpha and bravo", version: "27.5.1" },
    "将 alpha and bravo 上的 Docker 升级到 27.5.1",
  ],
  [Kind.DRAIN, { project: "shop", name: "Loki" }, "将 shop 的日志发送到 Loki"],
  [Kind.ROTATE_SSH_KEY, { operation: "Replace", account: "deploy", servers: "alpha" }, "替换 alpha 上 deploy 的密钥"],
  [Kind.UPGRADE_DOCKER, { servers: "alpha", version: "the selected releases" }, "将 alpha 上的 Docker 升级到所选版本"],
  [Kind.BUILD_APP, { repository: "git.example.com/web", name: "order-api" }, "将 git.example.com/web 构建为 order-api"],
  [Kind.RUN_IMAGE, { image: "nginx:1.27", name: "web" }, "以 web 运行 nginx:1.27"],
  [Kind.RUN_FOLDER, { name: "web", path: "/srv/web" }, "从 /srv/web 运行 web"],
  [
    Kind.INSTALL_APP,
    { app: "Uptime Kuma", version: "2.5.9", project: "status" },
    "安装 Uptime Kuma 2.5.9，命名为 status",
  ],
  [Kind.ROUTE_DOMAIN, { domain: "shop.example.com", service: "web" }, "将 shop.example.com 发送到 web"],
  [
    Kind.ROUTE_FOLLOWED_DOMAIN,
    { domain: "shop.example.com", service: "web", app: "storefront" },
    "将 shop.example.com 发送到 web，并让 storefront 指向它",
  ],
  [
    Kind.REDIRECT_DOMAIN,
    { domain: "shop.example.com", target: "https://new.example.com" },
    "将 shop.example.com 重定向到 https://new.example.com",
  ],
  [Kind.ADD_DNS_PROVIDER, { name: "cloudflare" }, "添加 DNS 服务商 cloudflare"],
  [Kind.RUN_COMPOSE, { name: "shop" }, "通过 Compose 文件运行 shop"],
  [Kind.RUN_COMPOSE_FILE, {}, "运行 Compose 文件"],
  [Kind.DEPLOY_APP, { artifact: "24ddc3", name: "web" }, "将 24ddc3 部署到 web"],
  [Kind.RUN_SCHEDULED_TASK, { name: "backup" }, "按计划运行 backup"],
  [Kind.SETUP_DEFAULTS, {}, "设置默认项目和环境"],
  [Kind.CHANGE_AUTOMATIC_UPDATES, { name: "web-1" }, "更改 web-1 的自动更新时间安排"],
  [Kind.REVERT_TO_REVISION, { name: "web", revision: "17" }, "将 web 恢复到修订 17"],
  [Kind.KEEP_OUTSIDE_CHANGES, { name: "web" }, "保留在 Dockwell 之外对 web 所做的更改"],
  [Kind.MOVE_APP, { name: "web", destination: "web-2" }, "将 web 迁移到 web-2"],
  [Kind.ADD_CATALOG_COMPANION, { app: "Adminer", project: "shop" }, "为 shop 添加 Adminer"],
  [Kind.SETUP_ALERT_RULES, {}, "设置默认告警规则"],
  [Kind.RESOURCE_ACTION, { verb: "create", kind: "project", name: "shop" }, "添加项目 shop"],
  [Kind.UPDATE_COMPOSE, { name: "shop" }, "从 Compose 文件更新 shop"],
  [Kind.REMOVE_CATALOG_COMPANION, { app: "Adminer", project: "shop" }, "从 shop 移除 Adminer"],
  [Kind.UPGRADE_CATALOG_VERSION, { project: "shop", from: "1.0", version: "2.0" }, "将 shop 从 1.0 升级到 2.0"],
  [
    Kind.UPGRADE_CATALOG_RELEASE,
    { project: "shop", release: "3", app: "Memos", version: "0.31" },
    "将 shop 升级到 Memos 的第 3 次发布，版本仍为 0.31",
  ],
];

it.each(cases)("words summary kind %s without needing resource lists", async (kind, parts, text) => {
  await activateLocale("zh-CN");
  try {
    const change = create(ChangeSchema, { summary: "Original words", summaryMessage: { kind, parts } });
    expect(shownSummary(change, i18n)).toBe(text);
  } finally {
    await activateLocale("en");
  }
});

it("keeps the original summary when the kind or its parts aren't understood", async () => {
  await activateLocale("zh-CN");
  try {
    for (const kind of [999 as Kind, Kind.BUILD_APP]) {
      const change = create(ChangeSchema, { summary: "Run a Compose file", summaryMessage: { kind, parts: {} } });
      expect(shownSummary(change, i18n)).toBe("Run a Compose file");
    }
  } finally {
    await activateLocale("en");
  }
});

const englishCases = JSON.parse(
  readFileSync(new FileURL("../../../../internal/changesummary/testdata/english.json", import.meta.url), "utf8"),
) as { message: ChangeSummary; english: string }[];

it.each(englishCases)("matches the stored English: $english", async ({ message, english }) => {
  await activateLocale("en");
  const change = create(ChangeSchema, { summary: "fallback", summaryMessage: message });
  expect(shownSummary(change, i18n)).toBe(english);
});

it("localizes the nested change in an undo and a rollback", async () => {
  const inner = { kind: Kind.INSTALL_APP, parts: { app: "Uptime Kuma", version: "2.5.9", project: "status" } };
  await activateLocale("zh-CN");
  try {
    for (const [kind, prefix] of [
      [Kind.UNDO, "撤销："],
      [Kind.ROLL_BACK, "回滚"],
    ] as const) {
      const change = create(ChangeSchema, { summary: "fallback", summaryMessage: { kind, inner } });
      expect(shownSummary(change, i18n)).toMatch(new RegExp(`^${prefix}.*安装 Uptime Kuma 2.5.9，命名为 status$`));
    }
  } finally {
    await activateLocale("en");
  }
});

it("names a local access token once on creation and revocation", async () => {
  await activateLocale("zh-CN");
  try {
    const { result } = renderHookWithApi(useDescribe, {});
    const event = create(EventSchema, {
      kind: EventKind.ACCESS,
      action: "token.create",
      subject: {
        name: "Local access on web-1, read-write",
        localAccess: { host: "web-1", scope: TokenScope.READ_WRITE },
      },
    });
    expect(result.current(event, new Map()).title).toBe("创建了 API 令牌 web-1 上的本地访问（读写）");
    event.action = "token.revoke";
    expect(result.current(event, new Map()).title).toBe("撤销了 API 令牌 web-1 上的本地访问（读写）");
  } finally {
    await activateLocale("en");
  }
});
