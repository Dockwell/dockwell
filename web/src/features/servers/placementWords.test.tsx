// SPDX-License-Identifier: AGPL-3.0-only

import { Connection, type WatchServersResponse } from "@dockwell/api";
import { waitFor } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { activateLocale } from "../../app/i18n";
import { type Api, feed, renderWithApi } from "../../test/render";
import { aServer, changed, snapshotComplete } from "../../test/servers";
import { usePlacementReason } from "./placementWords";

/** The words for a reason, in the locale active. */
function wordsFor(api: Api = {}): (code: string, args?: string[], reason?: string, serverId?: string) => string {
  let say: ReturnType<typeof usePlacementReason> | undefined;
  function Probe() {
    say = usePlacementReason();
    return null;
  }
  renderWithApi(<Probe />, api);
  return (code, args = [], reason = "the control plane's words", serverId) => {
    if (!say) throw new Error("never rendered");
    return say({ reason, reasonCode: code, reasonArgs: args, ...(serverId ? { serverId } : {}) });
  };
}

describe("a scheduler's reason, in the reader's language (#1049, H1)", () => {
  it("words each code from its args, and falls back to the control plane's words", () => {
    const say = wordsFor();
    expect(say("runs_already")).toBe("runs a replica already");
    expect(say("offline")).toBe("not connected");
    expect(say("new", ["api", "pool:web", "known", "", "41", "80"])).toBe(
      "no replica of api yet, in pool:web, 41% memory free, 80% CPU free",
    );
    expect(say("new", ["api", "", ""])).toBe("no replica of api yet, its load isn't known yet");
    expect(say("arch", ["arm64", "api", "amd64"])).toBe("arm64, and api runs on amd64 alone");
    expect(say("", [], "held by a domain")).toBe("held by a domain");
  });

  it("says why a reader stays beside its database (ADR 0134, the review's H4 and L5)", () => {
    const say = wordsFor();
    expect(say("no_path", ["vps-2"])).toBe("no private path to vps-2");
    expect(say("beside", ["shared-db", "MySQL"])).toBe(
      "away from shared-db, a MySQL in another environment, which only its own server reaches",
    );
    expect(say("beside_unknown", ["shared-db", "vps-2"])).toBe(
      "away from shared-db, whose address vps-2 hasn't reported yet",
    );
    expect(say("old_agent", ["shared-db", "web-3"])).toBe(
      "away from shared-db, and the agent on web-3 can't keep a port path",
    );
  });

  it("in zh-CN, with none of the scheduler's English", async () => {
    await activateLocale("zh-CN");
    try {
      const say = wordsFor();
      expect(say("runs_already")).toBe("已运行一个副本");
      expect(say("new", ["api", "", "known", "", "41", "80"])).toBe("尚无 api 的副本，空闲内存 41%，空闲 CPU 80%");
    } finally {
      await activateLocale("en");
    }
  });

  it("says a server that's offline is down, as every fleet screen does, where it knows the server (L7)", async () => {
    const watch = feed<WatchServersResponse>();
    watch.push(changed(aServer({ id: "srv_3", name: "web-3", connection: Connection.UNREACHABLE })), snapshotComplete);
    const say = wordsFor({ servers: { watchServers: watch.stream } });
    await waitFor(() => expect(say("offline", [], "offline", "srv_3")).toBe("down"));
    expect(say("offline", [], "offline", "srv_9")).toBe("not connected");
  });
});
