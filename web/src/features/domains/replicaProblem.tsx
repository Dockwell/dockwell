// SPDX-License-Identifier: AGPL-3.0-only
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ComposeService,
  DockerObjectKind,
  DockerService,
  FleetAddressReason,
  type FleetRangeConflict,
  FleetRangeConflictKind,
  type FleetReplicaNetwork,
  type TrafficReplica,
} from "@dockwell/api";
import { Button, ButtonLink, CopyButton } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink, useMayUpgradeAgents } from "../servers/AgentUpdate";

/** Where docs/fleet.md says how to fix what keeps a replica off its fleet address. */
const FLEET_DOCS = "https://github.com/Dockwell/dockwell/blob/main/docs/fleet.md";

/** docs/fleet.md's section on moving what conflicts with a server's fleet range. */
const RANGE_CONFLICT_DOCS = "move-what-conflicts-with-the-fleet-range";

/** docs/fleet.md's section on putting an app on a bridge network, for its fleet address (#1060). */
const NO_BRIDGE_DOCS = "put-the-app-on-a-bridge-network";

/** docs/fleet.md's section on making an app listen on every address, for its fleet address. */
const NOT_ANSWERING_DOCS = "make-the-app-answer-on-its-fleet-address";

/** The one action beside a replica's fleet address problem. */
export type ReplicaAction =
  | { kind: "docs"; href: string; label: string }
  | { kind: "agent"; serverId: string }
  | { kind: "app"; serviceId: string }
  | { kind: "network"; serverId: string; networkId: string }
  /** The reviewed plan that moves a bridge the private network leased out of the fleet range (#1060). */
  | { kind: "move"; serverId: string; networkId: string }
  /** An environment's Compose file, where its apps' networks are set (#1060's review, M3). */
  | { kind: "compose"; serverId: string; environmentId: string };

/**
 * The codes that come from a server's agent as it connects, so they hold for every replica on
 * that server: said once for the server, not on each replica's row. An agent too old to check
 * its replicas is one too.
 */
const SERVER_WIDE: readonly FleetAddressReason[] = [
  FleetAddressReason.AGENT_OUTDATED,
  FleetAddressReason.CGROUP_V1,
  FleetAddressReason.NO_AGENT_CGROUP,
  FleetAddressReason.SOCKET_MATCHING,
  FleetAddressReason.NETWORK_PRIVILEGES,
];

/**
 * The server-wide code a replica's problem has, or undefined for one of its own. A range
 * conflict is one too (#1041): it stops every fleet address on its server, so it's said once,
 * naming the range and what conflicts. One that came without them stays on the replica's row,
 * in the words it came with.
 */
export function serverWideReason(replica: TrafficReplica): FleetAddressReason | undefined {
  if (replica.agentOutdated) return FleetAddressReason.AGENT_OUTDATED;
  if (replica.fleetAddressReason === FleetAddressReason.RANGE_CONFLICT)
    return replica.rangeConflict ? FleetAddressReason.RANGE_CONFLICT : undefined;
  return SERVER_WIDE.includes(replica.fleetAddressReason) ? replica.fleetAddressReason : undefined;
}

/** A server-wide problem as Traffic path and the Fleet traffic card list it: once per server and state. */
export interface ServerWide {
  reason: FleetAddressReason;
  /** For a range conflict, the range and what conflicts. */
  conflict?: FleetRangeConflict;
}

/** A replica's server-wide problem, or undefined for one of its own. */
export function serverWideOf(replica: TrafficReplica): ServerWide | undefined {
  const reason = serverWideReason(replica);
  if (reason === undefined) return undefined;
  return reason === FleetAddressReason.RANGE_CONFLICT ? { reason, conflict: replica.rangeConflict } : { reason };
}

/** Whether two server-wide problems say the same thing, to say it once. */
export function sameServerWide(a: ServerWide, b: ServerWide): boolean {
  return (
    a.reason === b.reason &&
    a.conflict?.range === b.conflict?.range &&
    a.conflict?.kind === b.conflict?.kind &&
    a.conflict?.name === b.conflict?.name
  );
}

