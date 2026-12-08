// SPDX-License-Identifier: AGPL-3.0-only

import { describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { renderHookWithApi } from "../../test/render";
import type { AppState } from "./app";
import { useAppWords } from "./words";

describe("an app's state in words", () => {
  const words = () => renderHookWithApi(() => useAppWords(), {}).result.current;
  const offline = (servers: string[], away: AppState["away"]): AppState => ({
    kind: "offline",
    status: "degraded",
    servers,
    error: "",
    away,
  });

  it("says its servers waiting for their agents in the plural, down, and mixed states separately (F17)", () => {
    expect(words().state(offline(["cache-1"], "waiting"))).toBe("cache-1 waiting for its agent");
    expect(words().state(offline(["cache-1", "cache-2"], "waiting"))).toBe("cache-1, cache-2 waiting for their agents");
    expect(words().state(offline(["web-3"], "down"))).toBe("web-3 down");
    expect(
      words().state({
        ...offline(["ams-1-03", "nyc-1-04"], "mixed"),
        downServers: ["ams-1-03"],
        waitingServers: ["nyc-1-04"],
      }),
    ).toBe("ams-1-03 down · nyc-1-04 waiting for its agent");
  });

  it("uses server counts in compact mode so a phone header fits in English and zh-CN (L3)", async () => {
    const mixed: AppState = {
      ...offline(["ams-1-03", "nyc-1-04"], "mixed"),
      downServers: ["ams-1-03"],
      waitingServers: ["nyc-1-04"],
    };
    expect(words().state(mixed, { compact: true })).toBe("1 down · 1 waiting for its agent");
    await activateLocale("zh-CN");
    try {
      expect(words().state(mixed, { compact: true })).toBe("1 台宕机 · 1 台等待代理连接");
    } finally {
      await activateLocale("en");
    }
  });
});
