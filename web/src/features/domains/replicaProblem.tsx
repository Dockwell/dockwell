// SPDX-License-Identifier: AGPL-3.0-only
import { FleetAddressReason, type TrafficReplica } from "@dockwell/api";
import { ButtonLink } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import type { ReactNode } from "react";

import { RouterButtonLink } from "../../lib/links";
import { UpdateAgentLink, useMayUpdateAgents } from "../servers/AgentUpdate";

/** Where docs/fleet.md says how to fix what keeps a replica off its fleet address. */
const FLEET_DOCS = "https://github.com/Dockwell/dockwell/blob/main/docs/fleet.md";

/** The one action beside a replica's fleet address problem. */
export type ReplicaAction =
  | { kind: "docs"; href: string; label: string }
  | { kind: "agent"; serverId: string }
  | { kind: "app"; serviceId: string };

/**
 * The codes that come from a server's agent as it connects, so they hold for every replica on
 * that server: said once for the server, not on each replica's row.
 */
const SERVER_WIDE: readonly FleetAddressReason[] = [
  FleetAddressReason.CGROUP_V1,
  FleetAddressReason.NO_AGENT_CGROUP,
  FleetAddressReason.SOCKET_MATCHING,
  FleetAddressReason.NETWORK_PRIVILEGES,
];

/** The server-wide code a replica's problem has, or undefined for one of its own. */
export function serverWideReason(replica: TrafficReplica): FleetAddressReason | undefined {
  return !replica.agentOutdated && SERVER_WIDE.includes(replica.fleetAddressReason)
    ? replica.fleetAddressReason
    : undefined;
}

const docs = (anchor: string, label: string): ReplicaAction => ({
  kind: "docs",
  href: `${FLEET_DOCS}#${anchor}`,
  label,
});

/** A server-wide problem in the panel's words, with its docs section. */
export interface ServerProblem {
  words: ReactNode;
  action: ReplicaAction;
}

/**
 * Words a server-wide code once for its server: "This server…" on the server's own page,
 * and the server's name, which links it, in Traffic path.
 */
export function useServerProblem(): (reason: FleetAddressReason, server?: ReactNode) => ServerProblem | undefined {
  const { t } = useLingui();
  return (reason, server) => {
    switch (reason) {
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

/** A replica's fleet address problem in the panel's words, with the action that fixes it where there is one. */
export interface ReplicaProblem {
  words: string;
  action?: ReplicaAction;
}

/**
 * Words a replica's own fleet address problem's code (#1039) as a fact, with the one action
 * that fixes it: the docs section, Update its agent, or the replica's app. Beside an action
 * that does the fix, the fact alone; with none, the fix in words too. A server-wide code is
 * useServerProblem's, so this gives none for it. A problem with no code, or one this panel
 * doesn't know, keeps the words it came with, and no action: the fix isn't known. `here` is
 * the server's own page, which says "this server".
 */
export function useReplicaProblem({
  here = false,
}: {
  here?: boolean;
} = {}): (replica: TrafficReplica, where: { serviceId?: string }) => ReplicaProblem | undefined {
  const { t } = useLingui();
  const mayUpdate = useMayUpdateAgents();
  return (replica, { serviceId }) => {
    if (!replica.fleetAddressProblem && !replica.agentOutdated) return undefined;
    if (serverWideReason(replica) !== undefined) return undefined;
    const agent: ReplicaAction | undefined = mayUpdate ? { kind: "agent", serverId: replica.serverId } : undefined;
    // Its agent too old to say is the one problem the control plane also flags apart.
    switch (replica.agentOutdated ? FleetAddressReason.AGENT_OUTDATED : replica.fleetAddressReason) {
      case FleetAddressReason.AGENT_OUTDATED: {
        if (agent)
          return {
            words: here
              ? t`This server's agent is too old to check its replicas`
              : t`Its agent is too old to check its replicas`,
            action: agent,
          };
        return {
          words: here
            ? t`This server's agent is too old to check its replicas. Updating it fixes this`
            : t`Its agent is too old to check its replicas. Updating it fixes this`,
        };
      }
      case FleetAddressReason.FENCE_UNVERIFIED:
        return {
          words: t`The server can't verify the drain fence, so the drain waits`,
          action: docs("check-the-drain-fence", t`How to check the drain fence`),
        };
      case FleetAddressReason.NOT_ANSWERING:
        // Opening the app is where its fix is, not the fix, so the words still say it.
        return {
          words: t`Its fleet address doesn't answer. Make the app listen on every address, not only its Docker one`,
          action: serviceId ? { kind: "app", serviceId } : undefined,
        };
      case FleetAddressReason.DOCKER_ADDRESS_HELD:
        return {
          words: t`An ingress still reaches this replica by its Docker address while it moves to its fleet address`,
        };
      case FleetAddressReason.ENDPOINTS_CHANGED:
        return {
          words: t`Its Docker endpoints changed during the drain. The drain goes on once the fence catches up`,
        };
      default:
        // No code, or one this panel doesn't know: the words it came with.
        return { words: replica.fleetAddressProblem };
    }
  };
}

/** The action beside a replica's fleet address problem. */
export function ReplicaActionButton({ action }: { action: ReplicaAction }) {
  switch (action.kind) {
    case "agent":
      return <UpdateAgentLink serverId={action.serverId} />;
    case "app":
      return (
        <RouterButtonLink to="/apps/$serviceId" params={{ serviceId: action.serviceId }} variant="secondary" size="sm">
          <Trans>Open app</Trans>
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
