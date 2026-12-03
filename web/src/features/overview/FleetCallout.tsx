// SPDX-License-Identifier: AGPL-3.0-only

import { Connection, type Server } from "@dockwell/api";
import { Callout, PHONE_QUERY, type Tone, useMediaQuery } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { RouterButtonLink } from "../../lib/links";
import {
  agentVersionOf,
  UpgradeAgentLink,
  useMayUpgradeAgents,
  useOutdatedAgents,
  versionWords,
} from "../servers/AgentUpdate";
import { serviceCommands } from "../servers/commands";
import { useServerState } from "../servers/serverState";
import { CopyButton } from "../system/CopyCommand";

/** What a callout on the fleet's overview says, and which server it opens, if one. */
interface Notice {
  tone: Tone;
  title: string;
  body: ReactNode;
  /** The server to inspect; every server when it's about several. */
  serverId?: string;
  /** A command to copy and run on the server, where Dockwell can't act itself. */
  command?: { text: string; label: string; copied: string } | undefined;
  /** The servers whose agent the fleet action upgrades, where that is the fix. */
  upgrade?: readonly string[];
  /** The shape the state has of its own, such as the idle ring of a server waiting for its agent. */
  shape?: "ring";
}

/**
 * The one thing about the fleet to look at first, as Overview-Fleet leads with it:
 * servers that are down, then servers whose agent can't read Docker, then servers
 * waiting for their agent, then servers on an agent older than the control plane's.
 * Each says a server's state in the words every fleet screen has for it (#1049).
 * Alerts that fire, from ListAlerts once #304 lands, belong first in this order.
 */
export function FleetCallout({ servers }: { servers: readonly Server[] }) {
  const { t } = useLingui();
  const notice = useNotice(servers);
  // On a phone, as M-Overview-Fleet has it, a full button under the words.
  const phone = useMediaQuery(PHONE_QUERY);
  if (!notice) return null;
  const button = phone
    ? ({ size: "md", variant: "secondary", className: "overview-callout-action" } as const)
    : ({ size: "sm", variant: "ghost" } as const);
  // Inspect leads: what's wrong is on the server's page, and the command is a fallback (#802).
  const inspect = phone ? button : ({ ...button, variant: "secondary" } as const);
  return (
    <Callout
      tone={notice.tone}
      title={notice.title}
      {...(notice.shape ? { shape: notice.shape } : {})}
      actions={
        <>
          {notice.upgrade ? (
            <UpgradeAgentLink
              serverIds={notice.upgrade}
              size={inspect.size}
              variant={inspect.variant}
              {...(phone ? { className: "overview-callout-action" } : {})}
            />
          ) : null}
          {notice.serverId ? (
            <RouterButtonLink to="/servers/$serverId" params={{ serverId: notice.serverId }} {...inspect}>
              {t`Inspect`}
            </RouterButtonLink>
          ) : (
            <RouterButtonLink to="/servers" {...inspect}>
              {t`Inspect`}
            </RouterButtonLink>
          )}
          {notice.command ? (
            <CopyButton
              text={notice.command.text}
              label={notice.command.label}
              copiedLabel={notice.command.copied}
              {...button}
            />
          ) : null}
        </>
      }
    >
      {notice.body}
    </Callout>
  );
}

function useNotice(servers: readonly Server[]): Notice | undefined {
  const { t, i18n } = useLingui();
  // Every second, as the age counts in seconds for its first minute.
  const stateOf = useServerState(1000);
  const { control, outdated } = useOutdatedAgents(servers);
  const mayUpgrade = useMayUpgradeAgents();
  const names = (list: readonly Server[]) =>
    new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(list.map((s) => s.name));
  // What to run on a server where Dockwell can't act, as its service manager takes it. Closures, as t works only here.
  const docker = (s: Server) => ({
    text: serviceCommands(s).restartDocker,
    label: t`Copy the command that restarts Docker`,
    copied: t`Command copied`,
  });

  const down = servers.filter((s) => s.connection === Connection.UNREACHABLE);
  const [first] = down;
  if (down.length === 1 && first) {
    const state = stateOf(first);
    const heard = state.heard;
    return {
      tone: "critical",
      title: state.title,
      serverId: first.id,
      body: heard ? t`${heard}; its numbers are left out of the fleet's.` : t`Its agent disconnected.`,
      command: state.fix,
    };
  }
  if (down.length > 1) {
    const list = names(down);
    return {
      tone: "critical",
      title: plural(down.length, { one: "# server is down", other: "# servers are down" }),
      body: t`${list} are down; their numbers are left out of the fleet's.`,
      command: first ? stateOf(first).fix : undefined,
    };
  }

  const blind = servers.filter((s) => s.connection === Connection.CONNECTED && s.dockerUnreadableSince);
  const [one] = blind;
  if (blind.length === 1 && one) {
    const name = one.name;
    return {
      tone: "warning",
      title: t`${name} can't read Docker`,
      serverId: one.id,
      body: t`Its agent is connected; Docker doesn't answer.`,
      command: docker(one),
    };
  }
  if (blind.length > 1) {
    const list = names(blind);
    return {
      tone: "warning",
      title: plural(blind.length, { one: "# server can't read Docker", other: "# servers can't read Docker" }),
      body: t`On ${list}, the agent is connected and Docker doesn't answer.`,
      command: one ? docker(one) : undefined,
    };
  }

  const waiting = servers.filter((s) => s.connection === Connection.PENDING);
  const [next] = waiting;
  if (waiting.length === 1 && next) {
    const state = stateOf(next);
    return {
      tone: "info",
      shape: "ring",
      title: state.title,
      serverId: next.id,
      body: t`It joined, and its agent hasn't connected yet.`,
      command: state.fix,
    };
  }
  if (waiting.length > 1) {
    const list = names(waiting);
    return {
      tone: "info",
      shape: "ring",
      title: plural(waiting.length, {
        one: "# server is waiting for its agent",
        other: "# servers are waiting for their agents",
      }),
      body: t`${list} joined, and their agents haven't connected yet.`,
      command: next ? stateOf(next).fix : undefined,
    };
  }

  // An agent older than the control plane: named, with the fleet action that upgrades it (#1049, B1).
  const [old] = outdated;
  if (outdated.length === 1 && old) {
    const name = old.name;
    const version = agentVersionOf(old);
    const want = versionWords(control);
    return {
      tone: "warning",
      title: t`${name} runs agent ${version}, older than the control plane's ${want}`,
      serverId: old.id,
      body: t`Its agent may lack what newer pages and plans ask of it.`,
      ...(mayUpgrade ? { upgrade: [old.id] } : {}),
    };
  }
  if (outdated.length > 1) {
    const list = names(outdated);
    const want = versionWords(control);
    return {
      tone: "warning",
      title: plural(outdated.length, {
        one: `# server runs an agent older than the control plane's ${want}`,
        other: `# servers run agents older than the control plane's ${want}`,
      }),
      body: t`${list} may lack what newer pages and plans ask of their agents.`,
      ...(mayUpgrade ? { upgrade: outdated.map((s) => s.id) } : {}),
    };
  }
  return undefined;
}
