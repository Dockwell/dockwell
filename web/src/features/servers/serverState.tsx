// SPDX-License-Identifier: AGPL-3.0-only

import { type Timestamp, timestampDate } from "@bufbuild/protobuf/wkt";
import { Connection } from "@dockwell/api";
import { CopyButton, type Status, useUIStrings } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";
import { useMemo } from "react";

import { useTimeWords } from "../../lib/time";
import { serviceCommands } from "./commands";
import { serverStatus, useServerStateWord } from "./server";
import { useControlPlaneNow } from "./useFleet";

/**
 * What a page knows of a server, to say how it is: a whole Server from the fleet, or the
 * shell's summary of one, which has lastSeen in milliseconds and its OS as osId.
 */
export interface ServerStateOf {
  name: string;
  connection: Connection;
  lastSeenTime?: Timestamp | undefined;
  lastSeen?: number | undefined;
  inventory?: { osId: string } | undefined;
  osId?: string | undefined;
  dockerUnreadableSince?: unknown;
  strainedSince?: unknown;
  strained?: boolean | undefined;
}

/** Down: its agent was connected and isn't now. Waiting: it joined, and its agent never connected. */
export type ServerStateKind = "down" | "waiting" | "live";

/** The command to copy and run on a server that Dockwell can't reach to act on itself. */
export interface ServerStateFix {
  text: string;
  label: string;
  copied: string;
}

/** How a server is, in the words, glyph and fix every fleet screen uses for it (#1049). */
export interface ServerState {
  kind: ServerStateKind;
  /** The glyph: down, or the idle ring of one waiting, as the server list draws them. */
  status: Status;
  /** "Down", "Waiting for its agent", or its status's word while it reports. */
  word: string;
  /** The fact as a title: "web-3 is down", "cache-1 is waiting for its agent"; its name while it reports. */
  title: string;
  /** "Last heard 3 min ago", for one that's down and was heard from. */
  heard: string | undefined;
  /** What to copy to start its agent again, for one that's down or waiting. */
  fix: ServerStateFix | undefined;
}

/** Which of the states a connection is. A state from a newer control plane reads as live, drawn unknown. */
export function serverStateKind(connection: Connection): ServerStateKind {
  if (connection === Connection.UNREACHABLE) return "down";
  if (connection === Connection.PENDING) return "waiting";
  return "live";
}

/**
 * How a server is, the one way every fleet screen says it: Servers, a server's page, the Overview,
 * Traffic path, Fleet traffic, the private network, the app and database pages. Each page adds
 * only its own fact after the word, so a new screen can't invent another name for down or
 * waiting. every is how often "Last heard" counts on.
 */
export function useServerState(every = 15_000): (server: ServerStateOf) => ServerState {
  const { t } = useLingui();
  const stateWord = useServerStateWord();
  const words = useTimeWords();
  const now = useControlPlaneNow(every);
  return (server) => {
    const kind = serverStateKind(server.connection);
    const name = server.name;
    const commands = serviceCommands({ inventory: server.inventory ?? { osId: server.osId ?? "" } });
    const seenAt = server.lastSeenTime
      ? timestampDate(server.lastSeenTime)
      : server.lastSeen !== undefined
        ? new Date(server.lastSeen)
        : undefined;
    const seen = kind === "down" && seenAt !== undefined ? words.ago(seenAt, now) : undefined;
    return {
      kind,
      status: kind === "live" ? serverStatus(server) : kind === "down" ? "down" : "stopped",
      word: stateWord(server),
      title: kind === "down" ? t`${name} is down` : kind === "waiting" ? t`${name} is waiting for its agent` : name,
      heard: seen ? t`Last heard ${seen}` : undefined,
      fix:
        kind === "down"
          ? { text: commands.restartAgent, label: t`Copy the restart command`, copied: t`Restart command copied` }
          : kind === "waiting"
            ? { text: commands.startAgent, label: t`Copy the start command`, copied: t`Start command copied` }
            : undefined,
    };
  };
}

/** How many servers are down, or waiting for their agents, in the words of a count beside its glyph. */
export function useServerStateCounts(): { down: (count: number) => string; waiting: (count: number) => string } {
  const strings = useUIStrings();
  return useMemo(
    () => ({
      down: (count) => strings.fleetGrid.count(count, "down"),
      waiting: (count) => plural(count, { one: "# waiting for its agent", other: "# waiting for their agents" }),
    }),
    [strings],
  );
}

/** A server's fix, the command to copy, where it has one. */
export function ServerStateFixButton({
  state,
  size,
  variant = "secondary",
  disabled,
  className,
}: {
  state: { fix?: ServerStateFix | undefined };
  size?: "sm" | "md";
  variant?: "secondary" | "ghost";
  disabled?: boolean;
  className?: string;
}) {
  if (!state.fix) return null;
  return (
    <CopyButton
      text={state.fix.text}
      label={state.fix.label}
      copiedLabel={state.fix.copied}
      variant={variant}
      disabled={disabled}
      {...(size ? { size } : {})}
      {...(className ? { className } : {})}
    />
  );
}
