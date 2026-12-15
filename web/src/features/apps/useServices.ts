// SPDX-License-Identifier: AGPL-3.0-only

import { create } from "@bufbuild/protobuf";
import { createClient } from "@connectrpc/connect";
import { createConnectQueryKey, useQuery as useConnectQuery, useTransport } from "@connectrpc/connect-query";
import {
  CatalogService,
  ChangeState,
  DomainService,
  EventKind,
  ListServicesResponseSchema,
  ResourceService,
  type ServiceInfo,
  ServiceService,
} from "@dockwell/api";
import { type QueryClient, type QueryKey, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useMemo, useSyncExternalStore } from "react";

import { useEventsHub } from "../activity/EventsHub";
import { DEFAULT_PROJECT, projectLabel } from "../projects/summary";
import { readListPages } from "../shell/list";
import { useWebsites } from "../websites/website";
import { readHealthSoon } from "./health";

export { DEFAULT_PROJECT };

/** The most ListServices returns at once. */
const PAGE_SIZE = 1000;

/**
 * Every service, read a page at a time and kept as one list, under
 * ListServices' own query key, so a change applied in the plan sheet reads it
 * again. Each screen and the command bar share it: moving between them reads
 * nothing.
 */
export function useServices() {
  const transport = useTransport();
  return useQuery({
    queryKey: createConnectQueryKey({
      schema: ServiceService.method.listServices,
      input: {},
      transport,
      cardinality: "finite",
    }),
    queryFn: async ({ signal }) => {
      const client = createClient(ServiceService, transport);
      const all = create(ListServicesResponseSchema);
      await readListPages(
        (pageToken) => client.listServices({ pageSize: PAGE_SIZE, pageToken }, { signal }),
        (page) => {
          all.services.push(...page.services);
        },
      );
      return all;
    },
    select: selectServices,
  });
}

function selectServices(res: { services: ServiceInfo[] }): ServiceInfo[] {
  return res.services;
}

/**
 * Each service of an environment by its name, for a screen that has a name to
 * link to its page, as a database's users and neighbours are named.
 */
export function useServicesNamed(environment: string | undefined): ReadonlyMap<string, ServiceInfo> {
  const services = useServices().data;
  return useMemo(
    () =>
      new Map(
        (services ?? [])
          .filter((s) => environment !== undefined && s.resource?.scope === environment)
          .map((s) => [s.resource?.name ?? "", s] as const),
      ),
    [services, environment],
  );
}

/** What useApps gives: the apps, and how reading them goes. */
export interface Apps {
  /** The apps, or undefined until both the services and the websites are read. */
  data: ServiceInfo[] | undefined;
  isPending: boolean;
  error: Error | null;
  isFetching: boolean;
  refetch: () => unknown;
}

/**
 * The apps: every service but a website's own, which Websites shows and manages (ADR 0039).
 * The one definition the rail, Apps, the overview, a server's page, the command bar and the
 * plan sheet count and list by, so no two of them disagree on how many apps there are. It
 * gives nothing until both the services and the websites are read, so no count includes a
 * website's service for a moment, and a websites read that fails is a failure of the apps
 * too, as without it a website's own web server would read as an app.
 */
export function useApps(): Apps {
  const services = useServices();
  const sites = useWebsites();
  const data = useMemo(() => {
    if (!services.data || !sites.data) return undefined;
    const served = new Set(sites.data.map((w) => w.environmentId));
    return services.data.filter((s) => !served.has(s.resource?.scope ?? ""));
  }, [services.data, sites.data]);
  const error = services.error ?? sites.error;
  return {
    data,
    isPending: data === undefined && !error,
    error,
    isFetching: services.isFetching || sites.isFetching,
    refetch: () => {
      if (services.error || !services.data) void services.refetch();
      if (sites.error || !sites.data) void sites.refetch();
    },
  };
}

/** The service a query of ServiceService asks after, such as its revisions, or "" for one that isn't a service's own. */
function serviceAskedFor(key: QueryKey): string {
  const id = (key[1] as { input?: { id?: unknown } } | undefined)?.input?.id;
  return typeof id === "string" ? id : "";
}

/**
 * Reads the services again: their list first, and then what screens hold of
 * each service still in it, such as its revisions. One the list no longer has
 * isn't asked after again: a change just deleted it, as from its own page,
 * which shows under the plan sheet until that closes, and would only be told
 * it's gone. With no list read yet, it reads all of them.
 */
