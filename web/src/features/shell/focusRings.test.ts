// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { join } from "node:path";
import { describe, expect, it } from "vitest";

const features = join(import.meta.dirname, "..");
const ui = join(features, "..", "..", "..", "packages", "ui", "src");
const read = (...path: string[]) => readFileSync(join(...path), "utf8");
/** What follows the first phone-width block's start, where the phone rules are. */
const phone = (css: string) => css.slice(css.indexOf("@media (max-width: 639.98px)"));

// #975: rings the phone-zh check found cut off by a box that scrolls.
describe("focus rings at a scroller's edge", () => {
  it("scrolls what takes focus into view with room for its ring", () => {
    expect(read(ui, "styles", "base.css")).toMatch(
      /:where\(a\[href\], button, input, select, textarea, summary, \[tabindex\]\) \{\s*scroll-margin-inline: var\(--space-2\);/,
    );
  });

  it("starts the logs chip row a ring's width early, without moving its chips", () => {
    const chips = read(features, "logs", "LogsPage.css").match(/\.logs-chips \{([^}]*)\}/)?.[1] ?? "";
    expect(chips).toContain("padding-left: var(--space-1);");
    expect(chips).toContain("margin-left: calc(-1 * var(--space-1));");
  });

  it("draws the rings of Files' table buttons inside them on a phone, and its sort buttons inside the table", () => {
    const files = phone(read(features, "files", "FilesPage.css"));
    expect(files).toMatch(/\.files-table-wrap \.dw-btn:focus-visible \{\s*box-shadow: var\(--focus-ring-inset\);/);
    expect(files).toMatch(/\.files-sort-btn \{[^}]*margin-block: 0;/);
  });

  it("draws the rings of a narrow log's tools inside them", () => {
    const log = read(ui, "components", "LogStream", "LogStream.css");
    const narrow = log.slice(log.indexOf("@container (max-width: 559.98px)"));
    expect(narrow).toMatch(/\.dw-log-tools \.dw-btn:focus-visible \{\s*box-shadow: var\(--focus-ring-inset\);/);
  });
});
