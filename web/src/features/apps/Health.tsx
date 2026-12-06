// SPDX-License-Identifier: AGPL-3.0-only

import { Connection, HealthCheckKind, type Healthcheck, type ImageConfig, TerminalService } from "@dockwell/api";
import { Loading, SkeletonRows, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMemo } from "react";

import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { useMay } from "../auth/may";
import { MachineWords } from "../changes/FailureNotice";
import { useAgoNow, useFleetView } from "../servers/useFleet";
import { RefLink } from "../shell/RefLink";
import type { AppHealth, HealthKind, RunsOnServer, Unread } from "./health";
import { checkCommand, joinWords } from "./specEdit";

/** An image's HEALTHCHECK test as it's written, such as curl -f http://localhost/, or "" for none. */
export function imageCheckWords(test: readonly string[]): string {
  const [form, ...rest] = test;
  switch (form) {
    case "CMD-SHELL":
      return rest.join(" ");
    case "CMD":
      return joinWords(rest);
  }
  return "";
}

/** What checks an app, resolved from its spec, its live agent reading, and its image config. */
export type ResolvedHealthCheck =
  | { kind: "http"; path: string; port: number }
  | { kind: "tcp"; port: number }
  | { kind: "command"; command: string }
  | { kind: "off" }
  | { kind: "image"; test: string }
  | { kind: "none" }
  | { kind: "unknown" };

/** One source for what checks an app, shared by Overview, Settings and tooltips so they never drift. */
export function resolveHealthCheck(
  check: Healthcheck | undefined,
  health: Pick<AppHealth, "check">,
  image: ImageConfig | undefined,
): ResolvedHealthCheck {
  if (check?.http) return { kind: "http", path: check.http.path || "/", port: check.http.port };
  if (check?.tcp) return { kind: "tcp", port: check.tcp.port };
  const test = check?.test ?? [];
  if (test[0] === "NONE") return { kind: "off" };
  if (test.length > 0) return { kind: "command", command: checkCommand(check) };
  const imageTest = image ? imageCheckWords(image.healthcheck) : "";
  // Trust the running container's live reading over the registry's current tag (L4).
  if (health.check === HealthCheckKind.NONE) return { kind: "none" };
  if (health.check === HealthCheckKind.COMMAND) return { kind: "image", test: imageTest };
  if (imageTest) return { kind: "image", test: imageTest };
  if (image !== undefined) return { kind: "none" };
  return { kind: "unknown" };
}

/** What a check said, as a sentence: the agent writes it to go inside one. */
function asSentence(said: string): string {
  const out = said.charAt(0).toUpperCase() + said.slice(1);
  return /[.!?]$/.test(out) ? out : `${out}.`;
}

/** How something runs, in the active locale. */
export interface HealthWords {
  /** In a word: "Healthy", or "Running" where nothing checks it. */
  word(health: Pick<AppHealth, "kind" | "read">): string;
  kind(kind: HealthKind): string;
  /** What is known of it on a server, for someone reading why it reads as it does. */
  says(server: RunsOnServer, now: number): string;
  /** Why the panel can't say how it runs, and when it last could. */
  unread(health: Pick<AppHealth, "why" | "heard">, now: number): string;
  /** The same, of every app at once, for a list to say once above it. */
  unreadAll(why: Unread, heard: Date | undefined, now: number): string;
}

