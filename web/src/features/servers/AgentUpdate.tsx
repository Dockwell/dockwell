// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { ChangeService, type Server, SystemService } from "@dockwell/api";
import { useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";

import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { shortVersion } from "../shell/version";
import { useFleet } from "./useFleet";

/** The control plane's own version, short, as the rail says it, or "" until it has said. */
export function useControlVersion(): string {
  const version = useQuery(SystemService.method.getVersion, {}).data?.build?.version ?? "";
  return version ? shortVersion(version) : "";
}

/** Whether a short version is a release, such as 0.48.0 or 0.49.0-rc.1, not a development build. */
export function isRelease(short: string): boolean {
  return /^\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$/.test(short) && !short.endsWith("dev");
}

/**
 * How two releases are ordered, number by number: below 0 when a comes first. A pre-release comes
 * before its release, as 0.48.0-rc.1 before 0.48.0.
 */
export function releaseOrder(a: string, b: string): number {
  const [coreA = "", preA = ""] = a.split(/-(.*)/s);
  const [coreB = "", preB = ""] = b.split(/-(.*)/s);
  const partsA = coreA.split(".").map(Number);
  const partsB = coreB.split(".").map(Number);
  for (let i = 0; i < 3; i++) {
    const d = (partsA[i] ?? 0) - (partsB[i] ?? 0);
    if (d !== 0) return d;
  }
  if (preA === preB) return 0;
  if (preA === "") return 1;
  if (preB === "") return -1;
  return preA.localeCompare(preB, undefined, { numeric: true });
}

/**
 * Whether a server's agent is older than the control plane: both releases, and the agent's lower,
 * number by number (#1049's review, M2). A newer agent isn't, and nothing is on a control plane
 * that's a development build, which has no release to upgrade to. The control server's agent is
 * the control plane's own build, so it never is.
 */
export function agentBehind(server: Pick<Server, "controlServer" | "agentBuild">, control: string): boolean {
  const agent = shortVersion(server.agentBuild?.version ?? "");
  return !server.controlServer && isRelease(control) && isRelease(agent) && releaseOrder(agent, control) < 0;
}

/**
 * Whether a server's agent runs another build than a control plane that's a development build: its
 * version is worth saying, with no Upgrade agent, as there's no release to upgrade to.
 */
export function agentDiffers(server: Pick<Server, "controlServer" | "agentBuild">, control: string): boolean {
  const agent = server.agentBuild?.version ?? "";
  return (
    !server.controlServer && control !== "" && !isRelease(control) && agent !== "" && shortVersion(agent) !== control
  );
}

/** Whether a server's agent is behind the control plane, by its ID, as the fleet says. */
export function useAgentBehind(): (serverId: string) => boolean {
  const control = useControlVersion();
  const fleet = useFleet();
  const servers = fleet.status === "connecting" ? [] : fleet.servers;
  return (serverId) => {
    const server = servers.find((s) => s.id === serverId);
    return server !== undefined && agentBehind(server, control);
  };
}

/** The servers of a list whose agent is behind the control plane, by name, with the control plane's version. */
export function useOutdatedAgents(servers: readonly Server[]): { control: string; outdated: Server[] } {
  const control = useControlVersion();
  const outdated = servers.filter((s) => agentBehind(s, control)).sort((a, b) => a.name.localeCompare(b.name));
  return { control, outdated };
}

/** A short version as a fact says it: "v0.46.2" for a release, "dev" as it is. */
export function versionWords(short: string): string {
  return /^\d/.test(short) ? `v${short}` : short;
}

/** A server's agent version, short, as a fact says it: "v0.46.2", or "" before it has said. */
export function agentVersionOf(server: Pick<Server, "agentBuild">): string {
  const version = server.agentBuild?.version ?? "";
  return version ? versionWords(shortVersion(version)) : "";
}

/** Whether the reader may plan an agent's upgrade, the fleet action every Upgrade agent opens (ADR 0094). */
export function useMayUpgradeAgents(): boolean {
  return useMay()(ChangeService.method.planAgentUpgrade, { install: true }).allowed;
}

/**
 * Upgrade agent: New fleet action with Upgrade the agent picked and these servers as its target,
 * reviewed as a plan, in place of a command to copy (#1049, B2). Only for a reader who may plan it.
 */
export function UpgradeAgentLink({
  serverIds,
  size = "sm",
  variant = "secondary",
  className,
  onClick,
}: {
  serverIds: readonly string[];
  size?: "sm" | "md";
  variant?: "primary" | "secondary" | "ghost";
  className?: string;
  onClick?: () => void;
}) {
  const { t } = useLingui();
  const may = useMayUpgradeAgents();
  if (!may || serverIds.length === 0) return null;
  return (
    <RouterButtonLink
      to="/fleet-actions"
      search={{ servers: [...serverIds].join(","), action: "upgrade" }}
      variant={variant}
      size={size}
      onClick={onClick}
      {...(className ? { className } : {})}
    >
      {serverIds.length === 1 ? t`Upgrade agent` : t`Upgrade agents`}
    </RouterButtonLink>
  );
}

/** Upgrade agent as a link in a line of text, where a button would be too much: the same fleet action. */
export function UpgradeAgentTextLink({
  serverId,
  className,
  before,
}: {
  serverId: string;
  className?: string;
  /** What goes before it in a line, such as a separator, shown only with it. */
  before?: string;
}) {
  const { t } = useLingui();
  const may = useMayUpgradeAgents();
  // Only for a reader who may plan the upgrade, as the button: for anyone else it's a dead end (#1049's review, M1).
  if (!may) return null;
  return (
    <>
      {before}
      <Link to="/fleet-actions" search={{ servers: serverId, action: "upgrade" }} {...(className ? { className } : {})}>
        {t`Upgrade agent`}
      </Link>
    </>
  );
}
