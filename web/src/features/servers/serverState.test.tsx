// SPDX-License-Identifier: AGPL-3.0-only

import { timestampFromDate } from "@bufbuild/protobuf/wkt";
import { Connection } from "@dockwell/api";
import { afterEach, describe, expect, it, vi } from "vitest";

import { renderHookWithApi } from "../../test/render";
import { aServer } from "../../test/servers";
import { serverStateKind, useServerState, useServerStateCounts } from "./serverState";

afterEach(() => {
  vi.useRealTimers();
});

describe("useServerState", () => {
  const stateOf = () => renderHookWithApi(() => useServerState(), {}).result.current;

  it("says a server that's down in one word, with when it was last heard and the command that restarts its agent", () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: new Date(2026, 11, 3, 9, 30) });
    const seen = timestampFromDate(new Date(2026, 11, 3, 9, 27));
    const state = stateOf()(aServer({ name: "web-3", connection: Connection.UNREACHABLE, lastSeenTime: seen }));
    expect(state).toMatchObject({
      kind: "down",
      status: "down",
      word: "Down",
      title: "web-3 is down",
      heard: "Last heard 3 min ago",
      fix: { text: "sudo systemctl restart dockwell", label: "Copy the restart command" },
    });
  });

  it("says a server whose agent never connected is waiting for it, with the idle ring and the start command", () => {
    const state = stateOf()(aServer({ name: "cache-1", connection: Connection.PENDING }));
    expect(state).toMatchObject({
      kind: "waiting",
      status: "stopped",
      word: "Waiting for its agent",
      title: "cache-1 is waiting for its agent",
      heard: undefined,
      fix: { text: "sudo systemctl enable --now dockwell", label: "Copy the start command" },
    });
  });

  it("takes the shell's summary of a server too, its OS's commands and its last word in milliseconds", () => {
    vi.useFakeTimers({ shouldAdvanceTime: true, now: new Date(2026, 11, 3, 9, 30) });
    const state = stateOf()({
      name: "edge-1",
      connection: Connection.UNREACHABLE,
      lastSeen: new Date(2026, 11, 3, 9, 20).getTime(),
      osId: "alpine",
    });
    expect(state.heard).toBe("Last heard 10 min ago");
    expect(state.fix?.text).toBe("sudo rc-service dockwell restart");
  });

  it("leaves a connected server its status's word and no fix", () => {
    const state = stateOf()(aServer({ name: "web-1", connection: Connection.CONNECTED }));
    expect(state).toMatchObject({ kind: "live", status: "healthy", word: "Healthy", fix: undefined });
  });

  it("counts servers down and waiting in the words beside their glyphs", () => {
    const counts = renderHookWithApi(() => useServerStateCounts(), {}).result.current;
    expect(counts.down(2)).toBe("2 down");
    expect(counts.waiting(1)).toBe("1 waiting for its agent");
    expect(counts.waiting(3)).toBe("3 waiting for their agents");
  });

  it("knows a state from a newer control plane is neither down nor waiting", () => {
    expect(serverStateKind(Connection.UNSPECIFIED)).toBe("live");
  });
});