export function useHealthWords(): HealthWords {
  const { t } = useLingui();
  const time = useTimeWords();
  const { servers } = useFleetView();
  return useMemo<HealthWords>(() => {
    // An agent the fleet has gone quiet from: what it last said is all there is.
    const gone = (id: string) => {
      const server = servers?.find((s) => s.id === id);
      return server !== undefined && server.connection !== Connection.CONNECTED;
    };
    const waiting = (id: string) => servers?.find((s) => s.id === id)?.connection === Connection.PENDING;
    const kind = (k: HealthKind): string => {
      switch (k) {
        case "healthy":
          return t`Healthy`;
        case "running":
          return t`Running`;
        case "starting":
          return t`Starting`;
        case "unhealthy":
          return t`Unhealthy`;
        case "not-running":
          return t`Not running`;
        case "paused":
          return t`Paused`;
        case "unknown":
          return t`Unknown`;
        case "finished":
          return t`Finished`;
      }
    };
    return {
      kind,
      unread(health, now) {
        const ago = health.heard ? time.ago(health.heard, now) : "";
        if (health.why === "offline") {
          return ago
            ? t`This browser is offline, so the panel can't say how this runs. It last heard ${ago}. Check your connection.`
            : t`This browser is offline, so the panel can't say how this runs. Check your connection.`;
        }
        return ago
          ? t`The panel can't reach the control plane, so it can't say how this runs. It last heard ${ago}, and keeps trying.`
          : t`The panel can't reach the control plane, so it can't say how this runs. It keeps trying.`;
      },
      unreadAll(why, heard, now) {
        const ago = heard ? time.ago(heard, now) : "";
        if (why === "offline") {
          return ago
            ? t`This browser is offline, so the panel can't say how your apps run, and they read Unknown. It last heard ${ago}. Check your connection.`
            : t`This browser is offline, so the panel can't say how your apps run, and they read Unknown. Check your connection.`;
        }
        return ago
          ? t`The panel can't reach the control plane, so it can't say how your apps run, and they read Unknown. It last heard ${ago}, and keeps trying.`
          : t`The panel can't reach the control plane, so it can't say how your apps run, and they read Unknown. It keeps trying.`;
      },
      word: (health) => (health.read === "reading" ? t`Checking` : kind(health.kind)),
      says(server, now) {
        const said = server.last?.output ?? "";
        switch (server.kind) {
          case "healthy": {
            // The agent says a port check that passed in English, the same each time.
            const port = /^a connection to port (\d+) was taken\.?$/i.exec(said)?.[1];
            if (port) return t`A connection to port ${port} was taken.`;
            return said ? asSentence(said) : t`Its check passed.`;
          }
          case "running": {
            const resolved = resolveHealthCheck(undefined, { check: server.check }, undefined);
            return resolved.kind === "none" || resolved.kind === "unknown" ? t`No health check` : t`No health check`;
          }
          case "starting":
            return said ? t`Its check hasn't passed yet: ${said}.` : t`Its check hasn't finished yet.`;
          case "unhealthy":
            return said ? asSentence(said) : t`Its check keeps failing.`;
          case "not-running":
            return said ? asSentence(said) : t`It has no container on this server.`;
          case "finished":
            return t`It ran to its end and exited 0, as a one-shot job does, so nothing restarts it.`;
          case "paused":
            return said.startsWith("paused by its revision")
              ? t`Paused by its revision. Unpause it from the app.`
              : t`The container is paused. Use Unpause in Docker.`;
          case "unknown": {
            const name = server.serverName;
            if (server.dockerUnreadableSince) {
              const since = time.ago(server.dockerUnreadableSince, now);
              return t`Docker hasn't answered the agent on ${name} since ${since}.`;
            }
            const word = server.lastSaid ? kind(server.lastSaid) : "";
            const ago = server.lastKnown ? time.ago(server.lastKnown, now) : "";
            if (gone(server.serverId)) {
              // Down, or waiting for its agent, in the words every fleet screen has (#1049's review, M3).
              if (waiting(server.serverId))
                return t`${name} is waiting for its agent, so nobody can say how this runs.`;
              return word && ago
                ? t`${name} is down, so nobody can say how this runs now. It last read ${word}, ${ago}.`
                : t`${name} is down, so nobody can say how this runs now.`;
            }
            if (server.stale) {
              return word && ago
                ? t`The agent on ${name} hasn't said how this runs since ${ago}, when it read ${word}.`
                : t`The agent on ${name} hasn't said how this runs lately.`;
            }
            return t`The agent on ${name} hasn't read how this runs yet.`;
          }
        }
      },
    };
  }, [t, time, servers]);
}

/** How it runs now, for what the record has to say, where that's known. Nothing, where it isn't. */
export function useRunsNow(health: AppHealth | undefined, name: string): string {
  const { t } = useLingui();
  if (health?.read !== "read") return "";
  switch (health.kind) {
    case "not-running":
      return t`${name} isn't running now.`;
    case "paused":
      return t`${name} is paused now, so it serves nothing.`;
    case "unhealthy":
      return t`${name} runs now, and fails its health check.`;
    case "unknown":
      return t`Nobody can say how ${name} runs now.`;
    case "healthy":
    case "running":
    case "starting":
    case "finished":
      return "";
  }
}

