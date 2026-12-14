// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient, type Transport } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DnsMovePhase,
  type DnsProviderInfo,
  DnsProviderMoveAction,
  DomainService,
  ResourceService,
  type RoutePublish,
  RouteWay,
  type TrafficAwaited,
  TrafficAwaitedReason,
  type TrafficDnsMoveBatch,
  type TrafficIngress,
  type TrafficPath,
  TrafficProblem,
} from "@dockwell/api";
import { Button, Callout, CopyButton, Icon, Panel, Sheet, type Status, StatusBadge } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { type MouseEvent, useId, useMemo, useRef, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatDateTime } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useNow } from "../../lib/time";
import { usePlaces } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { providerCardName, providerDisplayName } from "../dns/dns";
import { useDnsMoveDetail } from "../dns/moveWords";
import { UpgradeAgentLink, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { NEED } from "../servers/server";
import { ServerStateFixButton } from "../servers/serverState";
import { RefLink } from "../shell/RefLink";
import { useRefetchOnFleetChange } from "./fleetLive";
import {
  type AwaitedLook,
  dnsProviderLabel,
  shouldShowBatchNameservers,
  useAwaitedLook,
  useBatchCancelBlockedNote,
  useBatchMemberStatus,
  useBatchMoveLook,
  useIngressLook,
} from "./TrafficPath";
import "./FleetServing.css";

/** How long a Domains page's batched traffic-path read stays fresh before a manual refresh or re-entry. */
const STALE_MS = 60_000;

/** How many serving server names a domain row spells out before counting the rest. */
const NAMES_SHOWN = 3;

/** Live fleet traffic paths across the install, with error and retry state (#1049, E4). */
export interface FleetPathsState {
  paths: ReadonlyMap<string, TrafficPath>;
  moveBatches: readonly TrafficDnsMoveBatch[];
  isError: boolean;
  isFetching: boolean;
  refetch: () => void;
}

/**
 * Reads every visible fleet domain's TrafficPath in one batched RPC on mount (#1049, E4):
 * no per-domain fan-out and no background polling while Domains sits open (opening a
 * domain's Traffic path sheet polls that one domain every 15 s when live inspection is needed).
 */
export function useFleetPaths(enabled: boolean): FleetPathsState {
  const read = useQuery(
    DomainService.method.listTrafficPaths,
    {},
    {
      enabled,
      staleTime: STALE_MS,
      refetchOnWindowFocus: false,
    },
  );
  const paths = useMemo(() => {
    const map = new Map<string, TrafficPath>();
    for (const path of read.data?.paths ?? []) {
      map.set(path.domain, path);
    }
    return map;
  }, [read.data]);
  const moveBatches = read.data?.moveBatches ?? [];
  const refetch = () => void read.refetch();
  useRefetchOnFleetChange(enabled, refetch);
  return {
    paths,
    moveBatches,
    isError: enabled && read.isError,
    isFetching: read.isFetching,
    refetch,
  };
}

/** Inline error or stale notice when fleet traffic paths could not be read or refreshed. */
export function FleetServingError({
  stale,
  isFetching,
  onRetry,
}: {
  stale?: boolean | undefined;
  isFetching?: boolean | undefined;
  onRetry: () => void;
}) {
  return (
    <div className="domains-fleet-error" aria-live="polite">
      <Icon name="alert" size={14} />
      <span>
        {stale ? (
          <Trans>Could not refresh fleet traffic. These states may be out of date.</Trans>
        ) : (
          <Trans>Could not read fleet traffic.</Trans>
        )}
      </span>
      <Button
        variant="ghost"
        size="sm"
        loading={isFetching}
        onClick={(event: MouseEvent) => {
          event.stopPropagation();
          onRetry();
        }}
      >
        <Trans>Try again</Trans>
      </Button>
    </div>
  );
}

/** How traffic enters a fleet domain, in a few words. */
function useEntryWords(): (path: TrafficPath) => string {
  const { t } = useLingui();
  return (path) => {
    if (path.dnsMove) {
      if (path.dnsMove.phase === DnsMovePhase.RELEASING) {
        return t`Releasing DNS management`;
      }
      const sameKind =
        providerDisplayName(path.dnsMove.fromProviderKind) === providerDisplayName(path.dnsMove.toProviderKind);
      const toBase = providerDisplayName(path.dnsMove.toProviderKind);
      const toLabel = sameKind && path.dnsMove.toProvider ? `${toBase} (${path.dnsMove.toProvider})` : toBase;
      const batch = path.dnsMove.batch;
      if (batch) {
        const zone = batch.zone;
        if (batch.phase === DnsMovePhase.VERIFIED && batch.canFinish) {
          return t`Ready to switch zone ${zone} to ${toLabel}`;
        }
        return t`Moving zone ${zone} to ${toLabel}`;
      }
      if (path.dnsMove.phase === DnsMovePhase.VERIFIED && path.dnsMove.canFinish) {
        return t`Ready to switch to ${toLabel}`;
      }
      return t`Moving to ${toLabel}`;
    }
    if (path.cloudEntry) {
      return path.cloudEntry.floatingIp ? t`Hetzner floating IP` : t`Hetzner load balancer`;
    }
    const entry = path.entry;
    if (!entry) return "";
    if (entry.tunnel) return t`Through a tunnel`;
    if (entry.records.length > 0) {
      const base = entry.proxied
        ? t`Cloudflare, proxied`
        : entry.providerKind === "hetzner"
          ? t`Hetzner DNS`
          : t`Direct DNS`;
      const withdrawn = entry.records.filter((r) => r.withdrawn).length;
      if (withdrawn > 0) {
        const out = plural(withdrawn, { one: "# record out", other: "# records out" });
        return `${base} · ${out}`;
      }
      return base;
    }
    if (entry.pointAt.length > 0) return t`Manual DNS`;
    return "";
  };
}

/**
 * Returns the connected DNS providers eligible for projectId that are tied for
 * the most-specific zone covering domain, or an empty array when zero or one
 * eligible provider covers it (M2, C10).
 */
export function tiedFleetProviders(
  providers: readonly DnsProviderInfo[],
  domain: string,
  projectId?: string,
): DnsProviderInfo[] {
  const low = domain.trim().toLowerCase().replace(/\.$/, "");
  if (!low) return [];
  // When any provider carries project-reach metadata (admin unscoped list),
  // filter to providers serving projectId so out-of-project providers never
  // create a false tie or get offered to the user (C10).
  const hasScope = Boolean(projectId) && providers.some((p) => p.everyProject || p.projects.length > 0);
  const eligible =
    hasScope && projectId ? providers.filter((p) => p.everyProject || p.projects.includes(projectId)) : providers;
  let bestZone = "";
  let best: DnsProviderInfo[] = [];
  for (const p of eligible) {
    for (const raw of p.zones) {
      const z = raw.trim().toLowerCase().replace(/\.$/, "");
      if (low !== z && !low.endsWith(`.${z}`)) continue;
      if (z.length > bestZone.length) {
        bestZone = z;
        best = [p];
      } else if (z === bestZone && !best.some((x) => x.name === p.name)) {
        best.push(p);
      }
    }
  }
  return best.length > 1 ? best : [];
}

const ENVIRONMENT_PAGE_SIZE = 200;

/** Raised when a route's project scope cannot be resolved before querying DNS providers (D9). */
export class FleetProjectScopeError extends Error {
  constructor() {
    super("Couldn't find the route's project");
    this.name = "FleetProjectScopeError";
  }
}

/**
 * Resolves the route's project-scoped DNS provider candidates before deciding
 * whether to show the fleet provider picker or open the plan directly (C10, D9).
 * Paginates environments to find the route's project scope if places hasn't
 * loaded yet, and raises a retryable lookup failure when scope is missing
 * instead of falling back to unscoped providers.
 */
export interface FleetProviderResolution {
  tied: DnsProviderInfo[];
  delegatedProvider?: string | undefined;
}

export async function resolveFleetProviderCandidates(
  transport: Transport,
  domain: string,
  envScope: string,
  knownProjectId: string,
): Promise<FleetProviderResolution> {
  let projectId = knownProjectId;
  if (!projectId && envScope) {
    const client = createClient(ResourceService, transport);
    let pageToken = "";
    const seen = new Set<string>();
    for (;;) {
      const res = await client.listResources({
        kind: "environment",
        pageSize: ENVIRONMENT_PAGE_SIZE,
        ...(pageToken ? { pageToken } : {}),
      });
      const env = res.resources.find((r) => r.id === envScope);
      if (env?.resource?.scope) {
        projectId = env.resource.scope;
        break;
      }
      const next = res.nextPageToken;
      if (!next || seen.has(next)) break;
      seen.add(next);
      pageToken = next;
    }
  }
  if (!projectId) {
    throw new FleetProjectScopeError();
  }
  const listed = await createClient(DomainService, transport).listDnsProviders({ projectId, domain });
  if (listed.delegatedProvider) {
    return { tied: [], delegatedProvider: listed.delegatedProvider };
  }
  return { tied: tiedFleetProviders(listed.providers, domain, projectId) };
}

/**
 * Picks which DNS provider should manage a fleet domain's records when two or
 * more connected providers hold the same zone (M2), or offers retry if the
 * project-scoped provider lookup failed (D9).
 */
export function FleetProviderPickerSheet({
  domain,
  providers,
  error,
  retrying,
  onPick,
  onRetry,
  onClose,
}: {
  domain: string;
  providers: readonly DnsProviderInfo[];
  error?: unknown;
  retrying?: boolean | undefined;
  onPick: (providerName: string) => void;
  onRetry?: (() => void) | undefined;
  onClose: () => void;
}) {
  const { t } = useLingui();
  return (
    <Sheet
      open
      onClose={onClose}
      title={t`Choose DNS provider`}
      footer={
        <Button variant="secondary" onClick={onClose}>
          <Trans>Cancel</Trans>
        </Button>
      }
    >
      <div className="dns-sheet">
        {error !== undefined ? (
          <Callout
            tone="critical"
            actions={
              onRetry ? (
                <Button variant="secondary" size="sm" onClick={onRetry} disabled={retrying}>
                  <Trans>Try again</Trans>
                </Button>
              ) : undefined
            }
          >
            {error instanceof FleetProjectScopeError
              ? t`Couldn't determine which project owns ${domain}. Try again.`
              : t`Couldn't check which DNS providers serve ${domain}: ${sentence(error)}`}
          </Callout>
        ) : (
          <>
            <p className="dns-sheet-said">
              {t`More than one DNS provider holds ${domain}. Pick which provider should manage its fleet DNS records.`}
            </p>
            <fieldset className="fleet-provider-picks" aria-label={t`DNS provider`}>
              {providers.map((p) => (
                <Button key={p.name} variant="secondary" className="fleet-provider-pick" onClick={() => onPick(p.name)}>
                  <span>{t`Use ${providerCardName(p.provider)}`}</span>{" "}
                  <span className="fleet-provider-name">({p.name})</span>
                </Button>
              ))}
            </fieldset>
          </>
        )}
      </div>
    </Sheet>
  );
}

/**
 * How one fleet domain is served, shown directly on its Domains row (#1049, E4):
 * which ingress servers are taking traffic, how traffic enters, any down, waiting,
 * awaited or local-fallback servers with their buttons, and a direct Traffic path trigger.
 */
export function FleetServingRow({
  path,
  environmentId,
  routePublish,
  onTraffic,
}: {
  path: TrafficPath;
  environmentId?: string | undefined;
  routePublish?: RoutePublish | undefined;
  providers?: readonly DnsProviderInfo[];
  onTraffic: (domain: string) => void;
}) {
  const { t } = useLingui();
  const entryWords = useEntryWords();
  const lookOf = useIngressLook();
  const awaitedLookOf = useAwaitedLook();
  const mayUpdate = useMayUpgradeAgents();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const envScope = environmentId || path.environmentId;
  const places = usePlaces();
  const projectId = envScope ? (places.place(envScope)?.scope ?? "") : "";
  const mayFleet = useMay()(DomainService.method.planFleetDomain, envScope ? { environment: envScope } : undefined);
  const sheet = useChangeSheet();
  const transport = useTransport();
  const [providerPick, setProviderPick] = useState<{ providers: DnsProviderInfo[]; error?: unknown }>();
  const [checkingProviders, setCheckingProviders] = useState(false);
  const checkSeq = useRef(0);

  const ingress = path.ingress;
  const awaiting = path.awaiting;
  const noIngress = ingress.length === 0 && awaiting.length === 0;
  const fixedIntent =
    Boolean(path.entry?.provider) || Boolean(routePublish?.provider) || routePublish?.way === RouteWay.FRONT;
  const openFleetPlan = (dnsProvider?: string) => {
    sheet.open({
      kind: "plan",
      make: () =>
        createClient(DomainService, transport).planFleetDomain({
          domain: path.domain,
          fleet: true,
          ...(dnsProvider ? { dnsProvider } : {}),
        }),
    });
  };
  const planMesh = (event: MouseEvent) => {
    event.stopPropagation();
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });
  };
  const checkAndPlanFleet = () => {
    if (fixedIntent) {
      openFleetPlan();
      return;
    }
    const seq = ++checkSeq.current;
    setCheckingProviders(true);
    void resolveFleetProviderCandidates(transport, path.domain, envScope, projectId)
      .then(({ tied, delegatedProvider }) => {
        if (checkSeq.current !== seq) return;
        setCheckingProviders(false);
        if (tied.length > 1) {
          setProviderPick({ providers: tied });
          return;
        }
        setProviderPick(undefined);
        openFleetPlan(delegatedProvider);
      })
      .catch((err: unknown) => {
        if (checkSeq.current !== seq) return;
        setCheckingProviders(false);
        setProviderPick({ providers: [], error: err });
      });
  };
  const planFleet = (event: MouseEvent) => {
    event.stopPropagation();
    if (checkingProviders) return;
    checkAndPlanFleet();
  };

  const ingressLooks = ingress.map((i) => ({ ingress: i, look: lookOf(i) }));
  const serving = ingressLooks.filter(({ look }) => look.serving).map(({ ingress: i }) => i);
  const remotesClosed = ingressLooks.filter(
    ({ ingress: i, look }) => look.serving && i.problem === TrafficProblem.REMOTES_CLOSED,
  );
  const notServing = ingressLooks.filter(({ look }) => !look.serving);
  const awaitingLooks = awaiting.map((a) => ({ awaited: a, look: awaitedLookOf(a, path.domain) }));
  const meshOff = !path.mesh && ingress.length > 0;
  const entry = entryWords(path);

  const summaryStatus: Status = noIngress
    ? "stopped"
    : ingress.length > 0 && serving.length === 0
      ? "down"
      : notServing.length > 0 || remotesClosed.length > 0 || awaiting.length > 0 || meshOff
        ? "degraded"
        : "healthy";

  const summaryLabel = noIngress
    ? t`No ingress server`
    : ingress.length === 0
      ? plural(awaiting.length, { one: "# server waiting", other: "# servers waiting" })
      : t`${serving.length} of ${ingress.length} serving`;

  const shownServing = serving.slice(0, NAMES_SHOWN);
  const extraServing = serving.length - shownServing.length;
  const serverIssueCount = notServing.length + remotesClosed.length + awaitingLooks.length;
  const issueStatuses = [
    ...notServing.map(({ look }) => look.status),
    ...remotesClosed.map(({ look }) => look.status),
    ...awaitingLooks.map(({ look }) => look.status),
  ];
  const worstIssueStatus = issueStatuses.reduce<Status>(
    (worst, s) => (NEED[s] < NEED[worst] ? s : worst),
    issueStatuses[0] ?? "degraded",
  );
  const showMeshOff = meshOff && !awaiting.some((a) => a.reason === TrafficAwaitedReason.MESH_OFF);
  const collapseIssues = serverIssueCount > 1;
  const [issuesOpen, setIssuesOpen] = useState(false);
  const issuesId = useId();
  const showServerIssues = serverIssueCount > 0 && (!collapseIssues || issuesOpen);

  if (path.oneServer) {
    if (!entry) return null;
    return (
      <div className="domains-fleet">
        <div className="domains-fleet-meta">
          <span className="domains-fleet-entry">{entry}</span>
          <span className="domains-fleet-sep" aria-hidden="true">
            ·
          </span>
          <button
            type="button"
            className="domains-fleet-link"
            onClick={(event) => {
              event.stopPropagation();
              onTraffic(path.domain);
            }}
          >
            <Trans>Traffic path</Trans>
          </button>
        </div>
      </div>
    );
  }

  return (
    <div className="domains-fleet">
      <div className="domains-fleet-line">
        {providerPick ? (
          <FleetProviderPickerSheet
            domain={path.domain}
            providers={providerPick.providers}
            error={providerPick.error}
            retrying={checkingProviders}
            onPick={(providerName) => {
              setProviderPick(undefined);
              openFleetPlan(providerName);
            }}
            onRetry={checkAndPlanFleet}
            onClose={() => {
              checkSeq.current++;
              setCheckingProviders(false);
              setProviderPick(undefined);
            }}
          />
        ) : null}
        <StatusBadge status={summaryStatus} label={summaryLabel} labelIsState />
        {noIngress && mayFleet.allowed ? (
          <Button variant="secondary" size="sm" onClick={planFleet} disabled={checkingProviders}>
            <Trans>Serve from every server</Trans>
          </Button>
        ) : null}
        {shownServing.length > 0 ? (
          <span className="domains-fleet-servers">
            {shownServing.map((s, i) => (
              <span key={s.serverId} className="domains-fleet-server">
                <code>
                  <RefLink kind="server" id={s.serverId} look="plain">
                    {s.serverName}
                  </RefLink>
                </code>
                {i < shownServing.length - 1 ? (
                  <span className="domains-fleet-comma" aria-hidden="true">
                    ,
                  </span>
                ) : null}
              </span>
            ))}
            {extraServing > 0 ? ` ${t`+${extraServing} more`}` : null}
          </span>
        ) : null}
      </div>
      <div className="domains-fleet-meta">
        {entry ? (
          <>
            <span className="domains-fleet-entry">{entry}</span>
            <span className="domains-fleet-sep" aria-hidden="true">
              ·
            </span>
          </>
        ) : null}
        <button
          type="button"
          className="domains-fleet-link"
          onClick={(event) => {
            event.stopPropagation();
            onTraffic(path.domain);
          }}
        >
          <Trans>Traffic path</Trans>
        </button>
      </div>
      {collapseIssues ? (
        <button
          type="button"
          className="domains-fleet-toggle"
          aria-expanded={issuesOpen}
          aria-controls={issuesOpen ? issuesId : undefined}
          onClick={(event) => {
            event.stopPropagation();
            setIssuesOpen((open) => !open);
          }}
        >
          <Icon name={issuesOpen ? "chevron-down" : "chevron-right"} size={12} />
          <StatusBadge
            status={worstIssueStatus}
            label={plural(serverIssueCount, { one: "# server needs attention", other: "# servers need attention" })}
            labelIsState
          />
        </button>
      ) : null}
      {showServerIssues ? (
        <ul
          id={issuesId}
          className="domains-fleet-issues"
          aria-label={t`Servers that need attention for ${path.domain}`}
        >
          {notServing.map(({ ingress: i, look }) => (
            <IngressIssue key={i.serverId} ingress={i} look={look} mayUpdate={mayUpdate} />
          ))}
          {remotesClosed.map(({ ingress: i, look }) => (
            <li key={`rc-${i.serverId}`} className="domains-fleet-issue">
              <StatusBadge
                status={look.status}
                label={
                  <code>
                    <RefLink kind="server" id={i.serverId} look="plain">
                      {i.serverName}
                    </RefLink>
                  </code>
                }
              />
              {look.reason ? <span className="domains-fleet-reason">{look.reason}</span> : null}
            </li>
          ))}
          {awaitingLooks.map(({ awaited: a, look }) => (
            <AwaitedIssue
              key={`await-${a.serverId}`}
              awaited={a}
              look={look}
              mayUpdate={mayUpdate}
              mayMesh={mayMesh.allowed}
              onPlanMesh={planMesh}
            />
          ))}
        </ul>
      ) : null}
      {showMeshOff ? (
        <div className="domains-fleet-issue">
          <StatusBadge status="degraded" label={t`Private network off`} labelIsState />
          <span className="domains-fleet-reason">
            <Trans>Each server sends to its own replicas</Trans>
          </span>
          {mayMesh.allowed ? (
            <Button variant="secondary" size="sm" onClick={planMesh}>
              <Trans>Set up private network</Trans>
            </Button>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

function IngressIssue({
  ingress,
  look,
  mayUpdate,
}: {
  ingress: TrafficIngress;
  look: ReturnType<ReturnType<typeof useIngressLook>>;
  mayUpdate: boolean;
}) {
  return (
    <li className="domains-fleet-issue">
      <StatusBadge
        status={look.status}
        label={
          <code>
            <RefLink kind="server" id={ingress.serverId} look="plain">
              {ingress.serverName}
            </RefLink>
          </code>
        }
      />
      {look.reason ? <span className="domains-fleet-reason">{look.reason}</span> : null}
      {look.oldAgent && mayUpdate ? (
        <UpgradeAgentLink serverIds={[ingress.serverId]} />
      ) : look.fix ? (
        <ServerStateFixButton state={look} size="sm" />
      ) : null}
    </li>
  );
}

function AwaitedIssue({
  awaited,
  look,
  mayUpdate,
  mayMesh,
  onPlanMesh,
}: {
  awaited: TrafficAwaited;
  look: AwaitedLook;
  mayUpdate: boolean;
  mayMesh: boolean;
  onPlanMesh: (event: MouseEvent) => void;
}) {
  return (
    <li className="domains-fleet-issue">
      <StatusBadge
        status={look.status}
        label={
          <code>
            <RefLink kind="server" id={awaited.serverId} look="plain">
              {awaited.serverName}
            </RefLink>
          </code>
        }
      />
      <span className="domains-fleet-reason">{look.reason}</span>
      {look.oldAgent && mayUpdate ? (
        <UpgradeAgentLink serverIds={[awaited.serverId]} />
      ) : look.meshOff && mayMesh ? (
        <Button variant="secondary" size="sm" onClick={onPlanMesh}>
          <Trans>Set up private network</Trans>
        </Button>
      ) : look.fix ? (
        <ServerStateFixButton state={look} size="sm" />
      ) : null}
    </li>
  );
}

/** One server's aggregate standing across every fleet domain in the install, for the side Ingress panel. */
interface IngressSummary {
  serverId: string;
  serverName: string;
  serving: number;
  total: number;
  status: Status;
  note: string;
  oldAgent: boolean;
  meshOff: boolean;
  fix?: ReturnType<ReturnType<typeof useIngressLook>>["fix"];
}

/**
 * The fleet Ingress panel beside the Domains list (as Domains-Fleet.dc.html has it):
 * every ingress server across all fleet domains in the install, whether it's serving,
 * down, waiting or on a local fallback, with its action. Shown only when fleet domains are present.
 */
export function FleetIngressPanel({
  fleetPaths,
  hasFleetDomains = true,
}: {
  fleetPaths: FleetPathsState;
  hasFleetDomains?: boolean | undefined;
}) {
  const { t } = useLingui();
  const lookOf = useIngressLook();
  const awaitedLookOf = useAwaitedLook();
  const mayUpdate = useMayUpgradeAgents();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();

  const { paths, isError, isFetching, refetch } = fleetPaths;
  const fleetOnlyPaths = [...paths.values()].filter((p) => !p.oneServer);
  if (!hasFleetDomains && fleetOnlyPaths.length === 0) return null;
  if (fleetOnlyPaths.length === 0 && !isError) return null;

  if (fleetOnlyPaths.length === 0 && isError) {
    return (
      <Panel className="domains-ingress" title={t`Ingress`}>
        <FleetServingError isFetching={isFetching} onRetry={refetch} />
      </Panel>
    );
  }

  const byServer = new Map<string, IngressSummary>();
  const ensure = (id: string, name: string): IngressSummary => {
    let row = byServer.get(id);
    if (!row) {
      row = {
        serverId: id,
        serverName: name,
        serving: 0,
        total: 0,
        status: "healthy",
        note: "",
        oldAgent: false,
        meshOff: false,
      };
      byServer.set(id, row);
    }
    return row;
  };

  for (const path of fleetOnlyPaths) {
    const seenInPath = new Set<string>();
    for (const ing of path.ingress) {
      const row = ensure(ing.serverId, ing.serverName);
      seenInPath.add(ing.serverId);
      row.total++;
      const look = lookOf(ing);
      if (look.serving) row.serving++;
      if (NEED[look.status] < NEED[row.status]) {
        row.status = look.status;
        row.note = look.reason;
      } else if (!row.note && look.reason) {
        row.note = look.reason;
      }
      row.oldAgent ||= look.oldAgent;
      if (look.fix && !row.fix) row.fix = look.fix;
    }
    for (const awaited of path.awaiting) {
      const row = ensure(awaited.serverId, awaited.serverName);
      const wasEmpty = row.total === 0;
      if (!seenInPath.has(awaited.serverId)) {
        seenInPath.add(awaited.serverId);
        row.total++;
      }
      const look = awaitedLookOf(awaited);
      if (NEED[look.status] < NEED[row.status] || wasEmpty) {
        row.status = look.status;
        if (!row.note) row.note = look.reason;
      }
      row.oldAgent ||= look.oldAgent;
      row.meshOff ||= look.meshOff;
      if (look.fix && !row.fix) row.fix = look.fix;
    }
  }

  const rows = [...byServer.values()].sort(
    (a, b) => NEED[a.status] - NEED[b.status] || a.serverName.localeCompare(b.serverName),
  );
  if (rows.length === 0) return null;

  // A server counts as serving whenever it serves at least one fleet domain (including on REMOTES_CLOSED),
  // while healthy counts servers with no problem at all (0 <= healthy <= serving <= total, never contradictory; F15).
  const serving = rows.filter((r) => r.serving > 0).length;
  const healthy = rows.filter((r) => r.status === "healthy").length;
  const problems = rows.filter((r) => r.status !== "healthy").length;
  const panelStatus: Status = problems === 0 ? "healthy" : serving === 0 ? "down" : "degraded";

  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });

  return (
    <Panel
      className="domains-ingress"
      title={t`Ingress`}
      actions={
        <span className="domains-ingress-summary">
          <StatusBadge status={panelStatus} label={t`${serving} of ${rows.length} serving`} labelIsState />
          {serving > 0 && healthy < serving ? (
            <>
              <span className="domains-ingress-sep" aria-hidden="true">
                ·
              </span>
              <span className="domains-ingress-healthy">{t`${healthy} healthy`}</span>
            </>
          ) : null}
        </span>
      }
    >
      {isError ? <FleetServingError stale isFetching={isFetching} onRetry={refetch} /> : null}
      <ul className="domains-ingress-list">
        {rows.map((r) => (
          <li key={r.serverId} className="domains-ingress-row">
            <div className="domains-ingress-head">
              <StatusBadge
                status={r.status}
                label={
                  <code className="domains-ingress-name">
                    <RefLink kind="server" id={r.serverId} look="plain">
                      {r.serverName}
                    </RefLink>
                  </code>
                }
              />
              {r.total > 0 ? (
                <span className="domains-ingress-count">
                  {t({ message: `${r.serving} of ${r.total}`, context: "fleet domains served" })}
                </span>
              ) : null}
            </div>
            {r.note ? <span className="domains-ingress-note">{r.note}</span> : null}
            {r.oldAgent && mayUpdate ? (
              <div className="domains-ingress-act">
                <UpgradeAgentLink serverIds={[r.serverId]} />
              </div>
            ) : r.meshOff && mayMesh.allowed ? (
              <div className="domains-ingress-act">
                <Button variant="secondary" size="sm" onClick={planMesh}>
                  <Trans>Set up private network</Trans>
                </Button>
              </div>
            ) : r.fix ? (
              <div className="domains-ingress-act">
                <ServerStateFixButton state={r} size="sm" />
              </div>
            ) : null}
          </li>
        ))}
      </ul>
    </Panel>
  );
}

/**
 * Active zone-wide DNS provider move batches shown once on the Domains page
 * with all visible member domains and one set of copyable nameservers
 * (ADR 0138, section 8, part c).
 */
export function ZoneMoveBatchesPanel({
  batches,
  onTraffic,
  onRefresh,
}: {
  batches: readonly TrafficDnsMoveBatch[];
  onTraffic: (domain: string) => void;
  onRefresh: () => void;
}) {
  if (batches.length === 0) return null;
  return (
    <div className="domains-move-batches">
      {batches.map((batch) => (
        <ZoneMoveBatchCard key={batch.id} batch={batch} onTraffic={onTraffic} onRefresh={onRefresh} />
      ))}
    </div>
  );
}

function ZoneMoveBatchCard({
  batch,
  onTraffic,
  onRefresh,
}: {
  batch: TrafficDnsMoveBatch;
  onTraffic: (domain: string) => void;
  onRefresh: () => void;
}) {
  const { t, i18n } = useLingui();
  const transport = useTransport();
  const domainClient = useMemo(() => createClient(DomainService, transport), [transport]);
  const changeSheet = useChangeSheet();
  const isInstallAdmin = useMay()(ChangeService.method.proposeChange, { install: true }).allowed;
  const now = useNow(60_000);
  const batchMoveLook = useBatchMoveLook();
  const batchMemberStatus = useBatchMemberStatus();
  const batchCancelBlockedNote = useBatchCancelBlockedNote();
  const dnsMoveDetail = useDnsMoveDetail();
  const [checking, setChecking] = useState(false);

  const sameKind = providerDisplayName(batch.fromProviderKind) === providerDisplayName(batch.toProviderKind);
  const fromLabel = dnsProviderLabel(batch.fromProviderKind, batch.fromProvider, sameKind);
  const toLabel = dnsProviderLabel(batch.toProviderKind, batch.toProvider, sameKind);
  const zone = batch.zone;
  const hiddenCount = batch.hiddenMembers;
  const look = batchMoveLook(batch, toLabel, now);
  const anchorDomain = batch.members[0]?.domain ?? "";
  const unjoinedTotal = batch.unjoinedDomains.length + batch.hiddenUnjoined;
  const showNameservers = shouldShowBatchNameservers(batch);
  const finishAt =
    batch.phase === DnsMovePhase.FINISHING && batch.finishReadyAt
      ? formatDateTime(timestampDate(batch.finishReadyAt), i18n.locale)
      : undefined;
  const detailText = dnsMoveDetail(
    batch.blockingDomain || zone,
    {
      detailCode: batch.detailCode,
      detailNameserver: batch.detailNameserver,
      detailRecordType: batch.detailRecordType,
      detailAddress: batch.detailAddress,
    },
    fromLabel,
    toLabel,
    zone,
    zone,
  );
  const cancelReason = batchCancelBlockedNote(batch, fromLabel, toLabel, now);

  const planBatch = (action: DnsProviderMoveAction, releaseWithoutDelete = false) => {
    if (!anchorDomain) return;
    changeSheet.open({
      kind: "plan",
      make: () =>
        domainClient.planDnsProviderMove({
          domain: anchorDomain,
          action,
          zoneBatch: true,
          batchId: batch.id,
          ...(releaseWithoutDelete ? { releaseWithoutDelete: true } : {}),
        }),
      onClose: onRefresh,
    });
  };
  const checkAgain = async () => {
    if (!anchorDomain) return;
    setChecking(true);
    try {
      await domainClient.getTrafficPath({ domain: anchorDomain, checkDnsMove: true });
      onRefresh();
    } finally {
      setChecking(false);
    }
  };

  const title = batch.phase === DnsMovePhase.RELEASING ? t`Releasing ${zone} DNS` : t`Moving ${zone} to ${toLabel}`;

  return (
    <Panel
      className="domains-move-batch"
      title={title}
      actions={<StatusBadge status={look.status} label={look.label} />}
    >
      <div className="domains-batch-body">
        <ul className="domains-batch-members" aria-label={t`Domains in ${zone} move`}>
          {batch.members.map((member) => {
            const mStatus = batchMemberStatus(member);
            return (
              <li key={member.domain} className="domains-batch-member">
                <button type="button" className="domains-batch-member-link" onClick={() => onTraffic(member.domain)}>
                  <code>{member.domain}</code>
                </button>
                <StatusBadge status={mStatus.status} label={mStatus.label} />
              </li>
            );
          })}
          {hiddenCount > 0 ? (
            <li className="domains-batch-meta">
              {plural(hiddenCount, {
                one: "+# domain in another project",
                other: "+# domains in other projects",
              })}
            </li>
          ) : null}
        </ul>
        {showNameservers ? (
          <div className="domains-batch-ns">
            <p className="domains-batch-meta">
              <Trans>Set these nameservers for {zone} at your registrar</Trans>
            </p>
            <ul className="domains-batch-ns-list" aria-label={t`Destination nameservers`}>
              {batch.expectedNameservers.map((ns) => (
                <li key={ns}>
                  <code>{ns}</code>
                </li>
              ))}
            </ul>
            <div className="domains-batch-actions">
              <CopyButton
                text={batch.expectedNameservers.join("\n")}
                label={t`Copy nameservers`}
                copiedLabel={t`Nameservers copied`}
                size="sm"
              />
            </div>
          </div>
        ) : null}
        {finishAt ? (
          <p className="domains-batch-meta">
            <Trans>Finish is available after {finishAt}.</Trans>
          </p>
        ) : null}
        {detailText ? <p className="domains-batch-meta">{detailText}</p> : null}
        {cancelReason ? <p className="domains-batch-meta">{cancelReason}</p> : null}
        {unjoinedTotal > 0 ? (
          <p className="domains-batch-meta">
            {plural(unjoinedTotal, {
              one: `# more domain in ${zone} is still on ${fromLabel}.`,
              other: `# more domains in ${zone} are still on ${fromLabel}.`,
            })}
          </p>
        ) : null}
        {!batch.canAct ? (
          <p className="domains-batch-meta">
            <Trans>Ask an install admin or someone with access to every project in {zone} to act on this move.</Trans>
          </p>
        ) : null}
        {anchorDomain ? (
          <div className="domains-batch-actions">
            {(batch.toUnreadable || batch.fromUnreadable) && isInstallAdmin ? (
              <RouterButtonLink to="/settings/integrations" hash="integrations-dns" variant="secondary" size="sm">
                <Trans>Open DNS connections</Trans>
              </RouterButtonLink>
            ) : null}
            {unjoinedTotal > 0 && batch.canAct ? (
              <Button variant="secondary" size="sm" onClick={() => planBatch(DnsProviderMoveAction.JOIN_BATCH)}>
                {plural(unjoinedTotal, { one: "Add # domain to move", other: "Add # domains to move" })}
              </Button>
            ) : null}
            {isInstallAdmin ? (
              <Button variant="secondary" size="sm" loading={checking} onClick={() => void checkAgain()}>
                <Trans>Check again</Trans>
              </Button>
            ) : null}
            {batch.canDisableDnssec && isInstallAdmin ? (
              <Button variant="secondary" size="sm" onClick={() => planBatch(DnsProviderMoveAction.DISABLE_DNSSEC)}>
                <Trans>Turn off DNSSEC</Trans>
              </Button>
            ) : null}
            {batch.canFinish && batch.canAct && (!batch.fromUnreadable || isInstallAdmin) ? (
              <Button
                variant="primary"
                size="sm"
                onClick={() => planBatch(DnsProviderMoveAction.FINISH, batch.fromUnreadable)}
              >
                {batch.fromUnreadable ? <Trans>Finish and release old records</Trans> : <Trans>Finish move</Trans>}
              </Button>
            ) : null}
            {batch.canCancel && batch.canAct && (!batch.toUnreadable || isInstallAdmin) ? (
              <Button
                variant="ghost"
                size="sm"
                onClick={() => planBatch(DnsProviderMoveAction.CANCEL, batch.toUnreadable)}
              >
                {batch.toUnreadable ? <Trans>Cancel and release new records</Trans> : <Trans>Cancel move</Trans>}
              </Button>
            ) : null}
            {isInstallAdmin ? (
              <Button variant="ghost" size="sm" onClick={() => planBatch(DnsProviderMoveAction.RELEASE)}>
                <Trans>Release DNS management</Trans>
              </Button>
            ) : null}
          </div>
        ) : null}
      </div>
    </Panel>
  );
}