const docs = (anchor: string, label: string): ReplicaAction => ({
  kind: "docs",
  href: `${FLEET_DOCS}#${anchor}`,
  label,
});

/** A server-wide problem in the panel's words, with its docs section or Upgrade agent. */
export interface ServerProblem {
  words: ReactNode;
  /** A command that fixes it on the server, to copy, before the action. */
  copy?: CopyCommand;
  /** None for an outdated agent where the reader may not update it: the words say the fix. */
  action?: ReplicaAction;
}

/** A command to copy, with its button's words. */
export interface CopyCommand {
  text: string;
  label: string;
  copied: string;
}

/** A server-wide problem's command to copy, then its action. */
export function ServerProblemActions({ problem }: { problem: ServerProblem }) {
  return (
    <>
      {problem.copy ? (
        <CopyButton text={problem.copy.text} label={problem.copy.label} copiedLabel={problem.copy.copied} size="sm" />
      ) : null}
      {problem.action ? <ReplicaActionButton action={problem.action} /> : null}
    </>
  );
}

/**
 * Words a server-wide code once for its server: "This server…" on the server's own page,
 * and the server's name, which links it, in Traffic path.
 */
export function useServerProblem(): (
  problem: ServerWide,
  serverId: string,
  server?: ReactNode,
) => ServerProblem | undefined {
  const { t } = useLingui();
  const mayUpdate = useMayUpgradeAgents();
  const rangeConflict = useRangeConflict();
  return ({ reason, conflict }, serverId, server) => {
    switch (reason) {
      case FleetAddressReason.RANGE_CONFLICT:
        return conflict ? rangeConflict(conflict, serverId, server) : undefined;
      case FleetAddressReason.AGENT_OUTDATED:
        // Beside Upgrade agent, the fact; with no way to update it, the fix in words too.
        if (mayUpdate)
          return {
            words: server ? (
              <Trans>{server}'s agent is too old to check its replicas</Trans>
            ) : (
              t`This server's agent is too old to check its replicas`
            ),
            action: { kind: "agent", serverId },
          };
        return {
          words: server ? (
            <Trans>{server}'s agent is too old to check its replicas. Updating it fixes this</Trans>
          ) : (
            t`This server's agent is too old to check its replicas. Updating it fixes this`
          ),
        };
      case FleetAddressReason.CGROUP_V1:
        return {
          words: server ? (
            <Trans>{server} runs cgroup v1, so its replicas are reached by their Docker addresses</Trans>
          ) : (
            t`This server runs cgroup v1, so its replicas are reached by their Docker addresses`
          ),
          action: docs("enable-cgroup-v2", t`How to enable cgroup v2`),
        };
      case FleetAddressReason.NO_AGENT_CGROUP:
        return {
          words: server ? (
            <Trans>
              The agent on {server} shares its cgroup, so its replicas are reached by their Docker addresses
            </Trans>
          ) : (
            t`This server's agent shares its cgroup, so its replicas are reached by their Docker addresses`
          ),
          action: docs("run-the-agent-in-its-own-cgroup", t`How to give the agent its own cgroup`),
        };
      case FleetAddressReason.SOCKET_MATCHING:
        return {
          words: server ? (
            <Trans>
              The kernel on {server} can't match sockets by cgroup, so its replicas are reached by their Docker
              addresses
            </Trans>
          ) : (
            t`This server's kernel can't match sockets by cgroup, so its replicas are reached by their Docker addresses`
          ),
          action: docs("let-the-kernel-match-fleet-sockets", t`How to enable socket matching`),
        };
      case FleetAddressReason.NETWORK_PRIVILEGES:
        return {
          words: server ? (
            <Trans>The agent on {server} lacks the network privileges to set up fleet addresses</Trans>
          ) : (
            t`This server's agent lacks the network privileges to set up fleet addresses`
          ),
          action: docs("give-the-agent-its-network-privileges", t`How to give it network privileges`),
        };
      default:
        return undefined;
    }
  };
}

/** The routing table Dockwell keeps fleet routes in, as the agent's routeTable. */
const FLEET_TABLE = 24629;