export async function readServicesAgain(queryClient: QueryClient): Promise<void> {
  const all = createConnectQueryKey({ schema: ServiceService, cardinality: undefined });
  await queryClient.invalidateQueries({ queryKey: all, predicate: (q) => serviceAskedFor(q.queryKey) === "" });
  const lists = queryClient.getQueriesData<{ services?: ServiceInfo[] }>({
    queryKey: createConnectQueryKey({ schema: ServiceService.method.listServices, cardinality: undefined }),
  });
  const read = lists.filter(([, data]) => data?.services !== undefined);
  const listed = new Set(read.flatMap(([, data]) => data?.services?.map((s) => s.id) ?? []));
  await queryClient.invalidateQueries({
    queryKey: all,
    predicate: (q) => {
      const id = serviceAskedFor(q.queryKey);
      return id !== "" && (read.length === 0 || listed.has(id));
    },
  });
}

/** How long a burst of moves waits before the list is read again, so it is read once for them. */
const SETTLE_MS = 150;

/** How soon one screen's watch takes over from the last one's, moving between two that show services, so nothing went unseen. */
const HANDOVER_MS = 1_500;

/** When a screen last stopped watching, as what it would have seen goes unseen until the next one starts. */
const lastWatched = new WeakMap<QueryClient, number>();

/**
 * Whether the cached list may be older than something it should show: nothing
 * was watching since it was read, as when a deploy finished while another
 * screen was open. The list stays "fresh" for 30 s whatever happened, and a
 * first snapshot can't say what moved, so the list is read again. Moving
 * straight between two screens that show services reads nothing.
 */
function wentUnwatched(queryClient: QueryClient, list: QueryKey): boolean {
  // Not read yet: the read on its way is as new as the snapshot.
  const read = queryClient.getQueryState(list)?.dataUpdatedAt ?? 0;
  if (read === 0) return false;
  return Date.now() - Math.max(read, lastWatched.get(queryClient) ?? 0) > HANDOVER_MS;
}

/**
 * Keeps the services up to date while a screen shows them: a change that
 * applies, or a step that ends, reads them again. It watches the timeline for
 * changes alone and reads only when one moved on, so an idle screen reads
 * nothing, and a pull's progress, which only rewrites a step's message,
 * doesn't read either. It says when the watch is reconnecting, as what is
 * shown may be a little old until it is back, and catches up when it is.
 */
export function useServicesLive(): { reconnecting: boolean } {
  const transport = useTransport();
  const queryClient = useQueryClient();
  const hub = useEventsHub();
  const reconnecting = useSyncExternalStore(
    (onChange) => hub.watch(onChange),
    () => hub.status.kind === "reconnecting",
  );
  useEffect(() => {
    const list = createConnectQueryKey({
      schema: ServiceService.method.listServices,
      input: {},
      transport,
      cardinality: "finite",
    });
    let timer: ReturnType<typeof setTimeout> | undefined;
    const read = () => {
      clearTimeout(timer);
      timer = setTimeout(() => {
        void readServicesAgain(queryClient);
        // What runs is what a change changes, and where it answers.
        readHealthSoon(queryClient);
        void queryClient.invalidateQueries({
          queryKey: createConnectQueryKey({ schema: DomainService.method.listDomains, cardinality: undefined }),
        });
      }, SETTLE_MS);
    };
    // Where each change stood when last seen: its state, and each step's.
    const seen = new Map<string, string>();
    let first = true;
    const unsubscribe = hub.subscribe((msg) => {
      let moved = false;
      for (const event of msg.events) {
        const change = event.change;
        // A plan someone is still reviewing changes nothing that runs.
        if (event.kind !== EventKind.CHANGE || !change || change.state === ChangeState.PLANNED) continue;
        const mark = `${change.state}/${change.steps.map((s) => s.state).join(",")}`;
        if (seen.get(change.id) !== mark) moved = true;
        seen.set(change.id, mark);
      }
      // A first snapshot says nothing the first read didn't, unless that read is
      // older than the watch. A later one says the stream was away, so anything
      // may have happened.
      if (msg.snapshot) {
        if (!first || wentUnwatched(queryClient, list)) read();
        first = false;
      } else if (moved) {
        read();
      }
    });
    return () => {
      unsubscribe();
      clearTimeout(timer);
      lastWatched.set(queryClient, Date.now());
    };
  }, [hub, transport, queryClient]);
  return { reconnecting };
}

