// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { durationFromMs } from "@bufbuild/protobuf/wkt";
import { AlertRuleInfoSchema, AlertSchema, ChangeSummaryKind, AlertRule_Condition as Condition } from "@dockwell/api";
import { i18n } from "@lingui/core";
import { expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { renderHookWithApi } from "../../test/render";
import { alertTitle } from "../activity/describe";
import { firedRuleName, ruleTitle, useCheckReason } from "./alertWords";

it("words the alert and its built-in rule from their conditions, including after deletion", async () => {
  await activateLocale("zh-CN");
  try {
    const alert = create(AlertSchema, {
      title: "shop.example.com is down",
      condition: Condition.CHECK_DOWN,
      where: "shop.example.com",
      ruleName: "check-down",
      builtInRule: Condition.CHECK_DOWN,
    });
    expect(alertTitle(alert, i18n)).toBe("shop.example.com 无法访问");
    expect(firedRuleName(alert, i18n)).toBe("地址无法访问");
    alert.builtInRule = Condition.UNSPECIFIED;
    expect(firedRuleName(alert, i18n)).toBe("");
    const failed = create(AlertSchema, {
      condition: Condition.CHANGE_FAILED,
      subjectName: "Install Uptime Kuma 2.5.9 as status",
      subjectSummaryMessage: {
        kind: ChangeSummaryKind.INSTALL_APP,
        parts: { app: "Uptime Kuma", version: "2.5.9", project: "status" },
      },
    });
    expect(alertTitle(failed, i18n)).toBe("变更失败：安装 Uptime Kuma 2.5.9，命名为 status");
    const certificate = create(AlertRuleInfoSchema, {
      title: "Certificate expires within 14 days",
      titleKind: Condition.CERTIFICATE_EXPIRING,
      spec: { threshold: 14 },
    });
    expect(ruleTitle(certificate, i18n)).toBe("证书将在 14 天内到期");
    const custom = create(AlertSchema, {
      condition: Condition.CHECK_DOWN,
      ruleName: "shop-public",
    });
    expect(firedRuleName(custom, i18n)).toBe("shop-public");
  } finally {
    await activateLocale("en");
  }
});

it("words a timeout without leaving a space within the Chinese phrase", async () => {
  await activateLocale("zh-CN");
  try {
    const { result } = renderHookWithApi(useCheckReason, {});
    expect(result.current(durationFromMs(5000))).toBe("5 秒内未收到响应");
  } finally {
    await activateLocale("en");
  }
});
