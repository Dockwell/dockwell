// SPDX-License-Identifier: AGPL-3.0-only

import { i18n } from "@lingui/core";
import { I18nProvider } from "@lingui/react";
import { render as plain, screen } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeAll, describe, expect, it, vi } from "vitest";

import { activateLocale } from "../../app/i18n";
import { setDisplayTimeZone } from "../../lib/format";
import { Lasting, When } from "./When";

const MINUTE = 60_000;

const render = (ui: ReactNode) => plain(<I18nProvider i18n={i18n}>{ui}</I18nProvider>);

/** Now, for every test: 8 Dec 2026, 12:00 UTC, which is 04:00 that day in Los Angeles. */
const NOW = Date.UTC(2026, 11, 8, 12, 0);

describe("When (#1206 audit, B2)", () => {
  beforeAll(() => activateLocale("en"));
  afterEach(() => {
    setDisplayTimeZone("");
    vi.useRealTimers();
  });
  const at = (ms: number) => {
    vi.useFakeTimers({ now: NOW, toFake: ["Date"] });
    return new Date(ms);
  };

  it("says a time under a day old as how long ago, with the exact time on hover in the person's zone", () => {
    setDisplayTimeZone("America/Los_Angeles");
    const fired = at(NOW - 17 * MINUTE);
    render(<When at={fired}>{(words) => `Fired ${words}`}</When>);
    const time = screen.getByText("Fired 17 min ago");
    expect(time.tagName).toBe("TIME");
    expect(time).toHaveAttribute("dateTime", fired.toISOString());
    // 8 Dec, 11:43 UTC is 03:43 in Los Angeles: the hover is the person's zone, not UTC's.
    expect(time).toHaveAttribute("title", "8 Dec 2026, 03:43");
  });

  it("says a date once it's more than a day old, the date in the person's zone", () => {
    // 6 Dec, 03:00 UTC: still 5 Dec in Los Angeles.
    const instant = Date.UTC(2026, 11, 6, 3, 0);
    setDisplayTimeZone("America/Los_Angeles");
    const { unmount } = render(<When at={at(instant)} />);
    expect(screen.getByText("5 Dec")).toBeVisible();
    expect(screen.getByText("5 Dec")).toHaveAttribute("title", "5 Dec 2026, 19:00");
    unmount();
    setDisplayTimeZone("UTC");
    render(<When at={at(instant)} />);
    expect(screen.getByText("6 Dec")).toBeVisible();
  });

  it("keeps the time of day past a day where it's asked to, for choosing between a day's backups", () => {
    setDisplayTimeZone("America/Los_Angeles");
    render(
      <When at={at(Date.UTC(2026, 11, 6, 3, 0))} precise>
        {(words) => `The backup from ${words}`}
      </When>,
    );
    expect(screen.getByText("The backup from 5 Dec 2026, 19:00")).toBeVisible();
    render(
      <When at={at(NOW - 9 * MINUTE)} precise>
        {(words) => `The backup from ${words}`}
      </When>,
    );
    expect(screen.getByText("The backup from 9 min ago")).toBeVisible();
  });

  it("says how long something has gone on, for Down for 18 min, and when it began on hover", () => {
    setDisplayTimeZone("America/Los_Angeles");
    render(<Lasting since={at(NOW - 18 * MINUTE)}>{(span) => `for ${span}`}</Lasting>);
    const time = screen.getByText("for 18 min");
    expect(time.tagName).toBe("TIME");
    expect(time).toHaveAttribute("title", "8 Dec 2026, 03:42");
  });
});
