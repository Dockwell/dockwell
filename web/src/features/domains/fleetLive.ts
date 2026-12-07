// SPDX-License-Identifier: AGPL-3.0-only

import type { Domain, Server } from "@dockwell/api";
import { useEffect, useRef } from "react";

import { serverStateKind } from "../servers/serverState";
import { useFleetView } from "../servers/useFleet";

/**
 * How a domain's serving servers are summarized in both Domains ("Where") and the app page ("DomainFacts") (#1049, N2):
 * - Single-server install: nothing to choose, so "none".
 * - Fleet domain with every fleet server in domain.servers: "every" ("Every server").
 * - Otherwise, up to 3 server names ("named"), or "N of M servers" ("count") past 3.
 */
export type DomainPlacement =
  | { kind: "none" }
  | { kind: "every" }
  | { kind: "count"; serving: number; total: number }
  | { kind: "named"; names: string };

export function domainPlacement(
  domain: Pick<Domain, "fleet" | "servers">,
  fleetServers: readonly Pick<Server, "id">[] | undefined,
): DomainPlacement {
  if (!fleetServers || fleetServers.length <= 1) return { kind: "none" };
  const placedIds = new Set(domain.servers.map((s) => s.serverId));
  if (domain.fleet && fleetServers.every((s) => placedIds.has(s.id))) {
    return { kind: "every" };
  }
  if (domain.servers.length === 0) return { kind: "none" };
  if (domain.servers.length > 3) {
    return { kind: "count", serving: domain.servers.length, total: fleetServers.length };
  }
  return { kind: "named", names: domain.servers.map((s) => s.serverName).join(", ") };
}

/**
 * Returns a predicate saying whether a server is live according to the panel's live
 * WatchServers stream (true when unknown so unloaded watch state never hides rows).
 */
export function useLiveServerCheck(): (serverId: string) => boolean {
  const { servers } = useFleetView();
  return (serverId: string) => {
    const known = servers?.find((s) => s.id === serverId);
    return !known || serverStateKind(known.connection) === "live";
  };
}

/**
 * Schedules a single debounced refetch when any fleet server's connection state changes
 * in WatchServers (going down, coming back, joining, or leaving), keeping summary views
 * accurate without periodic polling (#1049, N1).
 */
export function useRefetchOnFleetChange(enabled: boolean, refetch: () => void, delayMs = 300): void {
  const { servers } = useFleetView();
  const signature = servers
    ? [...servers]
        .sort((a, b) => a.id.localeCompare(b.id))
        .map((s) => `${s.id}:${serverStateKind(s.connection)}`)
        .join(",")
    : undefined;
  const lastRef = useRef<string | undefined>(undefined);
  const refetchRef = useRef(refetch);
  refetchRef.current = refetch;

  useEffect(() => {
    if (!enabled || signature === undefined) return;
    if (lastRef.current === undefined) {
      lastRef.current = signature;
      return;
    }
    if (lastRef.current === signature) return;
    lastRef.current = signature;
    const timer = window.setTimeout(() => {
      refetchRef.current();
    }, delayMs);
    return () => window.clearTimeout(timer);
  }, [enabled, signature, delayMs]);
}