/**
 * The command that removes a route or a policy rule a fleet range conflicts with, as root on
 * its server, or undefined for a Docker network, which opens on its own page.
 */
export function removeCommand({ kind, name, table }: FleetRangeConflict): string | undefined {
  // What goes into a command a person runs as root is only ever a prefix or a number: anything
  // else the server reports gets the docs, never a command to paste (#1041).
  const routeTable = table || (kind === FleetRangeConflictKind.ROUTE ? 254 : FLEET_TABLE);
  if (!Number.isInteger(routeTable) || routeTable < 0) return undefined;
  switch (kind) {
    case FleetRangeConflictKind.ROUTE:
      return isPrefix(name) ? `sudo ip route del ${name} table ${routeTable}` : undefined;
    case FleetRangeConflictKind.FLEET_TABLE_ROUTE: {
      const dest = name || "default";
      return dest === "default" || isPrefix(dest) ? `sudo ip route del ${dest} table ${routeTable}` : undefined;
    }
    case FleetRangeConflictKind.RULE:
      return /^\d{1,10}$/.test(name) ? `sudo ip rule del priority ${name}` : undefined;
    default:
      return undefined;
  }
}

/** An IPv4 or IPv6 address, with or without a prefix length, and nothing else. */
function isPrefix(value: string): boolean {
  const [address = "", length, extra] = value.split("/");
  if (extra !== undefined || (length !== undefined && !/^\d{1,3}$/.test(length))) return false;
  const v4 = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(address);
  if (v4) return v4.slice(1).every((part) => Number(part) <= 255) && Number(length ?? 32) <= 32;
  return /^[0-9a-fA-F:]+$/.test(address) && address.includes(":") && Number(length ?? 128) <= 128;
}

/**
 * Words a range conflict (#1041) as fact and consequence: the range, what conflicts by its kind
 * and name, and that the server's replicas keep their Docker addresses, on the server's own page,
 * and with the server's name in Traffic path. Someone who may change the server gets the fix: a
 * Docker network opens on its page, which shows what uses it and removes it, and a route or a
 * rule comes as the command that removes it, beside the docs, which say to remove what adds it
 * back too. Anyone else gets the docs, which say what an admin does.
 */
