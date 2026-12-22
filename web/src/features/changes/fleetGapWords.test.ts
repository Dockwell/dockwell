// SPDX-License-Identifier: AGPL-3.0-only

import { i18n } from "@lingui/core";
import { describe, expect, it } from "vitest";
import { activateLocale } from "../../app/i18n";
import { FLEET_GAP_REASONS, fleetGapWords } from "./fleetGapWords";

describe("a fleet gap's reason in words", () => {
  it("says each reason code in English, and none it doesn't know", async () => {
    await activateLocale("en");
    for (const reason of FLEET_GAP_REASONS) expect(fleetGapWords(reason, i18n), reason).toMatch(/^[A-Z]/);
    expect(fleetGapWords("from_the_future", i18n)).toBeUndefined();
    expect(fleetGapWords("", i18n)).toBeUndefined();
  });

  it("says each reason code in zh-CN, with no English left", async () => {
    await activateLocale("zh-CN");
    try {
      for (const reason of FLEET_GAP_REASONS) {
        const said = fleetGapWords(reason, i18n) ?? "";
        expect(said, reason).toMatch(/\p{Script=Han}/u);
        // What stays as written is a product or protocol name, never a sentence of English.
        expect(said.replace(/Dockwell|DNS|IPv[46]|DigitalOcean|Hetzner|IP/g, ""), reason).not.toMatch(
          /[a-z]{3,} [a-z]{3,}/,
        );
      }
    } finally {
      await activateLocale("en");
    }
  });
});
