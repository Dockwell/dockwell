// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { SystemService, UpdateService } from "@dockwell/api";
import { Trans } from "@lingui/react/macro";

import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useFleet } from "./useFleet";

/**
 * Whether a server's agent runs another version than the control plane, as
 * Settings' control plane page says it: known only once both have said theirs.
 */
export function useAgentBehind(): (serverId: string) => boolean {
  const control = useQuery(SystemService.method.getVersion, {}).data?.build?.version ?? "";
  const fleet = useFleet();
  const servers = fleet.status === "connecting" ? [] : fleet.servers;
  return (serverId) => {
    const agent = servers.find((s) => s.id === serverId)?.agentBuild?.version ?? "";
    return control !== "" && agent !== "" && agent !== control;
  };
}

/** Whether the reader may open a server's Updates tab, which has the way to update its agent. */
export function useMayUpdateAgents(): boolean {
  return useMay()(UpdateService.method.getServerUpdates).allowed;
}

/**
 * The way to update a server's agent: its Updates tab, which has the command, as
 * AgentOutdated leads there. Only for a reader who may open it.
 */
export function UpdateAgentLink({ serverId, size = "sm" }: { serverId: string; size?: "sm" | "md" }) {
  if (!useMayUpdateAgents()) return null;
  return (
    <RouterButtonLink to="/servers/$serverId/updates" params={{ serverId }} variant="secondary" size={size}>
      <Trans>Update its agent</Trans>
    </RouterButtonLink>
  );
}