function useRangeConflict(): (conflict: FleetRangeConflict, serverId: string, server?: ReactNode) => ServerProblem {
  const { t } = useLingui();
  const may = useMay();
  // Docker's networks and the host's routes are the server's, not a project's: an install admin's.
  const mayFix = may(DockerService.method.getDockerObject).allowed;
  // Moving a network is a reviewed Docker change, which only who may plan one is offered.
  const mayMove = mayFix && may(DockerService.method.planDockerMaintenance).allowed;
  return (conflict, serverId, server) => {
    const { range, kind, name, networkId } = conflict;
    const command = mayFix ? removeCommand(conflict) : undefined;
    const howTo = mayFix
      ? docs(RANGE_CONFLICT_DOCS, t`How to clear the conflict`)
      : docs(RANGE_CONFLICT_DOCS, t`How an admin clears it`);
    const copy = command ? { text: command, label: t`Copy the command`, copied: t`Command copied` } : undefined;
    switch (kind) {
      case FleetRangeConflictKind.DOCKER_NETWORK:
        // A bridge the private network leased there before the range was reserved: Dockwell's
        // own, which its plan moves (#1060), not one to remove by hand.
        // The name is code: a sans font draws an x between digits as a times sign (#1060's review, L2).
        if (conflict.leased)
          return {
            words: server ? (
              <Trans>
                {server}'s fleet range {range} is held by private network bridge <code>{name}</code>, so its replicas
                are reached by their Docker addresses
              </Trans>
            ) : (
              <Trans>
                This server's fleet range {range} is held by private network bridge <code>{name}</code>, so its replicas
                are reached by their Docker addresses
              </Trans>
            ),
            action: networkId && mayMove ? { kind: "move", serverId, networkId } : howTo,
          };
        return {
          words: server ? (
            <Trans>
              {server}'s fleet range {range} conflicts with Docker network {name}, so its replicas are reached by their
              Docker addresses
            </Trans>
          ) : (
            t`This server's fleet range ${range} conflicts with Docker network ${name}, so its replicas are reached by their Docker addresses`
          ),
          action: networkId && mayFix ? { kind: "network", serverId, networkId } : howTo,
        };
      case FleetRangeConflictKind.ROUTE:
        return {
          words: server ? (
            <Trans>
              {server}'s fleet range {range} conflicts with the route to {name}, so its replicas are reached by their
              Docker addresses
            </Trans>
          ) : (
            t`This server's fleet range ${range} conflicts with the route to ${name}, so its replicas are reached by their Docker addresses`
          ),
          copy,
          action: howTo,
        };
      case FleetRangeConflictKind.RULE:
        return {
          words: server ? (
            <Trans>
              {server}'s fleet range {range} conflicts with the policy rule at priority {name}, so its replicas are
              reached by their Docker addresses
            </Trans>
          ) : (
            t`This server's fleet range ${range} conflicts with the policy rule at priority ${name}, so its replicas are reached by their Docker addresses`
          ),
          copy,
          action: howTo,
        };
      case FleetRangeConflictKind.FLEET_TABLE_ROUTE:
        return {
          words: server ? (
            <Trans>
              {server}'s fleet range {range} conflicts with a route Dockwell didn't add to its fleet routing table, so
              its replicas are reached by their Docker addresses
            </Trans>
          ) : (
            t`This server's fleet range ${range} conflicts with a route Dockwell didn't add to its fleet routing table, so its replicas are reached by their Docker addresses`
          ),
          copy,
          action: howTo,
        };
      default:
        // A kind this panel doesn't know yet: what it may be, as the docs list each.
        return {
          words: server ? (
            <Trans>
              {server}'s fleet range {range} conflicts with a route, a policy rule or a Docker network, so its replicas
              are reached by their Docker addresses
            </Trans>
          ) : (
            t`This server's fleet range ${range} conflicts with a route, a policy rule or a Docker network, so its replicas are reached by their Docker addresses`
          ),
          action: howTo,
        };
    }
  };
}

/** A replica's fleet address problem in the panel's words, with the action that fixes it where there is one. */
export interface ReplicaProblem {
  words: string;
  action?: ReplicaAction;
}

/**
 * Words a replica's own fleet address problem's code (#1039) as a fact, with the one action
 * that helps: the docs section or the replica's app. Beside an action that does the fix, the
 * fact alone; with none, the fix in words too. A server-wide code, an outdated agent among
 * them, is useServerProblem's, so this gives none for it. A problem with no code, or one this
 * panel doesn't know, keeps the words it came with, and no action: the fix isn't known.
 */
