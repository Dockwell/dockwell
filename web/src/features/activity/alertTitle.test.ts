// SPDX-License-Identifier: AGPL-3.0-only

import { AlertRule_Condition } from "@dockwell/api";
import { i18n } from "@lingui/core";
import { beforeAll, describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { alertTitle } from "./describe";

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
});
