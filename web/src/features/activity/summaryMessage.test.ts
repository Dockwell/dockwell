// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { ChangeSchema, ChangeSummaryKind as Kind } from "@dockwell/api";
import { i18n } from "@lingui/core";
import { expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { shownSummary } from "./describe";

const cases: [Kind, Record<string, string>, string][] = [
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
    "将 shop.example.com 路由到 web，并让 storefront 指向该地址",
  ],
  [
    Kind.REDIRECT_DOMAIN,
    { domain: "shop.example.com", target: "https://new.example.com" },
    "将 shop.example.com 重定向到 https://new.example.com",
  ],
  [Kind.ADD_DNS_PROVIDER, { name: "cloudflare" }, "添加 DNS 服务商 cloudflare"],
  [Kind.RUN_COMPOSE, { name: "shop" }, "从 Compose 文件运行 shop"],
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
    "将 shop 升级到 Memos 的第 3 版，版本仍为 0.31",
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
