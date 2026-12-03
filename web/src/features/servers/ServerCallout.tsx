// SPDX-License-Identifier: AGPL-3.0-only

import type { Server } from "@dockwell/api";
import { Callout } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";

import { ServerStateFixButton, useServerState } from "./serverState";

/**
 * Says when a server is down or waiting for its agent, in its state's words and glyph, with the
 * command that starts its agent on the server to copy: Dockwell can't reach the server to do it itself.
 */
export function ServerCallout({ server }: { server: Server }) {
  const { t } = useLingui();
  // Every second, as the age counts in seconds for its first minute.
  const state = useServerState(1000)(server);
  if (state.kind === "live") return null;
  const heard = state.heard;
  return (
    <Callout
      tone={state.kind === "down" ? "critical" : "info"}
      // Waiting is the idle ring the server list draws it with, not the dot of work in flight (#1049, A3).
      {...(state.kind === "waiting" ? { shape: "ring" as const } : {})}
      title={state.title}
      actions={<ServerStateFixButton state={state} />}
    >
      {state.kind === "down"
        ? heard
          ? t`${heard}; the numbers here are from then.`
          : t`Its agent disconnected.`
        : t`It joined, and its agent hasn't connected yet.`}
    </Callout>
  );
}
