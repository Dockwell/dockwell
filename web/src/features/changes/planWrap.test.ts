// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const css = readFileSync(join(import.meta.dirname, "ChangeSheet.css"), "utf8");
const rule = (selector: string) => css.match(new RegExp(`\\n${selector.replace(".", "\\.")} \\{([^}]*)\\}`))?.[1] ?? "";

// #975's review, M3: the Git plan's build note named a long server whole, and the sheet scrolled sideways to show it.
describe("a plan's notes and effects", () => {
  it("break a long name anywhere rather than run past the sheet", () => {
    expect(rule(".plan-effect-title")).toContain("overflow-wrap: anywhere;");
    expect(rule(".plan-note")).toContain("overflow-wrap: anywhere;");
  });
});