/** How something runs, as a shape, a word and a colour. */
export function HealthBadge({
  health,
  title,
  className,
  variant,
}: {
  health: Pick<AppHealth, "kind" | "read" | "status">;
  title?: string;
  className?: string;
  variant?: "dot" | "pill";
}) {
  const words = useHealthWords();
  const word = words.word(health);
  return (
    <StatusBadge
      status={health.status}
      label={word}
      labelIsState
      {...(variant ? { variant } : {})}
      {...(className ? { className } : {})}
      title={title ?? word}
    />
  );
}

/** A line for what's read of an app, for a tooltip: what it reads as, and why, where it says one thing. */
export function useHealthTitle(health: AppHealth): string {
  const words = useHealthWords();
  const now = useAgoNow(undefined);
  if (health.read === "failed") return words.unread(health, now);
  const [only] = health.servers;
  if (!only || health.servers.length > 1) return words.word(health);
  return `${words.word(health)}: ${words.says(only, now)}`;
}

/**
 * How it runs on each server: what it reads as and for how long, what its check last
 * said and when. With more than one server, each says for itself.
 */
export function RunsOnServers({ health, fleet }: { health: AppHealth; fleet: boolean }) {
  const may = useMay();
  const mayShell = may(TerminalService.method.listTerminals).allowed;
  const { t } = useLingui();
  const words = useHealthWords();
  const time = useTimeWords();
  const newest = health.servers
    .map((s) => s.last?.at)
    .filter((at): at is Date => at !== undefined)
    .sort((a, b) => b.getTime() - a.getTime())[0];
  const now = useAgoNow(newest);
  if (health.read === "failed") {
    return <p className="app-runs-unread">{words.unread(health, now)}</p>;
  }
  if (health.read === "reading") {
    return (
      <Loading label={t`Reading how it runs`}>
        <SkeletonRows rows={Math.max(1, health.servers.length)} lead="icon" end="value" dense />
      </Loading>
    );
  }
  if (health.servers.length === 0) {
    return <p className="app-runs-unread">{t`It isn't placed on a server.`}</p>;
  }
  return (
    <ul className="app-runs">
      {health.servers.map((server) => {
        const span = server.since ? time.span(Math.max(now - server.since.getTime(), 0)) : "";
        const checked = server.last?.at && server.check !== HealthCheckKind.NONE ? time.ago(server.last.at, now) : "";
        const showTime = server.kind !== "not-running" && server.kind !== "paused" && server.kind !== "unknown";
        return (
          <li key={server.serverId} className="app-runs-row">
            {fleet ? (
              <code className="app-runs-server">
                <RefLink kind="server" id={server.serverId} look="plain">
                  {server.serverName}
                </RefLink>
              </code>
            ) : null}
            <StatusBadge
              status={server.status}
              label={words.kind(server.kind)}
              labelIsState
              {...(span ? { meta: t`for ${span}` } : {})}
            />
            {/* On the server's line, at its end (#797). A shell is a way to a place only an admin reads, so it's left out for anyone else (ADR 0059). */}
            {server.container && showTime && mayShell ? (
              <RouterButtonLink
                to="/servers/$serverId/terminal"
                params={{ serverId: server.serverId }}
                search={{ container: server.container }}
                variant="ghost"
                size="sm"
                icon="terminal"
                className="app-runs-shell"
                aria-label={t`Open a shell in ${server.container} on ${server.serverName}`}
              >
                <Trans context="the button that opens a terminal in an app's container">Shell</Trans>
              </RouterButtonLink>
            ) : null}
            {server.kind === "running" ? null : (
              <p className="app-runs-said">
                <MachineWords names={[server.container, server.serverName]}>{words.says(server, now)}</MachineWords>
                {checked && showTime ? <span className="app-muted"> {checked}</span> : null}
              </p>
            )}
          </li>
        );
      })}
    </ul>
  );
}

/**
 * The class of a state's word in a phone's list. Healthy stays quiet, as M-Apps
 * has it: only what needs a look, or is moving, takes its colour.
 */
export function phoneWordClass(tone: string): string {
  return tone === "healthy" ? "apps-phone-word" : `apps-phone-word dw-tone-${tone}`;
}
