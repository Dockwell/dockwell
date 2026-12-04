// SPDX-License-Identifier: AGPL-3.0-only

import { useQuery } from "@connectrpc/connect-query";
import { DomainService } from "@dockwell/api";
import { useMemo } from "react";

import { usePlaces, useServices } from "../apps/useServices";
import { useFleetView } from "../servers/useFleet";
import { useWebsites } from "../websites/website";
import type { KnownNames } from "./summaries";

/**
 * The names the panel knows, from the lists it reads anyway: the fleet's servers, the apps and databases, the
 * projects and environments, the websites and the domains. A change's title is worded in the reader's language
 * only where its names are among them, so a title someone typed stays as they typed it (#1049's re-check, N4).
 */
export function useKnownNames(): KnownNames {
  const { servers } = useFleetView();
  const services = useServices().data;
  const places = usePlaces();
  const websites = useWebsites().data;
  // The domains as a page that lists them read them last, asked for nothing more: a change names its own in its plan.
  const domains = useQuery(DomainService.method.listDomains, {}, { enabled: false }).data?.domains;
  return useMemo(() => {
    const names = new Set<string>();
    for (const s of servers ?? []) names.add(s.name);
    for (const s of services ?? []) if (s.resource?.name) names.add(s.resource.name);
    for (const p of places.projects) names.add(p);
    for (const e of places.environments) names.add(e.name);
    for (const w of websites ?? []) {
      names.add(w.name);
      names.add(w.domain);
    }
    for (const d of domains ?? []) names.add(d.name);
    names.delete("");
    return { has: (name: string) => names.has(name) };
  }, [servers, services, places, websites, domains]);
}
