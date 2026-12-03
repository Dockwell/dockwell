// SPDX-License-Identifier: AGPL-3.0-only

import { describe, expect, it } from "vitest";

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

  it("says its servers waiting for their agents in the plural, and down as the fleet does (#1049's review, L3)", () => {
    expect(words().state(offline(["cache-1"], "waiting"))).toBe("cache-1 waiting for its agent");
    expect(words().state(offline(["cache-1", "cache-2"], "waiting"))).toBe("cache-1, cache-2 waiting for their agents");
    expect(words().state(offline(["web-3"], "down"))).toBe("web-3 down");
  });
});
