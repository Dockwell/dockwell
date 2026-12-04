// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const css = readFileSync(join(import.meta.dirname, "base.css"), "utf8");

/** The declarations of the first rule, inside a block, whose selector list starts with this selector. */
function rule(block: string, selector: string): Map<string, string> {
  const at = block.search(new RegExp(`(^|[\\s}])${selector.replace(/[.*+?^${}()|[\]\\:]/g, "\\$&")}[\\s,{]`));
  if (at < 0) throw new Error(`no rule for ${selector}`);
  const open = block.indexOf("{", at);
  const body = block.slice(open + 1, block.indexOf("}", open));
  return new Map(
    [...body.matchAll(/([\w-]+):\s*([^;]+);/g)].map((m) => [m[1] ?? "", (m[2] ?? "").replace(/\s+/g, " ").trim()]),
  );
}

describe("the checkbox on a phone", () => {
  const phone = css.slice(css.indexOf("@media (max-width: 639.98px)", css.indexOf(".dw-checkbox {")));

  // #975: the box's 1.5 px border, which Chromium draws as 1 px, took 2 px off the square inset in it.
  it("draws its square at 16 px, inset from a box with no border of its own", () => {
    const box = rule(phone, ".dw-checkbox");
    expect(box.get("width")).toBe("var(--touch-target)");
    expect(box.get("border-width")).toBe("0");
    const square = rule(phone, ".dw-checkbox::after");
    expect(square.get("inset")).toBe("calc((var(--touch-target) - 16px) / 2)");
    expect(css).toMatch(/\*,\s*\*::before,\s*\*::after\s*\{[^}]*box-sizing: border-box/);
  });
});
