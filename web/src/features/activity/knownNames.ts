// SPDX-License-Identifier: AGPL-3.0-only

import { createConnectQueryKey, useQuery as useConnectQuery, useTransport } from "@connectrpc/connect-query";
import {
  DomainService,
  type ListServicesResponse,
  ResourceService,
  ServiceService,
  WebsiteService,
} from "@dockwell/api";
import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useMemo, useSyncExternalStore } from "react";

import { useSharedFleetView } from "../servers/useFleet";
import type { KnownNames } from "./summaries";

/**
 * The names the panel knows, from the lists it has already read: the fleet's servers, the apps and databases, the
 * projects and environments, the websites and the domains. A change's title is worded in the reader's language only
 * where its names are among them, so a title someone typed stays as they typed it (#1049's re-check, N4).
 *
 * It asks for nothing. Each list is read from what a page that shows it left in the cache, and the fleet from the
 * shell's shared view, so a plan sheet or a timeline adds no request of its own; a change names its own in its plan.
 */
export function useKnownNames(): KnownNames {
  const transport = useTransport();
  const client = useQueryClient();
  const servers = useSharedFleetView()?.servers;
  // The apps list is read in pages by useServices's own function, so it is watched in the cache rather than through
  // an observer of its own, which would bring a query function of its own to that list.
  const servicesKey = useMemo(
    () =>
      createConnectQueryKey({
        schema: ServiceService.method.listServices,
        input: {},
        transport,
        cardinality: "finite",
      }),
    [transport],
  );
  const services = useSyncExternalStore(
    useCallback((onChange) => client.getQueryCache().subscribe(onChange), [client]),
    () => client.getQueryData<ListServicesResponse>(servicesKey),
  )?.services;
  const projects = useConnectQuery(ResourceService.method.listResources, { kind: "project" }, { enabled: false }).data
    ?.resources;
  const environments = useConnectQuery(
    ResourceService.method.listResources,
    { kind: "environment" },
    { enabled: false },
  ).data?.resources;
  const websites = useConnectQuery(WebsiteService.method.listWebsites, {}, { enabled: false }).data?.websites;
  const domains = useConnectQuery(DomainService.method.listDomains, {}, { enabled: false }).data?.domains;
  const providers = useConnectQuery(DomainService.method.listDnsProviders, {}, { enabled: false }).data?.providers;
  return useMemo(() => {
    const names = new Set<string>();
    for (const s of servers ?? []) names.add(s.name);
    for (const s of services ?? []) if (s.resource?.name) names.add(s.resource.name);
    for (const r of [...(projects ?? []), ...(environments ?? [])]) names.add(r.resource?.name ?? "");
    for (const w of websites ?? []) {
      names.add(w.name);
      names.add(w.domain);
    }
    for (const d of domains ?? []) names.add(d.name);
    for (const p of providers ?? []) {
      for (const z of p.zones) names.add(z);
    }
    names.delete("");
    return { has: (name: string) => names.has(name) };
  }, [servers, services, projects, environments, websites, domains, providers]);
}
