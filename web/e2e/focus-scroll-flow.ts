// SPDX-License-Identifier: AGPL-3.0-only

// Tab through a bar that sticks moves nothing (#975's review, M1): neither the page
// under the phone's 56 px header, nor a table under its sticky header on a wide
// screen, here Files' sort buttons. A control a key moves focus to scrolls into view
// only when a box that scrolls cuts it off, and only sideways does it get room for
// its ring, which a sticky bar can never give it.

import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";

import type { Page } from "playwright-core";

import type { Flow } from "./flows.ts";
import { ownServerPath } from "./own-server.ts";
import { atWidth } from "./sheets.ts";

function fail(message: string): never {
  throw new Error(message);
}

/** Where the page and the box a control scrolls in are scrolled to. */
async function scrolledAt(page: Page, inside: string): Promise<{ page: number; box: number }> {
  return page.evaluate(
    (selector) => ({ page: scrollY, box: document.querySelector(selector)?.scrollTop ?? 0 }),
    inside,
  );
}

/**
 * Puts focus, without scrolling, on what comes just before a bar (the skip link, which
 * is fixed, for the phone's header) or on the bar's first control, then Tabs through
 * the bar and back, each step moving nothing.
 */
async function tabThrough(page: Page, bar: string, inside: string, what: string, from?: string): Promise<void> {
  const steps = await page.evaluate(
    ({ selector, before }) => {
      const controls = [
        ...(before ? [...document.querySelectorAll<HTMLElement>(before)] : []),
        ...document.querySelectorAll<HTMLElement>(`${selector} :is(a[href], button, select)`),
      ].filter((el) => el.getClientRects().length > 0 && !el.hasAttribute("disabled"));
      controls[0]?.focus({ preventScroll: true });
      return controls.length;
    },
    { selector: bar, before: from },
  );
  if (steps < 2) fail(`${what}: ${bar} holds ${steps} control(s), and the check needs two to Tab between`);
  const at = await scrolledAt(page, inside);
  const within = from ? `${bar}, ${from}` : bar;
  for (const key of [...Array.from({ length: steps - 1 }, () => "Tab"), "Shift+Tab"]) {
    await page.keyboard.press(key);
    const inBar = await page.evaluate((selector) => Boolean(document.activeElement?.closest(selector)), within);
    if (!inBar) break;
    const now = await scrolledAt(page, inside);
    if (now.page !== at.page || now.box !== at.box) {
      fail(
        `${what}: ${key} to a control in ${bar} moved the page ${now.page - at.page} px and its table ${now.box - at.box} px; it should move nothing`,
      );
    }
  }
}

export const flow: Flow = {
  order: 1245,
  async run(page, { origin, step }) {
    const folder = mkdtempSync(join("/tmp", "dockwell-focus-scroll-"));
    try {
      for (let i = 0; i < 120; i++) writeFileSync(join(folder, `note-${String(i).padStart(3, "0")}.txt`), "a note\n");
      const server = (await ownServerPath(page, origin)).split("/")[2] ?? fail("no own server");
      const files = `${origin}/servers/${server}/files?${new URLSearchParams({ path: folder })}`;

      step("focus-scroll: Tab through the phone's sticky header, scrolled down, moves the page 0 px");
      await atWidth(page, { width: 390, height: 844 });
      await page.goto(files);
      await page.getByText("note-119.txt").first().waitFor({ timeout: 20_000 });
      await page.evaluate(() => scrollTo({ top: 600, behavior: "instant" }));
      if ((await scrolledAt(page, "body")).page < 300)
        fail("focus-scroll: the phone's Files list doesn't scroll the page");
      await tabThrough(page, ".mobile-header", "body", "the phone's header", ".shell-skip");

      step(
        "focus-scroll: Tab through Files' sticky sort buttons, its table scrolled down, moves nothing on a wide screen",
      );
      await atWidth(page, { width: 1440, height: 720 });
      await page.goto(files);
      await page.getByText("note-119.txt").first().waitFor({ timeout: 20_000 });
      const table = ".files-table-wrap";
      const scrolls = await page.evaluate((selector) => {
        const wrap = document.querySelector(selector);
        if (!wrap) return false;
        wrap.scrollTop = 400;
        return wrap.scrollTop > 0;
      }, table);
      if (!scrolls)
        fail("focus-scroll: Files' table doesn't scroll on its own at 1440 by 720, so its header can't stick");
      await page.evaluate(() => scrollTo({ top: 0, behavior: "instant" }));
      await tabThrough(page, `${table} thead`, table, "Files' sticky table header");
    } finally {
      rmSync(folder, { recursive: true, force: true });
    }
  },
};
