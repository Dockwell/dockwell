// SPDX-License-Identifier: AGPL-3.0-only

/** The CPU architectures Dockwell's agent runs on (ADR 0102). */
export const ARCHITECTURES = ["amd64", "arm64"] as const;

/** A server as the fleet has it, for what its agent says of its CPU. */
interface Reported {
  architecture?: string | undefined;
}

/** A server as the fleet has it, with its name for messages about which servers fit. */
export interface NamedServer extends Reported {
  name: string;
}

/** Whether an app is limited to fewer architectures than Dockwell's agent runs on (ADR 0102). */
export function isLimited(runsOn: readonly string[]): boolean {
  return runsOn.length > 0 && ARCHITECTURES.some((arch) => !runsOn.includes(arch));
}

/** The architectures an app runs on: both when its catalog leaves the list empty (ADR 0102). */
export function runsOnArchitectures(runsOn: readonly string[]): readonly string[] {
  return isLimited(runsOn) ? runsOn : ARCHITECTURES;
}

/**
 * Why an app that runs on the architectures given can't go on a server, or undefined
 * where it can: "unknown" for a server that hasn't said its architecture yet, or the
 * server's own architecture where it isn't one of them. An app that names none runs
 * anywhere (ADR 0102). The control plane refuses the same; this only says it first.
 */
export function unfitOn(runsOn: readonly string[], server: Reported): string | undefined {
  if (runsOn.length === 0) return undefined;
  const arch = server.architecture ?? "";
  if (arch === "") return "unknown";
  return runsOn.includes(arch) ? undefined : arch;
}

/**
 * How a limited app fits the fleet's servers, derived from unfitOn (ADR 0102):
 * - "all": every server has reported its architecture and every one fits.
 * - "some": at least one server has reported another architecture, and another fits or hasn't reported yet.
 * - "none": every server has reported its architecture and none fits.
 */
export interface FleetFit {
  kind: "all" | "some" | "none";
  /** Servers that can run the app. */
  fit: readonly NamedServer[];
  /** Servers that reported an architecture the app doesn't run on. */
  unfit: readonly NamedServer[];
  /** Distinct architectures reported by unfit servers, in the order seen. */
  unfitArchitectures: readonly string[];
  /** Servers that haven't reported an architecture yet. */
  unreported: readonly NamedServer[];
}

/**
 * How an app's architectures fit the fleet, or undefined when the app runs on both,
 * the servers aren't loaded or are empty, or no server is known unfit while some
 * haven't reported yet.
 */
export function fleetFit(runsOn: readonly string[], servers: readonly NamedServer[] | undefined): FleetFit | undefined {
  if (!isLimited(runsOn) || !servers || servers.length === 0) return undefined;
  const fit: NamedServer[] = [];
  const unfit: NamedServer[] = [];
  const unreported: NamedServer[] = [];
  const seen = new Set<string>();
  for (const server of servers) {
    const why = unfitOn(runsOn, server);
    if (why === undefined) {
      fit.push(server);
    } else if (why === "unknown") {
      unreported.push(server);
    } else {
      unfit.push(server);
      seen.add(why);
    }
  }
  if (unfit.length === 0) {
    if (unreported.length > 0) return undefined;
    return { kind: "all", fit, unfit, unfitArchitectures: [], unreported };
  }
  const kind: FleetFit["kind"] = fit.length === 0 && unreported.length === 0 ? "none" : "some";
  return { kind, fit, unfit, unfitArchitectures: [...seen], unreported };
}

/** What can't go on a server, and why, of apps that run on the architectures given, or undefined where all can. */
export interface Unfit {
  /** The first app that can't, by its name. */
  app: string;
  /** Its architectures, joined, such as "amd64". */
  runsOn: string;
  /** Why, as unfitOn says. */
  why: string;
}

/** The first of the apps given that can't go on a server, and why (#771). */
export function appsUnfitOn(
  apps: readonly { name: string; architectures: readonly string[] }[],
  server: Reported,
): Unfit | undefined {
  for (const app of apps) {
    const why = unfitOn(app.architectures, server);
    if (why !== undefined) return { app: app.name, runsOn: app.architectures.join(" or "), why };
  }
  return undefined;
}