/** An environment by ID: its name and what to call it. */
export interface Place {
  id: string;
  /** Where it lives: its project's ID. */
  scope: string;
  name: string;
  /** How the panel shows it: its project's name, and its own once its project has a choice. */
  label: string;
  /** Its project's name, as a request names it. */
  project: string;
  /**
   * The catalog app its project was installed as, such as "Gitea", where it was: a
   * label beside the name the person gave the install, which is its title (#796).
   */
  app: string;
  /** In the hidden default project: the one named default, or the only one there is. */
  isDefault: boolean;
  /** Protected, where a developer's change waits for an admin or the owner (ADR 0049). */
  protected: boolean;
  /** True when preview rules are enabled on this environment (ADR 0139). */
  previewsEnabled: boolean;
}

/** Where apps can live, and what to call each once there is a choice. */
export interface Places {
  environments: readonly Place[];
  /** More than one project (scope.Tree.Shown): an environment goes by its project. */
  severalProjects: boolean;
  /** A project has more than one environment (scope.Tree.Shown), so environments show. */
  showsEnvironment: boolean;
  /** Where an app goes unless someone says otherwise: the default project's first environment. */
  defaultEnvironment: Place | undefined;
  /** What to call an environment, by ID; empty until they load. */
  label(id: string): string;
  /** An environment by ID, or undefined until they load. */
  place(id: string): Place | undefined;
  /** The projects' names, as a request names them. */
  projects: readonly string[];
  /** The projects and environments are still on their way. */
  isPending: boolean;
}

/** The name of the project an install starts with (ADR 0014). */
/** The environments and projects, read once and shared with the command bar. */
export function usePlaces(): Places {
  const projectsQuery = useConnectQuery(ResourceService.method.listResources, { kind: "project" });
  const environmentsQuery = useConnectQuery(ResourceService.method.listResources, { kind: "environment" });
  // Which projects are catalog installs, so each is called what the person named it (#796).
  const installs = useConnectQuery(CatalogService.method.listCatalogInstalls, {}).data?.installs;
  const projects = projectsQuery.data?.resources;
  const environments = environmentsQuery.data?.resources;
  const isPending = projectsQuery.isPending || environmentsQuery.isPending;
  return useMemo(() => {
    const several = (projects?.length ?? 0) > 1;
    const inProject = new Map<string, number>();
    for (const env of environments ?? []) {
      const scope = env.resource?.scope ?? "";
      inProject.set(scope, (inProject.get(scope) ?? 0) + 1);
    }
    const shows = [...inProject.values()].some((count) => count > 1);
    const list: Place[] = (environments ?? []).map((env) => {
      const scope = env.resource?.scope ?? "";
      const name = env.resource?.name ?? env.id;
      const shown = env.displayName || name;
      const project = projects?.find((p) => p.id === scope);
      const projectName = project?.resource?.name ?? "";
      // An install's project shows the app's name as its display name, as the install
      // wrote it: the person's name for it is the project's own, which leads (#796).
      const install = installs?.find((i) => i.projectId === scope);
      const app = install ? project?.displayName || install.pin?.entry || "" : "";
      const shownProject = project ? projectLabel(project, Boolean(install)) : "";
      const own = (inProject.get(scope) ?? 0) > 1;
      const label = !several || !shownProject ? shown : own ? `${shownProject} / ${shown}` : shownProject;
      return {
        id: env.id,
        scope,
        name,
        label,
        project: projectName,
        app,
        isDefault: !several || projectName === DEFAULT_PROJECT,
        protected: env.protected,
        previewsEnabled: env.previewsEnabled,
      };
    });
    const byId = new Map(list.map((e) => [e.id, e]));
    return {
      environments: list,
      severalProjects: several,
      showsEnvironment: shows,
      defaultEnvironment: list.find((e) => e.isDefault) ?? list[0],
      label: (id) => byId.get(id)?.label ?? "",
      place: (id) => byId.get(id),
      projects: (projects ?? []).map((p) => p.resource?.name ?? "").filter(Boolean),
      isPending,
    };
  }, [projects, environments, installs, isPending]);
}
