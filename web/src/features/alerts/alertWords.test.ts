// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { AlertRuleInfoSchema, AlertSchema, AlertRule_Condition as Condition } from "@dockwell/api";
import { i18n } from "@lingui/core";
import { expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { alertTitle } from "../activity/describe";
import { firedRuleName, ruleTitle } from "./alertWords";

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
