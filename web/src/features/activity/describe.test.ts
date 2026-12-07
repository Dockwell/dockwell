// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import {
  ChangeSchema,
  ChangeSummaryKind,
  EventKind,
  EventSchema,
  IntentKind,
  PlanNoteSchema,
  PlanSchema,
  Surface,
} from "@dockwell/api";
import { i18n } from "@lingui/core";
import { describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { renderHookWithApi } from "../../test/render";
import { changeIcon, shownSummary, useDescribe } from "./describe";

describe("a change's mark", () => {
  it("says what it does: an undo, a restart, a deploy, taking away, or a plan", () => {
    const change = (init: Parameters<typeof create<typeof ChangeSchema>>[1]) => changeIcon(create(ChangeSchema, init));
    expect(change({ reverts: "chg_1" })).toBe("undo");
    expect(change({ plan: { intent: { kind: IntentKind.ROLL_BACK } } })).toBe("undo");
    expect(change({ restart: true })).toBe("refresh");
    expect(change({ plan: { intent: { kind: IntentKind.DEPLOY } } })).toBe("deploy");
    expect(change({ plan: { intent: { kind: IntentKind.REPULL } } })).toBe("deploy");
    expect(change({ plan: { summary: { destroy: 2 } } })).toBe("trash");
    // Taking one thing away to make another is a plan like any other.
    expect(change({ plan: { summary: { destroy: 1, create: 1 } } })).toBe("commit");
    expect(change({ plan: { summary: { create: 3 } } })).toBe("commit");
  });
});

describe("a change's title in the reader's language (#1049, H1)", () => {
  const change = (summary: string) => create(ChangeSchema, { summary });
  // What the panel knows of this fleet, as its lists say it.
  const known = new Set(["shop-data", "web-3", "blog.example.com"]);
  const knows = { has: (name: string) => known.has(name) };

  it("words rollbacks the same way with and without a summary message", () => {
    const { result } = renderHookWithApi(useDescribe, {});
    const original = "Run nginx:1.27 as web";
    const summary = "Roll back Run nginx:1.27 as web";
    const rollback = { rollback: true, reverts: "chg_run", summary };
    const legacy = create(EventSchema, { kind: EventKind.CHANGE, change: rollback });
    const structured = create(EventSchema, {
      kind: EventKind.CHANGE,
      change: {
        ...rollback,
        summaryMessage: {
          kind: ChangeSummaryKind.ROLL_BACK,
          inner: { kind: ChangeSummaryKind.RUN_IMAGE, parts: { image: "nginx:1.27", name: "web" } },
        },
      },
    });
    const summaries = new Map([["chg_run", original]]);
    expect(result.current(legacy, summaries).title).toBe(summary);
    expect(result.current(structured, summaries).title).toBe(summary);
  });

  it("words the control plane's own summaries, and leaves anyone else's as written", async () => {
    await activateLocale("zh-CN");
    try {
      expect(shownSummary(change("Install PostgreSQL 17.11 as shop-data"), i18n, knows)).toBe(
        "安装 PostgreSQL 17.11，命名为 shop-data",
      );
      expect(shownSummary(change("Serve blog.example.com from every server"), i18n, knows)).toBe(
        "由每台服务器提供 blog.example.com",
      );
      expect(shownSummary(change("Remove the PostgreSQL replica on web-3"), i18n, knows)).toBe(
        "移除 web-3 上的 PostgreSQL 副本",
      );
      expect(shownSummary(change("Tidy the blog's settings"), i18n, knows)).toBe("Tidy the blog's settings");
    } finally {
      await activateLocale("en");
    }
    expect(shownSummary(change("Serve blog.example.com from every server"), i18n, knows)).toBe(
      "Serve blog.example.com from every server",
    );
  });

  it("names the domains and servers Dockwell added back once they returned", () => {
    const note = (domain: string, server: string) =>
      create(PlanNoteSchema, { reason: "fleet_ingress_returned", names: [domain, server, `id-${server}`] });
    const back = create(ChangeSchema, {
      summary: "Serve blog.example.com and shop.example.com from web-3 again",
      proposedVia: Surface.AUTOMATIC,
      plan: create(PlanSchema, { notes: [note("shop.example.com", "web-3"), note("blog.example.com", "web-3")] }),
    });
    expect(shownSummary(back, i18n)).toBe("Serve blog.example.com and shop.example.com from web-3 again");
  });
});
