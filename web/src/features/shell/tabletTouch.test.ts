// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const features = join(import.meta.dirname, "..");
const ui = join(features, "..", "..", "..", "packages", "ui", "src");

/** What each @media block of a stylesheet sets on a selector, by its query. */
function byQuery(css: string, selector: string): { query: string; set: string[] }[] {
  const out: { query: string; set: string[] }[] = [];
  for (const media of css.matchAll(/@media ([^{]+)\{/g)) {
    // The block runs to the brace that closes it.
    let depth = 1;
    let at = (media.index ?? 0) + media[0].length;
    const from = at;
    while (depth > 0 && at < css.length) {
      if (css[at] === "{") depth++;
      else if (css[at] === "}") depth--;
      at++;
    }
    const block = css.slice(from, at - 1);
    for (const rule of block.matchAll(/([^{}]+)\{([^}]*)\}/g)) {
      const selectors = (rule[1] ?? "").split(",").map((s) => s.trim());
      if (!selectors.includes(selector)) continue;
      out.push({
        query: (media[1] ?? "").trim(),
        set: [...(rule[2] ?? "").matchAll(/([\w-]+):/g)].map((m) => m[1] ?? ""),
      });
    }
  }
  return out;
}

/** The properties a coarse pointer at any width gets, and those only a phone does. */
function split(file: string, selector: string) {
  const rules = byQuery(readFileSync(file, "utf8"), selector);
  return {
    coarse: rules.filter((r) => r.query.includes("pointer: coarse")).flatMap((r) => r.set),
    phone: rules.filter((r) => !r.query.includes("pointer: coarse")).flatMap((r) => r.set),
  };
}

// #976's review (M4): a touch screen as wide as a tablet keeps the desktop's layout, so what #976
// added for a finger goes under 640 px, and a coarse pointer keeps only what main gave it before (#975).
describe("touch rules at a tablet's width", () => {
  it("keeps Change a line's height in words at a tablet's width, and a finger's square on a phone", () => {
    const { coarse, phone } = split(join(features, "catalog", "Catalog.css"), ".catalog-change");
    expect(coarse.sort()).toEqual(["min-height", "padding"]);
    expect(phone).toEqual(expect.arrayContaining(["display", "min-width"]));
  });

  it("keeps a secret's reveal button the field's height at a tablet's width", () => {
    const { coarse, phone } = split(join(features, "apps", "Apps.css"), ".app-reveal");
    expect(coarse).toEqual(["width"]);
    expect(phone).toEqual(["min-height"]);
  });

  it("keeps the folder list's density at a tablet's width", () => {
    const file = join(ui, "components", "FolderPicker", "FolderPicker.css");
    const css = readFileSync(file, "utf8");
    const rows = byQuery(css, ".dw-folder-row");
    expect(rows.find((r) => r.query.includes("pointer: coarse"))).toBeDefined();
    expect(css).toMatch(
      /@media \(pointer: coarse\), \(max-width: 639\.98px\) \{[^@]*\.dw-folder-row \{\s*min-height: var\(--control-md\);/,
    );
    expect(css).toMatch(/@media \(max-width: 639\.98px\) \{\s*\.dw-folder-row \{\s*min-height: var\(--touch-target\);/);
  });
});
