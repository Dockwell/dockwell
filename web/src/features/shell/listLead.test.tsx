// SPDX-License-Identifier: AGPL-3.0-only

import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { I18nProvider } from "@lingui/react";
import { render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { activateLocale, i18n } from "../../app/i18n";
import { type ListCountKind, useListCount } from "./listLead";

function Probe({ kind, count, server }: { kind: ListCountKind; count: number; server?: string }) {
  const text = useListCount(kind, count, { server });
  return <p data-testid="lead">{text}</p>;
}

afterEach(async () => {
  await activateLocale("en");
});

describe("listLead", () => {
  it.each<[ListCountKind, number, string | undefined, string]>([
    ["apps", 0, "web-1", "0 apps on web-1"],
    ["apps", 1, "web-1", "1 app on web-1"],
    ["apps", 2, undefined, "2 apps"],
    ["websites", 0, "web-1", "0 websites on web-1"],
    ["websites", 1, "web-1", "1 website on web-1"],
    ["websites", 3, undefined, "3 websites"],
    ["databases", 0, "web-1", "0 databases on web-1"],
    ["databases", 2, "web-1", "2 databases on web-1"],
    ["databases", 2, undefined, "2 databases"],
    ["tasks", 0, "web-1", "0 tasks on web-1"],
    ["tasks", 1, undefined, "1 task"],
    ["connections", 0, undefined, "0 connections"],
    ["domains", 1, undefined, "1 domain"],
    ["backups", 4, undefined, "4 backups"],
    ["projects", 2, undefined, "2 projects"],
  ])("formats %s (%i, server=%s) as %s", (kind, count, server, expected) => {
    render(
      <I18nProvider i18n={i18n}>
        <Probe kind={kind} count={count} server={server} />
      </I18nProvider>,
    );
    expect(screen.getByTestId("lead")).toHaveTextContent(expected);
  });

  it("formats server-scoped counts in Simplified Chinese", async () => {
    await activateLocale("zh-CN");
    render(
      <I18nProvider i18n={i18n}>
        <Probe kind="websites" count={2} server="web-1" />
      </I18nProvider>,
    );
    expect(screen.getByTestId("lead")).toHaveTextContent("web-1 上有 2 个网站");
  });

  it("includes the bottom safe-area inset in --tabbar-height so sticky bars clear the home indicator (#1073, M3)", () => {
    const css = readFileSync(resolve(import.meta.dirname, "Shell.css"), "utf8");
    expect(css).toMatch(/--tabbar-height:\s*calc\([^;]*env\(safe-area-inset-bottom/);
  });
});