export function useReplicaProblem(): (
  replica: TrafficReplica,
  where: { serviceId?: string },
) => ReplicaProblem | undefined {
  const { t, i18n } = useLingui();
  const may = useMay();
  // The networks a replica on no bridge is on, each with its driver: "lan (macvlan)".
  const networksWords = (networks: readonly FleetReplicaNetwork[]) =>
    networks.length === 0
      ? ""
      : new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(
          networks.map(({ name, driver }) => (driver ? `${name} (${driver})` : name)),
        );
  return (replica, { serviceId }) => {
    if (!replica.fleetAddressProblem && !replica.agentOutdated) return undefined;
    if (serverWideReason(replica) !== undefined) return undefined;
    switch (replica.fleetAddressReason) {
      case FleetAddressReason.FENCE_UNVERIFIED:
        return {
          words: t`The server can't verify the drain fence, so the drain waits`,
          action: docs("check-the-drain-fence", t`How to check the drain fence`),
        };
      case FleetAddressReason.NOT_ANSWERING:
        // Opening the app is where its fix is, not the fix, so the words still say it; on the app's
        // own page (no serviceId), fall back to the listen-address docs, as NO_BRIDGE does.
        return {
          words: t`Its fleet address doesn't answer. Make the app listen on every address, not only its Docker one`,
          action: serviceId ? { kind: "app", serviceId } : docs(NOT_ANSWERING_DOCS, t`How to make it answer`),
        };
      case FleetAddressReason.DOCKER_ADDRESS_HELD:
        return {
          words: t`An ingress still reaches this replica by its Docker address while it moves to its fleet address`,
        };
      case FleetAddressReason.ENDPOINTS_CHANGED:
        return {
          words: t`Its Docker endpoints changed during the drain. The drain goes on once the fence catches up`,
        };
      case FleetAddressReason.NO_BRIDGE: {
        // The fact and what it costs; the action opens where its networks are set, its environment's
        // Compose file, for who may edit it, else its app, else the docs (#1060's review, M3).
        const on = networksWords(replica.replicaNetworks);
        return {
          words: on
            ? t`It's on no Docker bridge, only ${on}, so it's reached by its Docker address`
            : t`It's on no Docker bridge, so it's reached by its Docker address`,
          // Offered to who may change the file: plan its environment's Compose workspace.
          action:
            replica.environmentId &&
            may(ComposeService.method.planComposeWorkspace, { environment: replica.environmentId }).allowed
              ? { kind: "compose", serverId: replica.serverId, environmentId: replica.environmentId }
              : serviceId
                ? { kind: "app", serviceId }
                : docs(NO_BRIDGE_DOCS, t`How to put it on a bridge`),
        };
      }
      case FleetAddressReason.RANGE_CONFLICT:
        // One that came without what conflicts: the words it came with, which name it, and the docs.
        return {
          words: sentenceCase(replica.fleetAddressProblem),
          action: docs(RANGE_CONFLICT_DOCS, t`How to clear the conflict`),
        };
      default:
        // No code, or one this panel doesn't know: the words it came with, as a sentence starts,
        // though the agent may start them lowercase, as a route conflict does.
        return { words: sentenceCase(replica.fleetAddressProblem) };
    }
  };
}

/** Words from an agent, with a capital first letter, as the panel starts a line. */
function sentenceCase(words: string): string {
  return words.charAt(0).toUpperCase() + words.slice(1);
}

/** The action beside a replica's fleet address problem. */
export function ReplicaActionButton({ action }: { action: ReplicaAction }) {
  switch (action.kind) {
    case "agent":
      return <UpgradeAgentLink serverIds={[action.serverId]} />;
    case "app":
      return (
        <RouterButtonLink to="/apps/$serviceId" params={{ serviceId: action.serviceId }} variant="secondary" size="sm">
          <Trans>Open app</Trans>
        </RouterButtonLink>
      );
    case "network":
      return (
        <RouterButtonLink
          to="/servers/$serverId/docker/networks/$networkId"
          params={{ serverId: action.serverId, networkId: action.networkId }}
          variant="secondary"
          size="sm"
        >
          <Trans>Open network</Trans>
        </RouterButtonLink>
      );
    case "move":
      return <MoveNetworkButton serverId={action.serverId} networkId={action.networkId} />;
    case "compose":
      return (
        <RouterButtonLink
          to="/servers/$serverId/docker/composes/$composeId"
          params={{ serverId: action.serverId, composeId: action.environmentId }}
          search={{ view: "file" }}
          variant="secondary"
          size="sm"
        >
          <Trans>Open Compose file</Trans>
        </RouterButtonLink>
      );
    case "docs":
      return (
        <ButtonLink href={action.href} target="_blank" rel="noreferrer" icon="external" variant="secondary" size="sm">
          {action.label}
        </ButtonLink>
      );
  }
}

/** Opens the reviewed plan that moves a bridge the private network leased out of the fleet range (#1060). */
function MoveNetworkButton({ serverId, networkId }: { serverId: string; networkId: string }) {
  const transport = useTransport();
  const sheet = useChangeSheet();
  return (
    <Button
      variant="secondary"
      size="sm"
      onClick={() =>
        sheet.open({
          kind: "plan",
          make: () =>
            createClient(DockerService, transport).planDockerMaintenance({
              operation: {
                case: "networkMove",
                value: { network: { serverId, engineId: networkId, kind: DockerObjectKind.NETWORK } },
              },
            }),
        })
      }
    >
      <Trans>Move network</Trans>
    </Button>
  );
}
