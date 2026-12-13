// SPDX-License-Identifier: AGPL-3.0-only

import { AlertRule_Condition } from "@dockwell/api";
import { i18n } from "@lingui/core";
import { beforeAll, describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { alertTitle, fleetAlertDetail } from "./describe";

describe("a backup's alert title (#1206 audit's re-check, N1)", () => {
  beforeAll(() => activateLocale("en"));

  // The control plane names an alert's subject by what the backup is of, so the
  // Alerts page, its cards and Activity read as the mail does.
  it("says what the backup is of, as the control plane names it", () => {
    const base = { subjectName: "shop-data · data", serverName: "web-1", where: "", value: 0, title: "" };
    expect(alertTitle({ ...base, condition: AlertRule_Condition.BACKUP_FAILED, variant: "failed" }, i18n)).toBe(
      "The backup of shop-data · data failed",
    );
    expect(
      alertTitle({ ...base, condition: AlertRule_Condition.BACKUP_FAILED, variant: "copy", where: "S3" }, i18n),
    ).toBe("The backup of shop-data · data didn't reach S3");
    expect(alertTitle({ ...base, condition: AlertRule_Condition.BACKUP_LATE, variant: "" }, i18n)).toBe(
      "The backup of shop-data · data is late",
    );
  });

  it("localizes a failed applier and a generic failure without exposing raw text", async () => {
    const alert = {
      subjectName: "orders",
      serverId: "srv_1",
      serverName: "db-1",
      where: "db-2",
      variant: "relay_applier_failed",
      detail:
        "The standby's SQL applier stopped with error Duplicate entry. Fix the SQL error and resume the promotion.",
    };
    await activateLocale("zh-CN");
    try {
      expect(fleetAlertDetail(alert, i18n)).toContain("无法应用中继日志");
      const generic = fleetAlertDetail({ ...alert, variant: "failover_failed" }, i18n);
      expect(generic).toContain("尚未确认");
      expect(generic).not.toContain("Duplicate entry");
    } finally {
      await activateLocale("en");
    }
  });

  it("translates every database failover alert detail in English and zh-CN", async () => {
    const variants = [
      "failover_completed",
      "failover_completed_cache",
      "failover_completed_sync",
      "failover_sync_stalled",
      "failover_held_back",
      "failover_failed",
      "failover_primary_stop_pending",
      "failover_relay_draining",
      "relay_applier_failed",
      "relay_applier_stalled",
      "failover_restore_mismatch",
      "failover_agent_downgraded",
      "failover_reboot_failed",
      "failover_relayed_through_control",
    ];
    const base = {
      subjectName: "orders",
      serverId: "srv_1",
      serverName: "db-1",
      where: "db-2",
      value: 3,
      lossBoundSeconds: 42n,
    };

    await activateLocale("en");
    const enTitles = variants.map((variant) =>
      alertTitle({ ...base, condition: AlertRule_Condition.DATABASE_FAILOVER, variant, title: "" }, i18n),
    );
    const enDetails = variants.map((variant) => fleetAlertDetail({ ...base, variant }, i18n));
    expect(enDetails[0]).toContain("Up to 42 s of recent writes");
    expect(enDetails[1]).toBe(enDetails[0]);
    expect(enDetails[2]).toContain("zero committed writes");
    expect(enDetails[3]).toBe("db-1 has been away for 30 s, so writes on orders wait.");
    expect(enTitles[3]).toContain("waiting on synchronous standby db-1");
    for (const detail of enDetails) {
      expect(detail.length).toBeGreaterThan(20);
    }

    await activateLocale("zh-CN");
    const zhTitles = variants.map((variant) =>
      alertTitle({ ...base, condition: AlertRule_Condition.DATABASE_FAILOVER, variant, title: "" }, i18n),
    );
    const zhDetails = variants.map((variant) => fleetAlertDetail({ ...base, variant }, i18n));
    expect(zhDetails[0]).toContain("最近最多 42 秒的写入可能已丢失。自动故障转移已关闭");
    expect(zhDetails[1]).toBe(zhDetails[0]);
    expect(
      fleetAlertDetail({ ...base, variant: "failover_held_back", failoverRetryReason: "failover_retry_standby" }, i18n),
    ).toContain("正在等待 db-2 停止向 db-1 授予写入权限。");
    expect(zhDetails[2]).toContain("同步复制");
    expect(zhDetails[3]).toContain("30 秒");
    expect(zhDetails[3]).toContain("orders");
    for (let i = 0; i < variants.length; i++) {
      const zh = zhDetails[i] ?? "";
      expect(zh).not.toBe(enDetails[i]);
      expect(zh.length).toBeGreaterThan(10);
      expect(zhTitles[i]).not.toBe(enTitles[i]);
    }

    await activateLocale("en");
  });

  it("localizes DNS move stalled variants including cant_read and return in English and zh-CN (N5, N8)", async () => {
    const base = {
      subjectName: "app.example.com",
      serverId: "",
      serverName: "",
      where: "Hetzner",
      value: 0,
      title: "",
    };
    const variants = ["dns_move_delegation", "dns_move_cant_read", "dns_move_propagation", "dns_move_return"];

    await activateLocale("en");
    const enTitles = variants.map((variant) =>
      alertTitle({ ...base, condition: AlertRule_Condition.DNS_MOVE_STALLED, variant }, i18n),
    );
    const enDetails = variants.map((variant) => fleetAlertDetail({ ...base, variant }, i18n));
    expect(enTitles[1]).toBe("This server can't read public DNS for app.example.com's move to Hetzner");
    expect(enDetails[1]).toContain("couldn't be confirmed from this server");
    expect(enDetails[1]).not.toContain("Copy nameservers");
    expect(enDetails[0]).not.toContain("can't be read");
    expect(enTitles[3]).toBe("Public DNS still serves Hetzner's nameservers as app.example.com returns");
    expect(enDetails[3]).toContain("after the registrar switched back");

    await activateLocale("zh-CN");
    try {
      const zhTitles = variants.map((variant) =>
        alertTitle({ ...base, condition: AlertRule_Condition.DNS_MOVE_STALLED, variant }, i18n),
      );
      const zhDetails = variants.map((variant) => fleetAlertDetail({ ...base, variant }, i18n));
      for (let i = 0; i < variants.length; i++) {
        expect(zhTitles[i]).not.toBe(enTitles[i]);
        expect(zhDetails[i]).not.toBe(enDetails[i]);
        expect(zhDetails[i]?.length ?? 0).toBeGreaterThan(10);
      }
    } finally {
      await activateLocale("en");
    }
  });
});
