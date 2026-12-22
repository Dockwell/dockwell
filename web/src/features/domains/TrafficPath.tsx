// SPDX-License-Identifier: AGPL-3.0-only
import { create } from "@bufbuild/protobuf";
import { timestampDate } from "@bufbuild/protobuf/wkt";
import { ConnectError, createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  Connection,
  DnsMoveDetailCode,
  DnsMovePhase,
  type DnsProviderInfo,
  DnsProviderMoveAction,
  type DnsZoneBatchPreview,
  DomainService,
  DomainTakeOverSchema,
  HealthState,
  type TrafficPath as Path,
  type TakeOver,
  TakeOverSchema,
  type TrafficAwaited,
  TrafficAwaitedReason,
  TrafficBalancing,
  type TrafficCertificateRenewal,
  type TrafficDnsMove,
  type TrafficDnsMoveGap,
  TrafficDnsMoveGap_Side,
  type TrafficDnsMoveRenewal,
  TrafficDnsMoveRenewal_Reason,
  type TrafficEntry,
  type TrafficIngress,
  TrafficProblem,
  type TrafficReplica,
  type TrafficRoute,
  type WebsiteInfo,
} from "@dockwell/api";
import { Button, Callout, CopyButton, Glyph, Loading, Sheet, type Status, StatusBadge } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type ReactNode, useState } from "react";
import { reasonOf, sentence } from "../../lib/errors";
import { formatDateTime } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useNow } from "../../lib/time";
import { useKnownNames } from "../activity/knownNames";
import { type KnownNames, summaryInWords } from "../activity/summaries";
import { AddDomainSheet } from "../apps/AddDomainSheet";
import { environmentOf } from "../apps/app";
import { usePlaces, useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { fleetGapWords } from "../changes/fleetGapWords";
import { isGuardedKind, providerCardName, providerDisplayName } from "../dns/dns";
import { GuardedIssues, ProviderRestoreHold } from "../dns/GuardedDns";
import { useDnsMoveDetail } from "../dns/moveWords";
import { UpgradeAgentLink, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { FleetEntrySheet, useHetznerOptions } from "../servers/ProvisionServer";
import { type ServerStateFix, ServerStateFixButton, serverStateKind, useServerState } from "../servers/serverState";
import { useFleetView } from "../servers/useFleet";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import { useWebsites } from "../websites/website";
import { useLiveServerCheck } from "./fleetLive";
import { LinkHoldAction, LinkHoldReason, LinkHoldState } from "./LinkHold";
import { OwnerDns } from "./OwnerDns";
import { ReservedIP } from "./ReservedIP";
import {
  ReplicaActionButton,
  ServerProblemActions,
  type ServerWide,
  sameServerWide,
  serverWideOf,
  useReplicaProblem,
  useServerProblem,
} from "./replicaProblem";
import { TraceRequest } from "./TraceRequest";
import {
  shouldShowBatchNameservers,
  useBatchCancelBlockedNote,
  useBatchMemberStatus,
  useBatchMoveLook,
  useFormatWaitSpan,
  ZoneMoveBatchBody,
} from "./ZoneMoveBatchBody";
import "./TrafficPath.css";

export { shouldShowBatchNameservers, useBatchCancelBlockedNote, useBatchMemberStatus, useBatchMoveLook };

/** How often the path is read again while it's open: shares and health move. */
const REFRESH_MS = 5_000;

/** A share of requests, as people read it. */
export function percent(share: number): string {
  return `${Math.round(share * 100)}%`;
}

export function replicaStatus(h: HealthState): Status {
  switch (h) {
    case HealthState.HEALTHY:
    case HealthState.NO_CHECK:
      return "healthy";
    case HealthState.STARTING:
      return "deploying";
    case HealthState.UNHEALTHY:
      return "degraded";
    case HealthState.NOT_RUNNING:
      return "stopped";
    default:
      return "unknown";
  }
}

/**
 * Whether at least one ingress server on path can actually route requests to replica r (#1049, H4; #1106):
 * either r's own server is a healthy live ingress for this domain, or the private network reaches r,
 * some healthy live ingress isn't on REMOTES_CLOSED, and r has no fleet address problem or outdated agent.
 */
export function replicaCanTakeTraffic(
  path: Pick<Path, "mesh" | "ingress">,
  r: TrafficReplica,
  isLive: (serverId: string) => boolean,
): boolean {
  // A replica held out as its link to a database on another server fails takes no new request (ADR 0134).
  if (r.draining || r.linkHold?.passedOver || replicaStatus(r.health) !== "healthy" || !isLive(r.serverId))
    return false;
  const liveIngress = (i: TrafficIngress) =>
    i.healthy &&
    isLive(i.serverId) &&
    i.problem !== TrafficProblem.OFFLINE &&
    i.problem !== TrafficProblem.WAITING_AGENT;
  if (path.ingress.some((i) => i.serverId === r.serverId && liveIngress(i))) return true;
  if (!path.mesh || !r.reachable || r.fleetAddressProblem || r.agentOutdated) return false;
  return path.ingress.some(
    (i) => i.serverId !== r.serverId && liveIngress(i) && i.problem !== TrafficProblem.REMOTES_CLOSED,
  );
}

/** A bar as wide as a share, which the number beside it says for screen readers. */
export function Share({ share }: { share: number }) {
  return (
    <span className="traffic-share" aria-hidden="true">
      <span className="traffic-share-fill" style={{ width: percent(share) }} />
    </span>
  );
}

function zoneCoversDomain(zone: string, domain: string): boolean {
  const z = zone.trim().toLowerCase().replace(/\.$/, "");
  const d = domain.trim().toLowerCase().replace(/\.$/, "");
  return Boolean(z && d) && (d === z || d.endsWith(`.${z}`));
}

export function dnsProviderLabel(kind: string, name: string, showName: boolean): string {
  const base = providerDisplayName(kind);
  return showName && name ? `${base} (${name})` : base;
}

export interface DnsMoveActions {
  moveTargets: readonly DnsProviderInfo[];
  mayMoveDns: boolean;
  mayForceCheck?: boolean | undefined;
  checkingMove: boolean;
  onStart: (providerName: string, options?: { zoneBatch?: boolean }) => void;
  onPickTarget: (options?: { zoneBatch?: boolean }) => void;
  onCheckMove: () => void;
  onCancel: (releaseWithoutDelete: boolean) => void;
  onFinish: (releaseWithoutDelete: boolean) => void;
  onDisableDnssec?: () => void;
  onReleaseDns?: () => void;
  onRenewThrough?: (providerName: string) => void;
  onJoinBatch?: (batchId: string) => void;
  onSelectDomain?: (domain: string) => void;
  zoneBatchPreview?: DnsZoneBatchPreview | undefined;
}

/**
 * The traffic path of a domain served from every server (ADR 0120): the records
 * clients find it by, each ingress server with its health and share of requests,
 * the routes, and the replicas behind them. It's shown only for a fleet domain, so
 * a single server shows nothing new.
 */
export function TrafficPathSheet({
  domain,
  onClose,
  onSelectDomain,
}: {
  domain: string;
  onClose: () => void;
  onSelectDomain?: ((domain: string) => void) | undefined;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const [localDomain, setLocalDomain] = useState<{ prop: string; current: string }>();
  const activeDomain = onSelectDomain ? domain : localDomain?.prop === domain ? localDomain.current : domain;
  const selectDomain = (next: string) => {
    if (onSelectDomain) onSelectDomain(next);
    else setLocalDomain({ prop: domain, current: next });
  };
  const read = useQuery(DomainService.method.getTrafficPath, { domain: activeDomain }, { refetchInterval: REFRESH_MS });
  const path = read.data?.path;
  const zoneBatchPreview = read.data?.zoneBatchPreview;
  const batch = path?.dnsMove?.batch;
  const places = usePlaces();
  const projectId = path?.environmentId ? (places.place(path.environmentId)?.scope ?? "") : "";
  const may = useMay()(ChangeService.method.planFleetEntry, { install: true });
  const isInstallAdmin = useMay()(ChangeService.method.proposeChange, { install: true }).allowed;
  const mayMoveDns = useMay()(
    DomainService.method.planDnsProviderMove,
    path?.environmentId ? { environment: path.environmentId } : undefined,
  ).allowed;
  const mayClearCustomCert = useMay()(
    DomainService.method.setCustomCertificate,
    projectId ? { project: projectId } : undefined,
  ).allowed;
  const guarded = isGuardedKind(path?.entry?.providerKind);
  const canQueryMoveTargets = Boolean(
    !guarded &&
      mayMoveDns &&
      projectId &&
      path &&
      !path.dnsMove &&
      !path.pendingCloudEntry &&
      path.entry &&
      !path.entry.tunnel &&
      path.entry.provider &&
      !zoneBatchPreview?.activeBatchId,
  );
  const providersQuery = useQuery(
    DomainService.method.listDnsProviders,
    { projectId },
    { enabled: canQueryMoveTargets, staleTime: 30_000 },
  );
  const moveTargets = (providersQuery.data?.providers ?? []).filter(
    (p) =>
      !isGuardedKind(p.provider) &&
      p.name !== path?.entry?.provider &&
      p.zones.some((z) => zoneCoversDomain(z, path?.domain ?? activeDomain)),
  );
  const options = useHetznerOptions();
  const client = createClient(ChangeService, transport);
  const domainClient = createClient(DomainService, transport);
  const changeSheet = useChangeSheet();
  const [choosing, setChoosing] = useState(false);
  const [pickingMove, setPickingMove] = useState<false | { zoneBatch: boolean }>(false);
  const [checkingMove, setCheckingMove] = useState(false);
  const refresh = () => void read.refetch();

  const buildFixRefusal = (
    providerName: string,
    onRetryTakeOver: (problemDomain: string, takesOver: TakeOver[]) => void,
  ) => {
    return (err: unknown) => {
      const why = reasonOf(err);
      const meta = ConnectError.from(err).metadata;
      const domain = meta.get("Dockwell-Domain") || activeDomain;
      if (why === "dns_move_untrusted_cert") {
        const incomplete = meta.get("Dockwell-Cert-Incomplete") === "true";
        const message = incomplete
          ? t`${domain}'s certificate at its server isn't trusted by browsers, so visitors who reach it there after it leaves Cloudflare's proxy would get a certificate error. Upload it with its intermediate certificates, remove the custom certificate so Dockwell gets one, or move it to another Cloudflare connection and keep the proxy.`
          : t`${domain}'s certificate at its server isn't trusted by browsers, so visitors who reach it there after it leaves Cloudflare's proxy would get a certificate error. Remove the custom certificate so Dockwell gets one, or move it to another Cloudflare connection and keep the proxy.`;
        const action =
          mayClearCustomCert && (domain === activeDomain || isInstallAdmin) ? (
            <Button
              variant="secondary"
              size="sm"
              onClick={() =>
                changeSheet.open({
                  kind: "plan",
                  make: () => domainClient.setCustomCertificate({ domain, clear: true }),
                  onClose: refresh,
                })
              }
            >
              <Trans>Use automatic certificate</Trans>
            </Button>
          ) : undefined;
        return { message, action };
      }
      if (why === "dns_move_cert_not_ready") {
        const failed = meta.get("Dockwell-Cert-Failed") === "true";
        const message = failed
          ? t`${domain}'s automatic certificate failed to issue. Fix the certificate error on Domains before leaving Cloudflare's proxy.`
          : t`Waiting for ${domain}'s automatic certificate to be issued. Start the move once it's ready.`;
        return { message };
      }
      if (why !== "dns_move_destination_conflict") return undefined;
      const toKind = meta.get("Dockwell-To-Provider-Kind") ?? "";
      const toProv = meta.get("Dockwell-To-Provider") || providerName;
      const toName = toKind ? providerDisplayName(toKind) : toProv;
      const raw = meta.get("Dockwell-Conflict-Records") ?? "";
      let recs: Array<{ id: string; type: string; content: string; proxied?: boolean }> = [];
      if (raw) {
        try {
          const parsed = JSON.parse(raw) as Array<{ id: string; type: string; content: string; proxied?: boolean }>;
          if (Array.isArray(parsed)) recs = parsed;
        } catch {
          recs = [];
        }
      }
      const summary = recs
        .map((r) => `${r.type} ${r.content}${r.proxied ? ` (${t`proxied`})` : ""}`.trim())
        .filter(Boolean)
        .join(", ");
      const message = summary
        ? t`${domain} already has conflicting DNS records at ${toName} (${summary}). Starting the move without replacing them would serve the wrong address when delegation switches. An admin can take over and replace them, or remove them at ${toName} first.`
        : t`${domain} already has conflicting DNS records at ${toName}. Starting the move without replacing them would serve the wrong address when delegation switches. An admin can take over and replace them, or remove them at ${toName} first.`;
      const action =
        isInstallAdmin && recs.length > 0 ? (
          <Button
            variant="secondary"
            size="sm"
            onClick={() =>
              onRetryTakeOver(
                domain,
                recs.map((r) => create(TakeOverSchema, { recordId: r.id })),
              )
            }
          >
            <Trans>Take over and replace</Trans>
          </Button>
        ) : undefined;
      return { message, action };
    };
  };

  const toDomainTakesOver = (map: Record<string, TakeOver[]>) =>
    Object.entries(map).map(([d, list]) => create(DomainTakeOverSchema, { domain: d, takesOver: list }));

  const startMove = (
    providerName: string,
    opts?: { zoneBatch?: boolean; takesOver?: TakeOver[]; domainTakesOver?: Record<string, TakeOver[]> },
  ) => {
    setPickingMove(false);
    const zoneBatch = Boolean(opts?.zoneBatch);
    const domainTakesOver = opts?.domainTakesOver ?? {};
    const takesOver = opts?.takesOver;
    changeSheet.open({
      kind: "plan",
      make: () =>
        domainClient.planDnsProviderMove({
          domain: activeDomain,
          action: DnsProviderMoveAction.START,
          dnsProvider: providerName,
          ...(zoneBatch ? { zoneBatch: true } : {}),
          ...(zoneBatch && Object.keys(domainTakesOver).length > 0
            ? { domainTakesOver: toDomainTakesOver(domainTakesOver) }
            : takesOver && takesOver.length > 0
              ? { takesOver }
              : {}),
        }),
      fixRefusal: buildFixRefusal(providerName, (targetDomain, list) => {
        if (zoneBatch) {
          startMove(providerName, { zoneBatch: true, domainTakesOver: { ...domainTakesOver, [targetDomain]: list } });
        } else {
          startMove(providerName, { takesOver: list });
        }
      }),
      onClose: refresh,
    });
  };
  const joinBatch = (batchId: string, domainTakesOver: Record<string, TakeOver[]> = {}) => {
    const targetProvider = batch?.toProvider || zoneBatchPreview?.activeToProvider || "";
    changeSheet.open({
      kind: "plan",
      make: () =>
        domainClient.planDnsProviderMove({
          domain: activeDomain,
          action: DnsProviderMoveAction.JOIN_BATCH,
          zoneBatch: true,
          batchId,
          ...(Object.keys(domainTakesOver).length > 0 ? { domainTakesOver: toDomainTakesOver(domainTakesOver) } : {}),
        }),
      fixRefusal: buildFixRefusal(targetProvider, (targetDomain, list) =>
        joinBatch(batchId, { ...domainTakesOver, [targetDomain]: list }),
      ),
      onClose: refresh,
    });
  };
  const checkMove = async () => {
    setCheckingMove(true);
    try {
      await domainClient.getTrafficPath({ domain: activeDomain, checkDnsMove: true });
      await read.refetch();
    } finally {
      setCheckingMove(false);
    }
  };
  const batchArgs = batch ? { zoneBatch: true, batchId: batch.id } : {};
  const cancelMove = (releaseWithoutDelete: boolean) => {
    changeSheet.open({
      kind: "plan",
      make: () =>
        domainClient.planDnsProviderMove({
          domain: activeDomain,
          action: DnsProviderMoveAction.CANCEL,
          releaseWithoutDelete,
          ...batchArgs,
        }),
      onClose: refresh,
    });
  };
  const finishMove = (releaseWithoutDelete: boolean) => {
    changeSheet.open({
      kind: "plan",
      make: () =>
        domainClient.planDnsProviderMove({
          domain: activeDomain,
          action: DnsProviderMoveAction.FINISH,
          releaseWithoutDelete,
          ...batchArgs,
        }),
      onClose: refresh,
    });
  };
  if (choosing)
    return (
      <FleetEntrySheet
        domain={activeDomain}
        ingressIds={path?.ingress.map((server) => server.serverId) ?? []}
        close={() => setChoosing(false)}
        refresh={refresh}
      />
    );
  if (pickingMove) {
    const sameKind = moveTargets.some(
      (a, idx) => moveTargets.findIndex((b) => (b.provider || "cloudflare") === (a.provider || "cloudflare")) !== idx,
    );
    const pickerZoneBatch = pickingMove.zoneBatch;
    return (
      <Sheet
        open
        onClose={() => setPickingMove(false)}
        title={pickerZoneBatch ? t`Move zone DNS provider` : t`Move DNS provider`}
        subtitle={pickerZoneBatch && zoneBatchPreview?.zone ? zoneBatchPreview.zone : activeDomain}
        footer={
          <Button variant="ghost" onClick={() => setPickingMove(false)}>
            <Trans>Cancel</Trans>
          </Button>
        }
      >
        <div className="traffic-move-picker">
          {moveTargets.map((provider) => {
            const label = sameKind
              ? `${providerCardName(provider.provider)} (${provider.name})`
              : providerCardName(provider.provider);
            return (
              <Button
                key={provider.name}
                variant="secondary"
                className="traffic-move-option"
                onClick={() => startMove(provider.name, { zoneBatch: pickerZoneBatch })}
              >
                <span className="traffic-move-option-name">{label}</span>
                {!sameKind && provider.name ? <span className="traffic-meta">{provider.name}</span> : null}
              </Button>
            );
          })}
        </div>
      </Sheet>
    );
  }
  // A Hetzner Cloud entry spreads a fleet domain's traffic; one server has none to spread.
  const pendingNeedsRemovalReview = Boolean(
    path?.pendingCloudEntry && (path.pendingCloudEntry.removalPending || path.pendingCloudEntry.cleanupNeeded),
  );
  const pendingSettingUp = Boolean(path?.pendingCloudEntry && !pendingNeedsRemovalReview);
  const entryAction =
    path &&
    !path.ownerDns &&
    !guarded &&
    !path.oneServer &&
    may.allowed &&
    options.data?.connected &&
    (path.cloudEntry ?? path.pendingCloudEntry)?.provider !== "digitalocean" &&
    !path.dnsMove &&
    !pendingSettingUp ? (
      path.cloudEntry || path.pendingCloudEntry ? (
        <Button
          size="sm"
          onClick={() =>
            changeSheet.open({
              kind: "plan",
              make: () => client.planFleetEntry({ domain: activeDomain, remove: true }),
              onClose: refresh,
            })
          }
        >
          {path.pendingCloudEntry ? <Trans>Review entry removal</Trans> : <Trans>Remove Hetzner entry</Trans>}
        </Button>
      ) : (
        <Button size="sm" onClick={() => setChoosing(true)}>
          <Trans>Choose Hetzner entry</Trans>
        </Button>
      )
    ) : undefined;
  const dnsMoveActions: DnsMoveActions = {
    moveTargets,
    mayMoveDns,
    mayForceCheck: isInstallAdmin,
    checkingMove,
    onStart: (providerName, opts) => startMove(providerName, opts),
    onPickTarget: (opts) => setPickingMove({ zoneBatch: Boolean(opts?.zoneBatch) }),
    onCheckMove: () => void checkMove(),
    onCancel: cancelMove,
    onFinish: finishMove,
    onReleaseDns: () =>
      changeSheet.open({
        kind: "plan",
        make: () =>
          domainClient.planDnsProviderMove({
            domain: activeDomain,
            action: DnsProviderMoveAction.RELEASE,
          }),
        onClose: refresh,
      }),
    onDisableDnssec: () =>
      changeSheet.open({
        kind: "plan",
        make: () =>
          domainClient.planDnsProviderMove({
            domain: activeDomain,
            action: DnsProviderMoveAction.DISABLE_DNSSEC,
            ...batchArgs,
          }),
        onClose: refresh,
      }),
    onRenewThrough: (providerName: string) =>
      changeSheet.open({
        kind: "plan",
        make: () =>
          domainClient.planDnsProviderMove({
            domain: activeDomain,
            action: DnsProviderMoveAction.MOVE_CERTIFICATE_PROOF,
            dnsProvider: providerName,
          }),
        onClose: refresh,
      }),
    onJoinBatch: (batchId: string) => joinBatch(batchId),
    onSelectDomain: selectDomain,
    zoneBatchPreview,
  };
  return (
    <Sheet
      open
      onClose={onClose}
      title={t`Traffic path`}
      subtitle={activeDomain}
      width={920}
      className="traffic-sheet"
      footer={entryAction}
    >
      {path ? (
        <>
          <ProviderRestoreHold held={path.dnsWorkHeld} refresh={refresh} />
          {guarded && path.entry ? (
            <GuardedIssues entry={path.entry} domain={activeDomain} refresh={refresh} canCheck={mayMoveDns} />
          ) : null}
          <TrafficPathView path={path} refresh={refresh} dnsMoveActions={guarded ? undefined : dnsMoveActions} />
          <TraceRequest key={activeDomain} domain={activeDomain} />
        </>
      ) : read.error ? (
        <Callout
          tone="critical"
          title={t`Can't read the traffic path`}
          actions={
            <Button onClick={() => void read.refetch()} loading={read.isFetching}>
              <Trans>Try again</Trans>
            </Button>
          }
        >
          {sentence(read.error)}
        </Callout>
      ) : (
        <Loading label={t`Reading the traffic path`} />
      )}
    </Sheet>
  );
}

export function TrafficPathView({
  path,
  dnsMoveActions,
  refresh,
}: {
  path: Path;
  refresh?: (() => void) | undefined;
  dnsMoveActions?: DnsMoveActions | undefined;
}) {
  const { t } = useLingui();
  const entry = path.entry;
  const isLive = useLiveServerCheck();
  const ingressLookOf = useIngressLook();
  const serving = path.ingress.filter((i) => ingressLookOf(i).serving).length;
  const taking = path.replicas.filter((r) => replicaCanTakeTraffic(path, r, isLive)).length;
  const total = path.replicas.length;
  // What each replica's server says it should check: a problem's words come from the agent,
  // so the line counts them as needing attention, not as one known state.
  const attention = path.replicas.filter((r) => r.fleetAddressProblem).length;
  // What a server's agent says as it connects holds for every replica there: said once for the server.
  const serverWide: { serverId: string; serverName: string; problem: ServerWide }[] = [];
  for (const r of path.replicas) {
    const problem = serverWideOf(r);
    if (problem && !serverWide.some((w) => w.serverId === r.serverId && sameServerWide(w.problem, problem)))
      serverWide.push({ serverId: r.serverId, serverName: r.serverName, problem });
  }
  const websites = useWebsites().data;
  const services = useServices().data;
  // Resolve a route's website via its service's environment, falling back to its project name (M1).
  const websiteOfRoute = (route: TrafficRoute | undefined): WebsiteInfo | undefined => {
    if (!route || !websites) return undefined;
    const svc = route.serviceId ? services?.find((s) => s.id === route.serviceId) : undefined;
    if (svc) {
      const byEnv = websites.find((w) => w.environmentId === environmentOf(svc));
      if (byEnv) return byEnv;
    }
    return route.project ? websites.find((w) => w.name === route.project) : undefined;
  };
  // The site's own domain is already in the line, so it isn't said twice; an alias names the site (as Domains does).
  const websiteTitle = (site: WebsiteInfo) =>
    site.domain && site.domain !== path.domain ? t`Website · ${site.domain}` : t`Website`;
  // A domain whose routes reach more than one app names each app above its replicas.
  const byService: [string, TrafficReplica[]][] = [];
  for (const r of path.replicas) {
    const group = byService.find(([service]) => service === r.service);
    if (group) group[1].push(r);
    else byService.push([r.service, [r]]);
  }
  // The one server serving a non-fleet domain, bound so translators see {server}.
  const server = path.ingress[0]?.serverName ?? "";
  return (
    <div className="traffic">
      <ol className="traffic-steps">
        <li className="traffic-step" aria-labelledby="traffic-dns">
          <h3 id="traffic-dns" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              1
            </span>
            <Trans>DNS</Trans>
          </h3>
          {refresh && <ReservedIP path={path} refresh={refresh} placement="top" />}
          {path.pendingCloudEntry && path.pendingCloudEntry.provider !== "digitalocean" && (
            <Callout
              tone={path.pendingCloudEntry.cleanupNeeded ? "warning" : "info"}
              title={
                path.pendingCloudEntry.cleanupNeeded
                  ? t`Hetzner Cloud entry needs cleanup`
                  : path.pendingCloudEntry.removalPending
                    ? t`Hetzner Cloud entry is being removed`
                    : t`Hetzner Cloud entry is being set up`
              }
            >
              {path.pendingCloudEntry.cleanupNeeded ? (
                <Trans>Direct DNS carries traffic while the failed Hetzner Cloud entry waits for cleanup.</Trans>
              ) : path.pendingCloudEntry.removalPending ? (
                path.cloudEntry ? (
                  <Trans>The Hetzner Cloud entry still carries traffic until Dockwell restores direct DNS.</Trans>
                ) : (
                  <Trans>Direct DNS carries traffic while the Hetzner Cloud entry is removed.</Trans>
                )
              ) : path.cloudEntry ? (
                <Trans>Traffic is moving to the Hetzner Cloud entry.</Trans>
              ) : (
                <Trans>Direct DNS carries traffic until the Hetzner Cloud entry is ready.</Trans>
              )}
            </Callout>
          )}
          {path.ownerDns ? (
            <OwnerDns path={path} refresh={refresh} />
          ) : (
            <Entry path={path} dnsMoveActions={dnsMoveActions} />
          )}
          {refresh && <ReservedIP path={path} refresh={refresh} placement="bottom" />}
        </li>
        <li className="traffic-step" aria-labelledby="traffic-ingress">
          <h3 id="traffic-ingress" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              2
            </span>
            <Trans>Ingress</Trans>
          </h3>
          <RefusedChange path={path} />
          <p className="traffic-step-sub">
            {path.oneServer ? (
              server ? (
                <Trans comment="Shown in Traffic path for a domain served from one server; {server} is the server's name.">
                  Served from {server}
                </Trans>
              ) : (
                <Trans>Served from one server</Trans>
              )
            ) : (
              <Trans>
                {serving} of {path.ingress.length} serving
              </Trans>
            )}
          </p>
          <ul className="traffic-list">
            {path.ingress.map((i) => (
              <IngressRow key={i.serverId} ingress={i} />
            ))}
            {path.awaiting.map((a) => (
              <AwaitedRow key={`awaited-${a.serverId}`} awaited={a} domain={path.domain} />
            ))}
          </ul>
        </li>
        <li className="traffic-step" aria-labelledby="traffic-route">
          <h3 id="traffic-route" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              3
            </span>
            <Trans>Route</Trans>
          </h3>
          <ul className="traffic-list">
            {path.routes.map((r) => {
              const site = websiteOfRoute(r);
              return (
                <li key={r.path || "/"} className="traffic-item">
                  <span className="traffic-mono">
                    {path.domain}
                    {r.path || "/"}
                  </span>
                  <span className="traffic-meta">
                    {/* The website or app, as a name in the line, which opens its page; where it is, after it. */}
                    {site ? (
                      <Link to="/websites/$websiteId" params={{ websiteId: site.id }} className="traffic-name">
                        {websiteTitle(site)}
                      </Link>
                    ) : r.serviceId ? (
                      <Link to="/apps/$serviceId" params={{ serviceId: r.serviceId }} className="traffic-name">
                        {r.service}
                      </Link>
                    ) : (
                      <span className="traffic-name">{r.service}</span>
                    )}{" "}
                    {!site && r.project ? t`in ${r.project} / ${r.environment}` : null}
                  </span>
                </li>
              );
            })}
          </ul>
        </li>
        <li className="traffic-step" aria-labelledby="traffic-replicas">
          <h3 id="traffic-replicas" className="traffic-step-title">
            <span className="traffic-step-number" aria-hidden="true">
              4
            </span>
            <Trans>Replicas</Trans>
          </h3>
          <p className="traffic-step-sub">
            {[
              t`${taking} of ${total} taking traffic`,
              !path.oneServer && attention > 0
                ? plural(attention, { one: "# needs attention", other: "# need attention" })
                : "",
            ]
              .filter(Boolean)
              .join(" · ")}
          </p>
          {!path.oneServer && serverWide.length > 0 ? (
            <ul className="traffic-list traffic-server-wide">
              {serverWide.map((w) => (
                <ServerWideRow
                  key={`${w.serverId}:${w.problem.reason}:${w.problem.conflict?.range ?? ""}:${w.problem.conflict?.name ?? ""}`}
                  {...w}
                />
              ))}
            </ul>
          ) : null}
          {byService.length > 1 ? (
            <div className="traffic-groups">
              {byService.map(([service, replicas]) => {
                const route = path.routes.find((rt) => rt.service === service);
                const site = websiteOfRoute(route);
                const heading = site ? websiteTitle(site) : service;
                return (
                  <section key={service} className="traffic-group" aria-label={heading}>
                    <h4 className="traffic-group-title">{heading}</h4>
                    <ul className="traffic-list">
                      {replicas.map((r) => (
                        <ReplicaRow
                          key={`${r.service}@${r.serverId}`}
                          path={path}
                          replica={r}
                          serviceId={site ? undefined : route?.serviceId}
                        />
                      ))}
                    </ul>
                  </section>
                );
              })}
            </div>
          ) : (
            <ul className="traffic-list traffic-replicas">
              {path.replicas.map((r) => (
                <ReplicaRow
                  key={`${r.service}@${r.serverId}`}
                  path={path}
                  replica={r}
                  serviceId={path.routes.find((route) => route.service === r.service)?.serviceId}
                />
              ))}
            </ul>
          )}
        </li>
      </ol>
      {!path.oneServer && !path.mesh ? (
        <Callout tone="info" title={t`Each server sends to its own replicas`}>
          <Trans>The private network is off, so no server reaches another's replicas.</Trans>
        </Callout>
      ) : null}
      {!path.oneServer ? (
        <dl className="traffic-facts" aria-label={t`Balancing`}>
          <div>
            <dt>
              <Trans>Method</Trans>
            </dt>
            <dd>
              {path.balancing === TrafficBalancing.STICKY ? (
                <Trans>Back to the replica that served a visitor, else the fewest connections</Trans>
              ) : (
                <Trans>The fewest connections, in the same region first</Trans>
              )}
            </dd>
          </div>
          <div>
            <dt>
              <Trans>Health check</Trans>
            </dt>
            <dd>
              <Trans>Connects every {path.probeSeconds} s</Trans>
            </dd>
          </div>
          <div>
            <dt>
              <Trans>Draining</Trans>
            </dt>
            <dd>
              <Trans>{path.drainSeconds} s before a replica stops</Trans>
            </dd>
          </div>
          {entry && !entry.tunnel && entry.records.length > 0 ? (
            <div>
              <dt>
                <Trans>TTL</Trans>
              </dt>
              <dd>{entry.proxied ? t`Cloudflare's` : t`${entry.ttl} s`}</dd>
            </div>
          ) : null}
        </dl>
      ) : null}
    </div>
  );
}

function isDelegationUnreadable(code: DnsMoveDetailCode): boolean {
  return (
    code === DnsMoveDetailCode.DELEGATION_NO_REPLY ||
    code === DnsMoveDetailCode.DELEGATION_SERVFAIL ||
    code === DnsMoveDetailCode.DELEGATION_NXDOMAIN ||
    code === DnsMoveDetailCode.DELEGATION_NO_NS ||
    code === DnsMoveDetailCode.DELEGATION_DISABLED ||
    code === DnsMoveDetailCode.PARENT_DELEGATION_UNAVAILABLE
  );
}

function useDnsMoveLook(): (move: TrafficDnsMove, toLabel: string, now: number) => { status: Status; label: string } {
  const { t, i18n } = useLingui();
  const formatWait = useFormatWaitSpan();
  return (move, toLabel, now) => {
    if (
      (move.detailCode === DnsMoveDetailCode.DNSSEC_QUIET_WAIT ||
        move.detailCode === DnsMoveDetailCode.DNSSEC_SWITCH_WAIT) &&
      move.dnssecReadyAt
    ) {
      const until = timestampDate(move.dnssecReadyAt);
      const span = formatWait(until, now);
      const at = formatDateTime(until, i18n.locale);
      const label =
        move.detailCode === DnsMoveDetailCode.DNSSEC_SWITCH_WAIT
          ? t`Cached DS records expire in ${span} · ${at}`
          : t`DNSSEC can be turned off in ${span} · ${at}`;
      return { status: "deploying", label };
    }
    switch (move.phase) {
      case DnsMovePhase.VERIFIED: {
        if (move.siblingZoneRecordsUnreadable || move.detailCode === DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE) {
          return { status: "degraded", label: t`Can't check zone records` };
        }
        if (
          move.siblingBlockedByMultiZoneCert ||
          move.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT
        ) {
          return { status: "down", label: t`Blocked by multi-zone certificate` };
        }
        if (
          !move.canFinish &&
          (move.siblingZoneDomains.length +
            move.hiddenSiblingZoneDomains +
            move.siblingCertificates.length +
            move.hiddenSiblingCertificates >
            0 ||
            move.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH ||
            move.detailCode === DnsMoveDetailCode.BATCH_WILDCARD_REQUIRES_BATCH)
        ) {
          return { status: "down", label: t`Waiting on whole-zone move` };
        }
        if (!move.canFinish && move.finishReadyAt) {
          const until = timestampDate(move.finishReadyAt);
          const span = formatWait(until, now);
          const at = formatDateTime(until, i18n.locale);
          return { status: "deploying", label: t`Ready to switch in ${span} · ${at}` };
        }
        return { status: "healthy", label: t`Ready to switch to ${toLabel}` };
      }
      case DnsMovePhase.FINISHING:
        return { status: "deploying", label: t`Finishing move to ${toLabel}` };
      case DnsMovePhase.CANCELLING:
        return { status: "deploying", label: t`Cancelling move to ${toLabel}` };
      case DnsMovePhase.RELEASING:
        return { status: "deploying", label: t`Releasing DNS management` };
      case DnsMovePhase.DELEGATED:
        return { status: "deploying", label: t`Moving to ${toLabel} · waiting for answers` };
      case DnsMovePhase.DUAL_PUBLISHED:
        if (move.detailCode === DnsMoveDetailCode.DNSSEC_UNCHECKED) {
          return { status: "degraded", label: t`Moving to ${toLabel} · can't check DNSSEC` };
        }
        if (move.dnssecActive) {
          return { status: "degraded", label: t`Moving to ${toLabel} · DNSSEC still active` };
        }
        if (move.siblingZoneRecordsUnreadable || move.detailCode === DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE) {
          return { status: "degraded", label: t`Moving to ${toLabel} · can't check zone records` };
        }
        if (
          move.siblingBlockedByMultiZoneCert ||
          move.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT
        ) {
          return { status: "degraded", label: t`Moving to ${toLabel} · blocked by multi-zone certificate` };
        }
        if (
          move.siblingZoneDomains.length +
            move.hiddenSiblingZoneDomains +
            move.siblingCertificates.length +
            move.hiddenSiblingCertificates >
            0 ||
          move.detailCode === DnsMoveDetailCode.BATCH_WILDCARD_REQUIRES_BATCH
        ) {
          return { status: "degraded", label: t`Moving to ${toLabel} · waiting to move whole zone` };
        }
        if (isDelegationUnreadable(move.detailCode)) {
          return { status: "degraded", label: t`Moving to ${toLabel} · can't read delegation` };
        }
        if (move.detailCode === DnsMoveDetailCode.DELEGATION_RETURNING) {
          return { status: "degraded", label: t`Moving to ${toLabel} · delegation returning` };
        }
        if (move.delegationSplit) {
          return { status: "degraded", label: t`Moving to ${toLabel} · delegation updating` };
        }
        if (
          move.detailCode === DnsMoveDetailCode.DELEGATION_MIXED ||
          move.detailCode === DnsMoveDetailCode.PARENT_DELEGATION_MISMATCH
        ) {
          return { status: "degraded", label: t`Moving to ${toLabel} · delegation mismatch` };
        }
        return { status: "deploying", label: t`Moving to ${toLabel} · waiting for delegation` };
      default:
        if (move.toUnreadable) {
          return { status: "degraded", label: t`Moving to ${toLabel} · destination unreadable` };
        }
        return { status: "deploying", label: t`Moving to ${toLabel} · syncing records` };
    }
  };
}

function useCancelBlockedNote(): (
  move: TrafficDnsMove,
  fromLabel: string,
  toLabel: string,
  zone: string,
  now: number,
) => string {
  const { t, i18n } = useLingui();
  const formatWait = useFormatWaitSpan();
  return (move, fromLabel, toLabel, zone, now) => {
    if (move.canCancel) return "";
    if (move.cancelBlockedCode === DnsMoveDetailCode.CANCEL_QUIET_WAIT && move.cancelReadyAt) {
      const until = timestampDate(move.cancelReadyAt);
      const span = formatWait(until, now);
      const at = formatDateTime(until, i18n.locale);
      return t`Cancel is available in ${span} (${at}), once cached ${toLabel} delegations expire.`;
    }
    if (
      move.cancelBlockedCode === DnsMoveDetailCode.DELEGATION_AT_DESTINATION &&
      (move.phase === DnsMovePhase.PLANNED ||
        move.phase === DnsMovePhase.DUAL_PUBLISHED ||
        move.phase === DnsMovePhase.CANCELLING)
    ) {
      return move.phase === DnsMovePhase.CANCELLING
        ? t`Public DNS for ${zone} points to ${toLabel}. Restore ${fromLabel}'s nameservers at your registrar to finish cancelling.`
        : t`Cancel is unavailable because public DNS for ${zone} already points at ${toLabel}.`;
    }
    if (
      (move.phase === DnsMovePhase.PLANNED ||
        move.phase === DnsMovePhase.DUAL_PUBLISHED ||
        move.phase === DnsMovePhase.CANCELLING) &&
      move.cancelBlockedCode !== DnsMoveDetailCode.UNSPECIFIED &&
      move.cancelBlockedCode !== move.detailCode
    ) {
      return t`Cancel is unavailable until public DNS for ${zone} confirms ${fromLabel} is serving.`;
    }
    return "";
  };
}

function EditedRecord({ path }: { path: Path }) {
  const [reviewing, setReviewing] = useState(false);
  const admin = useMay()(ChangeService.method.proposeChange, { install: true }).allowed;
  const route = path.routes.find((r) => !r.path) ?? path.routes[0];
  const service = useServices().data?.find((s) => s.id === route?.serviceId);
  return (
    <>
      <Trans>Changed outside Dockwell</Trans>
      {admin && service && !path.dnsWorkHeld && !isGuardedKind(path.entry?.providerKind) ? (
        <>
          {" "}
          <Button size="sm" variant="secondary" onClick={() => setReviewing(true)}>
            <Trans>Review takeover</Trans>
          </Button>
          {reviewing ? (
            <AddDomainSheet service={service} named={path.domain} onClose={() => setReviewing(false)} />
          ) : null}
        </>
      ) : null}
    </>
  );
}

function ProviderRecordList({
  path,
  entry,
  heading,
  withdrawn,
  emptyText,
  gap,
  cloudLabel,
  cloudAddresses,
}: {
  path: Path;
  entry: TrafficEntry | undefined;
  heading: ReactNode;
  withdrawn: (serverId: string, name: string) => string;
  emptyText?: ReactNode | undefined;
  /** What a nameserver of this provider failed to answer, while visitors may reach it (ADR 0138, section 8). */
  gap?: string | undefined;
  /** Localized Hetzner entry label ("Hetzner load balancer" / "Hetzner floating IP") for entry-owned addresses. */
  cloudLabel?: string | undefined;
  cloudAddresses?: string[] | undefined;
}) {
  return (
    <section className="traffic-dns-group">
      <p className="traffic-step-sub traffic-dns-group-title">{heading}</p>
      {entry && entry.records.length > 0 ? (
        <ul className="traffic-list">
          {entry.records.map((r) => {
            const meta = r.withdrawn
              ? withdrawn(r.serverId, r.serverName || r.address)
              : r.serverName || (cloudLabel && !r.serverId && cloudAddresses?.includes(r.address) ? cloudLabel : "");
            return (
              <li key={`${r.type} ${r.address}`} className="traffic-item">
                <span className={r.withdrawn ? "traffic-mono traffic-withdrawn" : "traffic-mono"}>
                  {r.type} {r.address}
                </span>
                <span className="traffic-meta">{r.externallyEdited ? <EditedRecord path={path} /> : meta}</span>
              </li>
            );
          })}
        </ul>
      ) : emptyText ? (
        <p className="traffic-meta">{emptyText}</p>
      ) : null}
      {gap ? <StatusBadge status="down" label={gap} /> : null}
    </section>
  );
}

/** What a provider's nameserver failed to answer, as a short state. */
function useGapWords(): (gap: TrafficDnsMoveGap | undefined) => string | undefined {
  const { t } = useLingui();
  return (gap) => {
    if (!gap) return undefined;
    if (gap.side === TrafficDnsMoveGap_Side.OTHER)
      return t`The nameservers the registrar names don't answer for this domain`;
    if (gap.full) return t`None of its nameservers answers for this domain`;
    const ns = gap.nameserver;
    const type = gap.recordType;
    const address = gap.address;
    const server = gap.serverName;
    switch (gap.code) {
      case DnsMoveDetailCode.AUTH_DNS_ERROR:
        return t`${ns} answers with an error`;
      case DnsMoveDetailCode.AUTH_NOT_AUTHORITATIVE:
        return t`${ns} doesn't answer authoritatively`;
      case DnsMoveDetailCode.AUTH_NO_RECORDS:
        return t`${ns} has no ${type} record for this domain`;
      case DnsMoveDetailCode.AUTH_MISSING_ADDRESS:
        return server
          ? t`${ns} doesn't answer with ${server}'s address ${address}`
          : t`${ns} doesn't answer with ${address}`;
      default:
        return t`${ns} doesn't answer`;
    }
  };
}

function Entry({ path, dnsMoveActions }: { path: Path; dnsMoveActions?: DnsMoveActions | undefined }) {
  const { t, i18n } = useLingui();
  const dnsMoveLook = useDnsMoveLook();
  const batchMoveLook = useBatchMoveLook();
  const dnsMoveDetail = useDnsMoveDetail();
  const gapWords = useGapWords();
  const cancelBlockedNote = useCancelBlockedNote();
  const now = useNow(60_000);
  const connection = useConnectionOf();
  // Why a record is out, in the word Servers has for its server: down, or waiting for its
  // agent. A connected server's is out as it doesn't serve the domain, which is unhealthy here.
  const withdrawn = (serverId: string, name: string) => {
    const state = connection(serverId);
    return state === Connection.UNREACHABLE
      ? t`Out while ${name} is down`
      : state === Connection.PENDING
        ? t`Out while ${name} is waiting for its agent`
        : t`Out while ${name} is unhealthy`;
  };
  const entry = path.entry;
  const cloud = path.cloudEntry;
  const cloudLabel =
    cloud?.provider === "digitalocean"
      ? t`DigitalOcean reserved IP`
      : cloud
        ? cloud.floatingIp
          ? t`Hetzner floating IP`
          : t`Hetzner load balancer`
        : undefined;
  const cloudSubtitle = cloud ? [cloudLabel, cloud.location, cloud.pool].filter(Boolean).join(" · ") : undefined;
  if (path.dnsMove) {
    const move = path.dnsMove;
    const batch = move.batch;
    const sameKind = providerDisplayName(move.fromProviderKind) === providerDisplayName(move.toProviderKind);
    const fromLabel = dnsProviderLabel(move.fromProviderKind, move.fromProvider, sameKind);
    const toLabel = dnsProviderLabel(move.toProviderKind, move.toProvider, sameKind);
    const fromZone = entry?.zone || move.fromZone;
    const toZone = move.destinationEntry?.zone || move.toZone;
    const otherGap = gapWords(move.gaps.find((g) => g.side === TrafficDnsMoveGap_Side.OTHER));
    const currentHeading =
      move.phase === DnsMovePhase.FINISHING ? (
        <Trans>
          Previous · {fromLabel}, zone {fromZone}
        </Trans>
      ) : entry?.proxied ? (
        <Trans>Current · {fromLabel}, proxied</Trans>
      ) : (
        <Trans>
          Current · {fromLabel}, zone {fromZone}
        </Trans>
      );
    const newHeading =
      move.phase === DnsMovePhase.CANCELLING ? (
        <Trans>
          Cleaning up · {toLabel}, zone {toZone}
        </Trans>
      ) : move.destinationEntry?.proxied ? (
        <Trans>New · {toLabel}, proxied</Trans>
      ) : (
        <Trans>
          New · {toLabel}, zone {toZone}
        </Trans>
      );

    if (batch) {
      const batchLook = batchMoveLook(batch, toLabel, now);
      const zone = batch.zone;
      const totalMembers = batch.members.length + batch.hiddenMembers;
      const countText = plural(totalMembers, { one: "# domain", other: "# domains" });
      return (
        <div className="traffic-dns-move">
          {cloudSubtitle ? <p className="traffic-step-sub">{cloudSubtitle}</p> : null}
          <p className="traffic-step-sub">
            {batch.phase === DnsMovePhase.RELEASING ? (
              <Trans>
                Releasing {zone} DNS · {countText}
              </Trans>
            ) : (
              <Trans>
                Zone move · {zone} to {toLabel} · {countText}
              </Trans>
            )}
          </p>
          <div className="traffic-dns-move-status">
            <StatusBadge status={batchLook.status} label={batchLook.label} labelIsState />
          </div>
          {otherGap ? <StatusBadge status="down" label={otherGap} /> : null}
          <ZoneMoveBatchBody
            batch={batch}
            mode="traffic"
            currentDomain={path.domain}
            isInstallAdmin={dnsMoveActions?.mayForceCheck === true}
            checking={dnsMoveActions?.checkingMove === true}
            extraOpenConnections={
              move.certificateRenewal?.reason === TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE
            }
            extraBeforeActions={
              move.certificateRenewal &&
              (!move.certificateRenewal.certificateName ||
                !batch.certificates.some((c) => c.name === move.certificateRenewal?.certificateName)) ? (
                <MoveCertificateRenewalLine
                  renewal={move.certificateRenewal}
                  toLabel={toLabel}
                  sameKind={sameKind}
                  admin={dnsMoveActions?.mayForceCheck === true}
                />
              ) : null
            }
            onSelectDomain={dnsMoveActions?.onSelectDomain}
            onJoinBatch={dnsMoveActions?.onJoinBatch ? () => dnsMoveActions.onJoinBatch?.(batch.id) : undefined}
            onCheckAgain={dnsMoveActions?.onCheckMove}
            onDisableDnssec={dnsMoveActions?.onDisableDnssec}
            onFinish={dnsMoveActions?.onFinish}
            onCancel={dnsMoveActions?.onCancel}
            onReleaseMember={dnsMoveActions?.onReleaseDns}
          />
          <div className="traffic-dns-groups">
            <ProviderRecordList
              path={path}
              entry={entry}
              heading={currentHeading}
              withdrawn={withdrawn}
              emptyText={<Trans>No managed records</Trans>}
              gap={gapWords(move.gaps.find((g) => g.side === TrafficDnsMoveGap_Side.SOURCE))}
              cloudLabel={cloudLabel}
              cloudAddresses={cloud?.addresses}
            />
            <ProviderRecordList
              path={path}
              entry={move.destinationEntry}
              heading={newHeading}
              withdrawn={withdrawn}
              emptyText={<Trans>No live records yet</Trans>}
              gap={gapWords(move.gaps.find((g) => g.side === TrafficDnsMoveGap_Side.DESTINATION))}
              cloudLabel={cloudLabel}
              cloudAddresses={cloud?.addresses}
            />
          </div>
          {entry?.ipv6Unchecked || move.destinationEntry?.ipv6Unchecked ? (
            <p className="traffic-meta">
              <Trans>AAAA records follow the IPv4 check, as the control server has no IPv6</Trans>
            </p>
          ) : null}
        </div>
      );
    }

    const look = dnsMoveLook(move, toLabel, now);
    const finishAt =
      move.phase === DnsMovePhase.FINISHING && move.finishReadyAt
        ? formatDateTime(timestampDate(move.finishReadyAt), i18n.locale)
        : undefined;
    const standaloneZone = fromZone || toZone || path.domain;
    const siblingTotal = move.siblingZoneDomains.length + move.hiddenSiblingZoneDomains;
    const siblingVisibleList = move.siblingZoneDomains.join(", ");
    const siblingCertTotal = move.siblingCertificates.length + move.hiddenSiblingCertificates;
    const siblingCertVisibleList = move.siblingCertificates.join(", ");
    const isSiblingDetailCode =
      move.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_DOMAINS ||
      move.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_TUNNEL ||
      move.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_CLOUD_ENTRY ||
      move.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_OTHER_CONNECTION ||
      move.detailCode === DnsMoveDetailCode.BATCH_ZONE_RECORDS_UNREADABLE ||
      move.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH ||
      move.detailCode === DnsMoveDetailCode.BATCH_WILDCARD_REQUIRES_BATCH ||
      move.detailCode === DnsMoveDetailCode.BATCH_BLOCKED_BY_MULTI_ZONE_CERT;
    const standalonePostSwitch =
      move.detailCode === DnsMoveDetailCode.BATCH_UNJOINED_AFTER_SWITCH ||
      move.phase === DnsMovePhase.DELEGATED ||
      move.phase === DnsMovePhase.VERIFIED;
    const showSiblingHold = siblingTotal > 0 || siblingCertTotal > 0 || move.siblingZoneRecordsUnreadable;
    const detailText =
      isSiblingDetailCode && showSiblingHold
        ? ""
        : dnsMoveDetail(path.domain, move, fromLabel, toLabel, fromZone, toZone);
    const cancelReason = cancelBlockedNote(move, fromLabel, toLabel, toZone || fromZone || path.domain, now);
    // D7, D8, D9, A5, N8, Z5, Y1, d2: Prompt the registrar switch only once
    // every destination record is live (DUAL_PUBLISHED), DNSSEC is off,
    // destination is readable, zone receipts/certificates are readable, no
    // sibling Dockwell domains or shared wildcard certificates share the source
    // zone, and setting these nameservers at the registrar is the fix.
    const showNameservers =
      move.phase === DnsMovePhase.DUAL_PUBLISHED &&
      !move.dnssecActive &&
      !move.toUnreadable &&
      !move.siblingZoneRecordsUnreadable &&
      siblingTotal === 0 &&
      siblingCertTotal === 0 &&
      (move.detailCode === DnsMoveDetailCode.UNSPECIFIED ||
        move.detailCode === DnsMoveDetailCode.DELEGATION_OTHER ||
        move.detailCode === DnsMoveDetailCode.DELEGATION_MIXED ||
        move.detailCode === DnsMoveDetailCode.PARENT_DELEGATION_MISMATCH ||
        move.detailCode === DnsMoveDetailCode.DELEGATION_NO_NS ||
        move.detailCode === DnsMoveDetailCode.DELEGATION_NXDOMAIN) &&
      move.expectedNameservers.length > 0;
    const siblingOtherConn = move.siblingOtherConnection;
    const standaloneFromConn = move.fromProvider || fromLabel;
    const standaloneMoreActions: MenuAction[] = [];
    if (move.canCancel && dnsMoveActions?.mayMoveDns && (!move.toUnreadable || dnsMoveActions.mayForceCheck)) {
      standaloneMoreActions.push({
        id: "cancel-move",
        icon: "undo",
        danger: true,
        label: move.toUnreadable ? t`Cancel and release new records` : t`Cancel move`,
        onSelect: () => dnsMoveActions.onCancel(move.toUnreadable),
      });
    }
    if (dnsMoveActions?.mayForceCheck && dnsMoveActions.onReleaseDns) {
      standaloneMoreActions.push({
        id: "release-dns",
        icon: "x",
        danger: true,
        label: t`Release DNS management`,
        onSelect: dnsMoveActions.onReleaseDns,
      });
    }
    return (
      <div className="traffic-dns-move">
        {cloudSubtitle ? <p className="traffic-step-sub">{cloudSubtitle}</p> : null}
        <div className="traffic-dns-move-status">
          <StatusBadge status={look.status} label={look.label} />
        </div>
        {otherGap ? <StatusBadge status="down" label={otherGap} /> : null}
        {showSiblingHold ? (
          <Callout
            tone={standalonePostSwitch && !move.siblingZoneRecordsUnreadable ? "critical" : "warning"}
            className="zone-batch-hold"
          >
            <div className="zone-batch-hold-stack">
              {move.siblingZoneRecordsUnreadable ? (
                <p className="zone-batch-hold-text">
                  {t`Dockwell couldn't read DNS receipts or shared certificates for ${standaloneZone}, so nameservers are held until the zone can be checked.`}
                </p>
              ) : null}
              {siblingCertTotal > 0 ? (
                <p className="zone-batch-hold-text">
                  {move.siblingBlockedByMultiZoneCert
                    ? move.hiddenSiblingCertificates === 0 && move.siblingCertificates.length === 1
                      ? t`Shared certificate ${siblingCertVisibleList} also covers names outside ${standaloneZone}, so it can't move with ${standaloneZone} alone. Have an install admin split ${standaloneZone}'s names into their own certificate first.`
                      : plural(siblingCertTotal, {
                          one: `# shared certificate in ${standaloneZone} also covers names outside ${standaloneZone}, so it can't move with ${standaloneZone} alone. Have an install admin split ${standaloneZone}'s names into their own certificate first.`,
                          other: `# shared certificates in ${standaloneZone} also cover names outside ${standaloneZone}, so they can't move with ${standaloneZone} alone. Have an install admin split ${standaloneZone}'s names into their own certificates first.`,
                        })
                    : standalonePostSwitch
                      ? move.hiddenSiblingCertificates === 0 && move.siblingCertificates.length === 1
                        ? t`Shared certificate ${siblingCertVisibleList} is still on ${fromLabel} after ${standaloneZone} switched to ${toLabel}. Move zone ${standaloneZone} or have an install admin update the certificate before finishing.`
                        : plural(siblingCertTotal, {
                            one: `# shared certificate in ${standaloneZone} is still on ${fromLabel} after ${standaloneZone} switched to ${toLabel}. Move zone ${standaloneZone} or have an install admin update the certificate before finishing.`,
                            other: `# shared certificates in ${standaloneZone} are still on ${fromLabel} after ${standaloneZone} switched to ${toLabel}. Move zone ${standaloneZone} or have an install admin update the certificates before finishing.`,
                          })
                      : move.hiddenSiblingCertificates === 0 && move.siblingCertificates.length <= 4
                        ? t`Switching ${standaloneZone}'s nameservers outside a zone move would break renewals for shared certificate ${siblingCertVisibleList} on ${fromLabel}.`
                        : plural(siblingCertTotal, {
                            one: `Switching ${standaloneZone}'s nameservers outside a zone move would break renewals for # shared certificate still on ${fromLabel}.`,
                            other: `Switching ${standaloneZone}'s nameservers outside a zone move would break renewals for # shared certificates still on ${fromLabel}.`,
                          })}
                </p>
              ) : null}
              {siblingTotal > 0 ? (
                <p className="zone-batch-hold-text">
                  {standalonePostSwitch
                    ? move.hiddenSiblingZoneDomains === 0 && move.siblingZoneDomains.length === 1
                      ? t`${siblingVisibleList} is still on ${fromLabel} after ${standaloneZone} switched to ${toLabel}, so it doesn't resolve. Publish it through ${toLabel}, move the whole zone, or remove its route before finishing.`
                      : plural(siblingTotal, {
                          one: `# other domain in ${standaloneZone} is still on ${fromLabel} after ${standaloneZone} switched to ${toLabel}, so it doesn't resolve. Publish it through ${toLabel}, move the whole zone, or remove its route before finishing.`,
                          other: `# other domains in ${standaloneZone} are still on ${fromLabel} after ${standaloneZone} switched to ${toLabel}, so they don't resolve. Publish them through ${toLabel}, move the whole zone, or remove their routes before finishing.`,
                        })
                    : move.siblingBlockedByOtherConnection &&
                        !move.siblingBlockedByTunnel &&
                        !move.siblingBlockedByCloudEntry &&
                        move.hiddenSiblingZoneDomains === 0 &&
                        move.siblingZoneDomains.length <= 4 &&
                        siblingOtherConn
                      ? move.siblingZoneDomains.length === 1
                        ? t`${siblingVisibleList} publishes through ${siblingOtherConn}, another connection to ${standaloneZone}. Publish it through ${standaloneFromConn} to move it with the zone.`
                        : t`${siblingVisibleList} publish through ${siblingOtherConn}, another connection to ${standaloneZone}. Publish them through ${standaloneFromConn} to move them with the zone.`
                      : move.hiddenSiblingZoneDomains === 0 && move.siblingZoneDomains.length <= 4
                        ? t`Switching ${standaloneZone}'s nameservers now would take ${siblingVisibleList} offline because they are still on ${fromLabel}.`
                        : plural(siblingTotal, {
                            one: `Switching ${standaloneZone}'s nameservers now would take # other domain still on ${fromLabel} offline.`,
                            other: `Switching ${standaloneZone}'s nameservers now would take # other domains still on ${fromLabel} offline.`,
                          })}
                </p>
              ) : null}
              {move.siblingBlockedByTunnel ? (
                <p className="zone-batch-meta">
                  <Trans>
                    Move tunnel domains off the Cloudflare tunnel or remove their routes before moving the zone.
                  </Trans>
                </p>
              ) : move.siblingBlockedByCloudEntry ? (
                <p className="zone-batch-meta">
                  <Trans>
                    Wait for the Hetzner Cloud entry change on the other domain to finish, or review its cleanup in
                    Traffic path, before moving the zone.
                  </Trans>
                </p>
              ) : move.siblingBlockedByOtherConnection ? (
                <p className="zone-batch-meta">
                  <Trans>
                    Publish domains on other connections through {standaloneFromConn} before moving the zone.
                  </Trans>
                </p>
              ) : !move.canStartZoneBatch &&
                (siblingTotal > 0 || siblingCertTotal > 0) &&
                !move.siblingBlockedByMultiZoneCert ? (
                <p className="zone-batch-meta">
                  {siblingCertTotal > 0 && !dnsMoveActions?.mayForceCheck ? (
                    <Trans>Ask an install admin to move the whole zone with its shared certificate.</Trans>
                  ) : (
                    <Trans>
                      Ask an install admin or someone with access to every project in {standaloneZone} to move the whole
                      zone.
                    </Trans>
                  )}
                </p>
              ) : null}
            </div>
          </Callout>
        ) : null}
        {showNameservers ? (
          <div className="traffic-dns-ns">
            <p className="traffic-meta">
              <Trans>Set these nameservers at your registrar</Trans>
            </p>
            <ul className="traffic-list traffic-ns-list" aria-label={t`Destination nameservers`}>
              {move.expectedNameservers.map((ns) => (
                <li key={ns} className="traffic-mono">
                  {ns}
                </li>
              ))}
            </ul>
            <div className="traffic-actions">
              <CopyButton
                text={move.expectedNameservers.join("\n")}
                label={t`Copy nameservers`}
                copiedLabel={t`Nameservers copied`}
                size="sm"
              />
            </div>
          </div>
        ) : null}
        {finishAt ? (
          <p className="traffic-meta">
            <Trans>Finish is available after {finishAt}.</Trans>
          </p>
        ) : null}
        {detailText ? <p className="traffic-meta">{detailText}</p> : null}
        {cancelReason ? <p className="traffic-meta">{cancelReason}</p> : null}
        {move.certificateRenewal ? (
          <MoveCertificateRenewalLine
            renewal={move.certificateRenewal}
            toLabel={toLabel}
            sameKind={sameKind}
            admin={dnsMoveActions?.mayForceCheck === true}
          />
        ) : null}
        <div className="traffic-actions">
          {(siblingTotal > 0 || siblingCertTotal > 0) && move.canStartZoneBatch && dnsMoveActions?.mayMoveDns ? (
            <Button
              variant="primary"
              size="sm"
              onClick={() => dnsMoveActions.onStart(move.toProvider, { zoneBatch: true })}
            >
              <Trans>
                Move zone {standaloneZone} to {toLabel}
              </Trans>
            </Button>
          ) : null}
          {(move.toUnreadable ||
            move.fromUnreadable ||
            move.certificateRenewal?.reason === TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE) &&
          dnsMoveActions?.mayForceCheck ? (
            <RouterButtonLink to="/settings/integrations" hash="integrations-dns" variant="secondary" size="sm">
              <Trans>Open DNS connections</Trans>
            </RouterButtonLink>
          ) : null}
          {dnsMoveActions?.onCheckMove && dnsMoveActions.mayForceCheck ? (
            <Button
              variant="secondary"
              size="sm"
              loading={dnsMoveActions.checkingMove}
              onClick={dnsMoveActions.onCheckMove}
            >
              <Trans>Check again</Trans>
            </Button>
          ) : null}
          {move.canDisableDnssec && dnsMoveActions?.mayForceCheck && dnsMoveActions.onDisableDnssec ? (
            <Button variant="secondary" size="sm" onClick={dnsMoveActions.onDisableDnssec}>
              <Trans>Turn off DNSSEC</Trans>
            </Button>
          ) : null}
          {move.canFinish && dnsMoveActions?.mayMoveDns && (!move.fromUnreadable || dnsMoveActions.mayForceCheck) ? (
            <Button variant="primary" size="sm" onClick={() => dnsMoveActions.onFinish(move.fromUnreadable)}>
              {move.fromUnreadable ? <Trans>Finish and release old records</Trans> : <Trans>Finish move</Trans>}
            </Button>
          ) : null}
          {standaloneMoreActions.length > 0 ? (
            <ActionMenu
              label={t`More actions for ${path.domain} move`}
              text={t`More`}
              actions={standaloneMoreActions}
            />
          ) : null}
        </div>
        <div className="traffic-dns-groups">
          <ProviderRecordList
            path={path}
            entry={entry}
            heading={currentHeading}
            withdrawn={withdrawn}
            emptyText={<Trans>No managed records</Trans>}
            gap={gapWords(move.gaps.find((g) => g.side === TrafficDnsMoveGap_Side.SOURCE))}
            cloudLabel={cloudLabel}
            cloudAddresses={cloud?.addresses}
          />
          <ProviderRecordList
            path={path}
            entry={move.destinationEntry}
            heading={newHeading}
            withdrawn={withdrawn}
            emptyText={<Trans>No live records yet</Trans>}
            gap={gapWords(move.gaps.find((g) => g.side === TrafficDnsMoveGap_Side.DESTINATION))}
            cloudLabel={cloudLabel}
            cloudAddresses={cloud?.addresses}
          />
        </div>
        {entry?.ipv6Unchecked || move.destinationEntry?.ipv6Unchecked ? (
          <p className="traffic-meta">
            <Trans>AAAA records follow the IPv4 check, as the control server has no IPv6</Trans>
          </p>
        ) : null}
      </div>
    );
  }
  const providerName = entry ? providerDisplayName(entry.providerKind) : "";
  const moveTargets = dnsMoveActions?.moveTargets ?? [];
  const singleTarget = moveTargets.length === 1 ? moveTargets[0] : undefined;
  const singleTargetLabel = singleTarget
    ? providerDisplayName(singleTarget.provider) === providerName && singleTarget.name
      ? `${providerCardName(singleTarget.provider)} (${singleTarget.name})`
      : providerCardName(singleTarget.provider)
    : "";
  const zonePreview = dnsMoveActions?.zoneBatchPreview;
  const zone = zonePreview?.zone ?? "";
  const zoneTotal = zonePreview ? zonePreview.domains.length + zonePreview.hiddenDomains : 0;
  const previewCertTotal = zonePreview ? zonePreview.certificates.length + zonePreview.hiddenCertificates : 0;
  const previewMultiZoneTotal = zonePreview
    ? zonePreview.blockedMultiZoneCertificates.length + zonePreview.hiddenBlockedMultiZoneCertificates
    : 0;
  const previewList = zonePreview ? zonePreview.domains.join(", ") : "";
  const previewCertList = zonePreview ? zonePreview.certificates.join(", ") : "";
  const previewMultiZoneList = zonePreview ? zonePreview.blockedMultiZoneCertificates.join(", ") : "";
  const previewOtherTotal = zonePreview
    ? zonePreview.blockedOtherConnectionDomains.length + zonePreview.hiddenBlockedOtherConnectionDomains
    : 0;
  const previewOtherList = zonePreview ? zonePreview.blockedOtherConnectionDomains.join(", ") : "";
  const previewOtherConn = zonePreview?.blockedOtherConnection ?? "";
  const entryConn = entry?.provider || providerName;
  const previewOtherNote =
    zonePreview && (previewOtherTotal > 0 || previewMultiZoneTotal > 0 || zonePreview.zoneRecordsUnreadable) ? (
      <>
        {zonePreview.zoneRecordsUnreadable ? (
          <p className="traffic-meta">
            {t`Dockwell couldn't read DNS receipts or shared certificates for ${zone} to check the zone.`}
          </p>
        ) : null}
        {previewMultiZoneTotal > 0 ? (
          <p className="traffic-meta">
            {zonePreview.hiddenBlockedMultiZoneCertificates === 0 &&
            zonePreview.blockedMultiZoneCertificates.length === 1
              ? t`Shared certificate ${previewMultiZoneList} also covers names outside ${zone}, so it can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificate first.`
              : plural(previewMultiZoneTotal, {
                  one: `# shared certificate in ${zone} also covers names outside ${zone}, so it can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificate first.`,
                  other: `# shared certificates in ${zone} also cover names outside ${zone}, so they can't move with ${zone} alone. Have an install admin split ${zone}'s names into their own certificates first.`,
                })}
          </p>
        ) : null}
        {previewOtherTotal > 0 ? (
          <p className="traffic-meta">
            {zonePreview.hiddenBlockedOtherConnectionDomains === 0 &&
            zonePreview.blockedOtherConnectionDomains.length <= 4 &&
            previewOtherConn
              ? zonePreview.blockedOtherConnectionDomains.length === 1
                ? t`${previewOtherList} publishes through ${previewOtherConn}, another connection to ${zone}. Publish it through ${entryConn} to move it with the zone.`
                : t`${previewOtherList} publish through ${previewOtherConn}, another connection to ${zone}. Publish them through ${entryConn} to move them with the zone.`
              : plural(previewOtherTotal, {
                  one: `# other domain in ${zone} publishes through another connection to the same zone. Publish it through ${entryConn} to move it with the zone.`,
                  other: `# other domains in ${zone} publish through another connection to the same zone. Publish them through ${entryConn} to move them with the zone.`,
                })}
          </p>
        ) : null}
      </>
    ) : null;
  const activeBatchToLabel = zonePreview?.activeBatchId
    ? dnsProviderLabel(
        zonePreview.activeToProviderKind,
        zonePreview.activeToProvider,
        providerDisplayName(zonePreview.activeToProviderKind) === providerName,
      )
    : "";
  const moveActionsBlock = zonePreview?.activeBatchId ? (
    <div className="traffic-batch-preview">
      <p className="traffic-meta">
        {activeBatchToLabel ? (
          <Trans>
            {zone} is moving to {activeBatchToLabel}.
          </Trans>
        ) : (
          <Trans>{zone} has a DNS move in progress.</Trans>
        )}
      </p>
      {dnsMoveActions?.mayMoveDns && zonePreview.canAct && dnsMoveActions.onJoinBatch ? (
        <div className="traffic-actions">
          <Button variant="secondary" size="sm" onClick={() => dnsMoveActions.onJoinBatch?.(zonePreview.activeBatchId)}>
            <Trans>Add to {zone} move</Trans>
          </Button>
        </div>
      ) : !zonePreview.canAct ? (
        <p className="traffic-meta">
          <Trans>
            Ask an install admin or someone with access to every project in {zone} to add this domain to the move.
          </Trans>
        </p>
      ) : null}
    </div>
  ) : dnsMoveActions?.mayMoveDns && moveTargets.length > 0 ? (
    zonePreview && (zoneTotal >= 2 || previewCertTotal > 0 || previewMultiZoneTotal > 0) ? (
      <div className="traffic-batch-preview">
        <div className="traffic-actions">
          {singleTarget ? (
            <Button
              variant="secondary"
              size="sm"
              disabled={!zonePreview.canAct}
              onClick={() => dnsMoveActions.onStart(singleTarget.name, { zoneBatch: true })}
            >
              <Trans>
                Move zone {zone} to {singleTargetLabel}
              </Trans>
            </Button>
          ) : (
            <Button
              variant="secondary"
              size="sm"
              disabled={!zonePreview.canAct}
              onClick={() => dnsMoveActions.onPickTarget({ zoneBatch: true })}
            >
              <Trans>Move zone {zone}</Trans>
            </Button>
          )}
        </div>
        <p className="traffic-meta">
          {!zonePreview.canAct
            ? previewCertTotal > 0 && !dnsMoveActions?.mayForceCheck
              ? t`Moving ${zone} includes a shared certificate and needs an install admin.`
              : zoneTotal >= 2
                ? t`Moving all ${zoneTotal} domains in ${zone} needs an install admin or access to every project in the zone.`
                : t`Moving ${zone} needs an install admin.`
            : previewCertTotal > 0
              ? zonePreview.hiddenDomains === 0 &&
                zonePreview.hiddenCertificates === 0 &&
                zonePreview.domains.length <= 4 &&
                zonePreview.certificates.length <= 2
                ? plural(zoneTotal, {
                    one: `Moves # domain (${previewList}) and shared certificate ${previewCertList} in ${zone} together.`,
                    other: `Moves # domains (${previewList}) and shared certificate ${previewCertList} in ${zone} together.`,
                  })
                : previewCertTotal === 1
                  ? plural(zoneTotal, {
                      one: `Moves # domain and 1 shared certificate in ${zone} together.`,
                      other: `Moves # domains and 1 shared certificate in ${zone} together.`,
                    })
                  : plural(zoneTotal, {
                      one: `Moves # domain and ${previewCertTotal} shared certificates in ${zone} together.`,
                      other: `Moves # domains and ${previewCertTotal} shared certificates in ${zone} together.`,
                    })
              : zonePreview.hiddenDomains === 0 && zonePreview.domains.length <= 4
                ? t`Moves ${zoneTotal} domains in ${zone} together: ${previewList}.`
                : t`Moves ${zoneTotal} domains in ${zone} together.`}
        </p>
        {previewOtherNote}
      </div>
    ) : (
      <div className="traffic-batch-preview">
        <div className="traffic-actions">
          {singleTarget ? (
            <Button variant="secondary" size="sm" onClick={() => dnsMoveActions.onStart(singleTarget.name)}>
              <Trans>Move to {singleTargetLabel}</Trans>
            </Button>
          ) : (
            <Button variant="secondary" size="sm" onClick={() => dnsMoveActions.onPickTarget()}>
              <Trans>Move DNS provider</Trans>
            </Button>
          )}
        </div>
        {previewOtherNote}
      </div>
    )
  ) : null;
  if (cloud) {
    const cloudDirectV6 = cloud.floatingIp
      ? (entry?.records ?? [])
          .filter((r) => r.type === "AAAA" && !cloud.addresses.includes(r.address))
          .map((r) => r.address)
      : [];
    const cloudWhere = [cloud.location, cloud.pool].filter(Boolean).join(" · ");
    const cloudHeading = [cloudLabel, cloudWhere].filter(Boolean).join(" · ");
    return (
      <>
        <p className="traffic-step-sub">{cloudHeading}</p>
        {entry?.provider && entry.zone ? (
          <p className="traffic-meta">
            <Trans>
              {providerName}, zone {entry.zone}
            </Trans>
          </p>
        ) : null}
        <ul className="traffic-list">
          {[...cloud.addresses, ...cloudDirectV6].map((address) => (
            <li key={address} className="traffic-item">
              <span className="traffic-mono">{address}</span>
              {entry?.records.some((record) => record.address === address && record.externallyEdited) ? (
                <span className="traffic-meta">
                  <EditedRecord path={path} />
                </span>
              ) : null}
            </li>
          ))}
        </ul>
        {entry?.provider && !path.pendingCloudEntry ? moveActionsBlock : null}
        {path.certificateRenewal ? (
          <CertificateRenewalLine renewal={path.certificateRenewal} dnsMoveActions={dnsMoveActions} />
        ) : null}
      </>
    );
  }
  if (!entry) return null;
  if (entry.tunnel) {
    return (
      <p className="traffic-step-sub">
        <Trans>Through a tunnel</Trans>
      </p>
    );
  }
  if (entry.records.length === 0) {
    // Dockwell doesn't keep its records: the addresses to point it at, to copy, or the zone to connect.
    const all = entry.pointAt.join("\n");
    return (
      <>
        <p className="traffic-step-sub">
          <Trans>Point {path.domain} at</Trans>
        </p>
        <ul className="traffic-list">
          {entry.pointAt.map((a) => (
            <li key={a} className="traffic-item traffic-mono">
              {a}
            </li>
          ))}
        </ul>
        <div className="traffic-actions">
          <CopyButton text={all} label={t`Copy addresses`} copiedLabel={t`Addresses copied`} size="sm" />
          <RouterButtonLink to="/settings/integrations" variant="ghost" size="sm">
            <Trans>Connect the zone</Trans>
          </RouterButtonLink>
        </div>
        {path.certificateRenewal ? (
          <CertificateRenewalLine renewal={path.certificateRenewal} dnsMoveActions={dnsMoveActions} />
        ) : null}
      </>
    );
  }
  return (
    <>
      <p className="traffic-step-sub">
        {entry.proxied ? (
          <Trans>Cloudflare, proxied</Trans>
        ) : (
          <Trans>
            {providerName}, zone {entry.zone}
          </Trans>
        )}
      </p>
      <ul className="traffic-list">
        {entry.records.map((r) => (
          <li key={`${r.type} ${r.address}`} className="traffic-item">
            <span className={r.withdrawn ? "traffic-mono traffic-withdrawn" : "traffic-mono"}>
              {r.type} {r.address}
            </span>
            <span className="traffic-meta">
              {r.externallyEdited ? (
                <EditedRecord path={path} />
              ) : r.withdrawn ? (
                withdrawn(r.serverId, r.serverName || r.address)
              ) : (
                r.serverName
              )}
            </span>
          </li>
        ))}
      </ul>
      {entry.ipv6Unchecked ? (
        <p className="traffic-meta">
          <Trans>AAAA records follow the IPv4 check, as the control server has no IPv6</Trans>
        </p>
      ) : null}
      {moveActionsBlock}
    </>
  );
}

/**
 * Which DNS provider renews a moving domain's single-domain DNS-01 HTTPS
 * certificate right now, and why (ADR 0138, section 8, part d1).
 */
function MoveCertificateRenewalLine({
  renewal,
  toLabel,
  sameKind,
  admin,
}: {
  renewal: TrafficDnsMoveRenewal;
  toLabel: string;
  sameKind: boolean;
  admin: boolean;
}) {
  const { t } = useLingui();
  const provider = dnsProviderLabel(renewal.providerKind, renewal.provider, sameKind);
  const certPrefix =
    renewal.certificateDomains.length > 0 ? renewal.certificateDomains.join(", ") : renewal.certificateName;
  if (renewal.reason === TrafficDnsMoveRenewal_Reason.DESTINATION_UNAVAILABLE) {
    const detail = renewal.handedOff
      ? admin
        ? t`Public DNS points at ${toLabel}, but Dockwell can't reach it, so renewal can fail.`
        : t`Public DNS points at ${toLabel}, but Dockwell can't reach it, so renewal can fail. An install admin can fix it under Integrations.`
      : admin
        ? t`Public DNS points at ${toLabel}, which can't prove this domain for its project, so renewal fails.`
        : t`Public DNS points at ${toLabel}, which can't prove this domain for its project, so renewal fails. An install admin can fix it under Integrations.`;
    return (
      <div className="traffic-renewal">
        <StatusBadge status="down" label={t`Can't renew through ${toLabel}`} />
        <p className="traffic-meta">{detail}</p>
      </div>
    );
  }
  let line: string;
  switch (renewal.reason) {
    case TrafficDnsMoveRenewal_Reason.ON_SOURCE:
      line = t`Renews through ${provider} · public DNS still points at ${provider}`;
      break;
    case TrafficDnsMoveRenewal_Reason.DELEGATED_TO_DESTINATION:
      line = t`Renews through ${provider} · public DNS points at ${provider}`;
      break;
    case TrafficDnsMoveRenewal_Reason.RETURNED_TO_SOURCE:
      line = t`Renews through ${provider} · public DNS moved back to ${provider}`;
      break;
    case TrafficDnsMoveRenewal_Reason.DELEGATION_UNSETTLED:
      line = renewal.handedOff
        ? t`Renews through ${provider} · public DNS doesn't agree yet`
        : t`Renews through ${provider} · public DNS doesn't agree on ${toLabel} yet`;
      break;
    case TrafficDnsMoveRenewal_Reason.DELEGATION_UNAVAILABLE:
      line = t`Renews through ${provider} · can't read public DNS now`;
      break;
    case TrafficDnsMoveRenewal_Reason.SWITCHED:
      line = t`Renews through ${provider} · the domain moved to ${provider}`;
      break;
    case TrafficDnsMoveRenewal_Reason.CANCELLING:
      line = t`Renews through ${provider} · the move was cancelled`;
      break;
    default:
      line = t`Renews through ${provider}`;
  }
  return (
    <p className="traffic-meta">
      {certPrefix ? (
        <>
          <code>{certPrefix}</code> · {line}
        </>
      ) : (
        line
      )}
    </p>
  );
}

/**
 * Which provider renews the HTTPS certificate of a fleet domain whose DNS
 * management was released, and where public DNS points (ADR 0138): a short
 * state, with the action that fixes it.
 */
export function CertificateRenewalLine({
  renewal,
  dnsMoveActions,
}: {
  renewal: TrafficCertificateRenewal;
  dnsMoveActions?: DnsMoveActions | undefined;
}) {
  const { t, i18n } = useLingui();
  // P1: the connections public DNS may use, when they hold different zones behind
  // shared nameservers. Each serves the project unless delegatedOutside.
  const matches = renewal.delegatedAmbiguous ? renewal.matchingProviders : [];
  // Connection names tell two of one kind apart, only when public DNS names one.
  const sameKind =
    (renewal.delegatedProvider !== "" || matches.length > 0) &&
    providerDisplayName(renewal.providerKind) === providerDisplayName(renewal.delegatedProviderKind);
  const pinned = dnsProviderLabel(renewal.providerKind, renewal.provider, sameKind);
  const delegated = dnsProviderLabel(renewal.delegatedProviderKind, renewal.delegatedProvider, sameKind);
  // The matches share one kind, so each goes by its name.
  const matchLabel = (name: string) =>
    renewal.delegatedProviderKind ? dnsProviderLabel(renewal.delegatedProviderKind, name, true) : name;
  const allMatches = new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(matches.map(matchLabel));
  const anyMatch = new Intl.ListFormat(i18n.locale, { type: "disjunction" }).format(matches.map(matchLabel));
  const admin = dnsMoveActions?.mayForceCheck === true;
  const elsewhere =
    renewal.checked && renewal.delegatedProvider !== "" && renewal.delegatedProvider !== renewal.provider;
  // Renew through is offered only to a provider that can prove the name for the project.
  const renewThrough: { name: string; label: string }[] = renewal.delegatedOutside
    ? []
    : matches.length > 0
      ? matches.map((name) => ({ name, label: matchLabel(name) }))
      : elsewhere
        ? [{ name: renewal.delegatedProvider, label: delegated }]
        : [];
  const ends = renewal.expiresAt ? formatDateTime(timestampDate(renewal.expiresAt), i18n.locale) : "";
  let state: { status: Status; label: string };
  let detail: string | undefined;
  let openConnections = false;
  if (renewal.providerUnproven && !(elsewhere && renewal.follows)) {
    // R2, N4: the pinned connection is connected, but can't prove the name for this
    // project, as it no longer serves the project or holds the zone.
    state = { status: "down", label: t`HTTPS renews through ${pinned} · ${pinned} can't prove it for this project` };
    if (matches.length > 0 && !renewal.delegatedOutside) {
      detail = admin
        ? t`${pinned} can't prove this domain for its project now, so renewal fails. Renew through whichever of ${allMatches} holds the live zone.`
        : t`${pinned} can't prove this domain for its project now, so renewal fails. An install admin can have it renew through whichever of ${allMatches} holds the live zone.`;
    } else if (renewThrough.length > 0) {
      detail = admin
        ? t`${pinned} can't prove this domain for its project now, so renewal fails. Add the project to ${pinned} under Integrations, or renew through ${delegated}.`
        : t`${pinned} can't prove this domain for its project now, so renewal fails. An install admin can add the project to ${pinned}, or have it renew through ${delegated}.`;
    } else if (matches.length > 0) {
      detail = admin
        ? t`${pinned} can't prove this domain for its project now, and public DNS points at ${anyMatch}, outside the project, so renewal fails. Add the project to the one that holds the live zone under Integrations.`
        : t`${pinned} can't prove this domain for its project now, and public DNS points at ${anyMatch}, outside the project, so renewal fails. An install admin can add the project to the one that holds the live zone.`;
    } else if (renewal.delegatedOutside) {
      detail = admin
        ? t`${pinned} can't prove this domain for its project now, and public DNS points at ${delegated}, outside the project, so renewal fails. Add the project to ${delegated} under Integrations.`
        : t`${pinned} can't prove this domain for its project now, and public DNS points at ${delegated}, outside the project, so renewal fails. An install admin can add the project to ${delegated}.`;
    } else {
      detail = admin
        ? t`${pinned} can't prove this domain for its project now, so renewal fails. Add the project to ${pinned} under Integrations.`
        : t`${pinned} can't prove this domain for its project now, so renewal fails. An install admin can add the project to ${pinned}.`;
    }
    openConnections = true;
  } else if (!renewal.checked) {
    state = { status: "unknown", label: t`HTTPS renews through ${pinned} · can't read public DNS` };
    detail = t`Dockwell can't read public DNS now, so it keeps renewing through ${pinned}.`;
  } else if (matches.length > 0 && !renewal.delegatedOutside) {
    // P1: connections for this project holding different zones share the
    // nameservers public DNS uses, and the pin isn't one of them.
    state = { status: "down", label: t`HTTPS renews through ${pinned} · public DNS points at ${anyMatch}` };
    detail = admin
      ? t`${allMatches} share the nameservers public DNS uses, so renewal through ${pinned} fails. Renew through the one that holds the live zone.`
      : t`${allMatches} share the nameservers public DNS uses, so renewal through ${pinned} fails. An install admin can have it renew through the one that holds the live zone.`;
  } else if (renewal.delegatedAmbiguous) {
    state = { status: "down", label: t`HTTPS renews through ${pinned} · public DNS points outside this project` };
    detail = admin
      ? t`${allMatches} share the nameservers public DNS uses and don't serve this project, so renewal through ${pinned} fails. Add the project to the one that holds the live zone under Integrations.`
      : t`${allMatches} share the nameservers public DNS uses and don't serve this project, so renewal through ${pinned} fails. An install admin can add the project to the one that holds the live zone.`;
    openConnections = true;
  } else if (renewal.delegatedProvider === "") {
    state = { status: "down", label: t`HTTPS renews through ${pinned} · public DNS points elsewhere` };
    detail = t`Public DNS points at a provider Dockwell isn't connected to, so renewal fails. Connect it under Integrations.`;
    openConnections = true;
  } else if (elsewhere && renewal.delegatedOutside) {
    state = { status: "down", label: t`HTTPS renews through ${pinned} · public DNS points at ${delegated}` };
    detail = admin
      ? t`Public DNS points at ${delegated}, which doesn't serve this project, so renewal through ${pinned} fails. Add the project to ${delegated} under Integrations.`
      : t`Public DNS points at ${delegated}, which doesn't serve this project, so renewal through ${pinned} fails. An install admin can add the project to ${delegated}.`;
    openConnections = true;
  } else if (elsewhere && renewal.follows) {
    state = { status: "healthy", label: t`HTTPS renews through ${delegated}` };
    detail = admin
      ? t`Public DNS points at ${delegated}, so renewal follows it. Renew through ${delegated} to stop using ${pinned}.`
      : t`Public DNS points at ${delegated}, so renewal follows it.`;
  } else if (elsewhere) {
    state = { status: "down", label: t`HTTPS renews through ${pinned} · public DNS points at ${delegated}` };
    detail = admin
      ? t`Renewal through ${pinned} fails until it renews through ${delegated}.`
      : t`Renewal through ${pinned} fails until an install admin has it renew through ${delegated}.`;
  } else {
    state = { status: "healthy", label: t`HTTPS renews through ${pinned}` };
  }
  return (
    <div className="traffic-renewal">
      <StatusBadge status={state.status} label={state.label} />
      {detail ? <p className="traffic-meta">{detail}</p> : null}
      {ends ? <p className="traffic-meta">{t`The current certificate ends ${ends}`}</p> : null}
      {admin ? (
        <div className="traffic-actions">
          {dnsMoveActions?.onRenewThrough
            ? renewThrough.map(({ name, label: through }) => (
                <Button key={name} variant="secondary" size="sm" onClick={() => dnsMoveActions.onRenewThrough?.(name)}>
                  <Trans>Renew through {through}</Trans>
                </Button>
              ))
            : null}
          {!renewal.checked && dnsMoveActions?.onCheckMove ? (
            <Button
              variant="ghost"
              size="sm"
              loading={dnsMoveActions.checkingMove}
              onClick={dnsMoveActions.onCheckMove}
            >
              <Trans>Check again</Trans>
            </Button>
          ) : null}
          {openConnections ? (
            <RouterButtonLink to="/settings/integrations" hash="integrations-dns" variant="ghost" size="sm">
              <Trans>Open DNS connections</Trans>
            </RouterButtonLink>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}

/** A server's connection, as the fleet says it now, by its ID. */
function useConnectionOf(): (serverId: string) => Connection | undefined {
  const { servers } = useFleetView();
  return (serverId) => servers?.find((s) => s.id === serverId)?.connection;
}

/** A server's name, which opens its page: what's wrong with it, and how to fix it, is there. */
function ServerName({ id, name }: { id: string; name: string }) {
  return (
    <Link to="/servers/$serverId" params={{ serverId: id }} className="traffic-server">
      {name}
    </Link>
  );
}

/**
 * What stands in a replica's way while its badge says it's healthy, as a fact with
 * the warning's mark, never in grey alone. It's a sentence, so a server's name in it
 * is a word of it: a link in running text, as WCAG 2.5.8 lets one be (#1060's review, L1).
 */
export function Problem({ children }: { children: ReactNode }) {
  return (
    <p className="traffic-problem dw-tone-warning">
      <Glyph shape="triangle" size={8} />
      <span>{children}</span>
    </p>
  );
}

/** How an ingress server stands for a fleet domain: its badge's state, and why, in words, where it isn't plain serving. */
export interface IngressLook {
  status: Status;
  /** Whether this server is live and serving the domain (including on REMOTES_CLOSED). */
  serving: boolean;
  /** Why it isn't serving, or serves only from its own replicas. Empty while it serves. */
  reason: string;
  /** Its agent is too old to serve the domain, so upgrading that agent is the fix. */
  oldAgent: boolean;
  /** For a server that's down or waiting for its agent, the command that starts its agent, to copy. */
  fix?: ServerStateFix | undefined;
}

/**
 * How each ingress server stands, in the words Traffic path has for it, wherever it's
 * shown: a server that isn't connected is down, or waiting for its agent, in the word,
 * glyph and fix every fleet screen has for it (useServerState). Under a server's name
 * the server is "it"; on the server's own page, where each row names a domain, here
 * says "this server", so "it" never reads as the domain.
 */
export function useIngressLook({ here = false }: { here?: boolean } = {}): (ingress: TrafficIngress) => IngressLook {
  const { t } = useLingui();
  const { servers } = useFleetView();
  const stateOf = useServerState();
  return (i) => {
    // Overlay the live WatchServers state immediately so a server that just went down or is waiting
    // never stays listed as serving while waiting for the next traffic-path read (#1049, N1).
    const known = servers?.find((s) => s.id === i.serverId);
    const liveAway = known !== undefined && serverStateKind(known.connection) !== "live";
    const away = liveAway || i.problem === TrafficProblem.OFFLINE || i.problem === TrafficProblem.WAITING_AGENT;
    // The fleet's own word for the server where it knows it; the control plane's otherwise, from before it said waiting.
    const state = away
      ? stateOf(
          known && serverStateKind(known.connection) !== "live"
            ? known
            : {
                name: i.serverName,
                connection: i.problem === TrafficProblem.WAITING_AGENT ? Connection.PENDING : Connection.UNREACHABLE,
              },
        )
      : undefined;
    if (state) {
      return {
        status: state.status,
        serving: false,
        reason: state.heard ? `${state.word} · ${state.heard}` : state.word,
        oldAgent: false,
        fix: state.fix,
      };
    }
    const reason = (() => {
      switch (i.problem) {
        case TrafficProblem.OLD_AGENT:
          return here
            ? t`This server's agent is outdated, so it doesn't serve this domain`
            : t`Its agent is outdated, so it doesn't serve the domain`;
        case TrafficProblem.INGRESS:
          return i.message;
        case TrafficProblem.NOT_SERVING:
          return here
            ? t`This server doesn't answer with this domain's certificate`
            : t`It doesn't answer for the domain with its certificate`;
        case TrafficProblem.REMOTES_CLOSED:
          return here
            ? t`This server can't reach replicas on other servers`
            : t`It can't reach replicas on other servers`;
        default:
          return "";
      }
    })();
    const status: Status = i.healthy ? (i.problem === TrafficProblem.REMOTES_CLOSED ? "degraded" : "healthy") : "down";
    return { status, serving: i.healthy, reason, oldAgent: i.problem === TrafficProblem.OLD_AGENT };
  };
}

function IngressRow({ ingress }: { ingress: TrafficIngress }) {
  const { t } = useLingui();
  const look = useIngressLook()(ingress);
  const mayUpdate = useMayUpgradeAgents();
  return (
    <li className="traffic-item">
      <StatusBadge
        status={look.status}
        label={<ServerName id={ingress.serverId} name={ingress.serverName} />}
        meta={ingress.region || undefined}
      />
      {look.serving ? (
        <span className="traffic-meta traffic-share-line">
          <Share share={ingress.share} />
          <span>{t`${percent(ingress.share)} of requests`}</span>
        </span>
      ) : null}
      {/* Its badge marks the state; this says why, in ink, as what to read next. */}
      {look.reason ? <span className="traffic-reason">{look.reason}</span> : null}
      <ProofLine ingress={ingress} />
      {look.oldAgent && mayUpdate ? (
        <span className="traffic-actions">
          <UpgradeAgentLink serverIds={[ingress.serverId]} />
        </span>
      ) : look.fix ? (
        <span className="traffic-actions">
          <ServerStateFixButton state={look} />
        </span>
      ) : null}
    </li>
  );
}

/**
 * A change the fleet guard refused for this domain, and why (ADR 0147). Where
 * it left servers on the domain, as a refused rollback does, taking them off
 * again is one fresh plan away.
 */
function RefusedChange({ path }: { path: Path }) {
  const { t, i18n } = useLingui();
  const known = useKnownNames();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const may = useMay()(
    DomainService.method.planFleetDomain,
    path.environmentId ? { environment: path.environmentId } : undefined,
  ).allowed;
  if (!path.refusedChange) return null;
  const off = path.refusedServerIds;
  const keep = path.ingress.map((i) => i.serverId).filter((id) => !off.includes(id));
  const names = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(
    path.ingress.filter((i) => off.includes(i.serverId)).map((i) => i.serverName),
  );
  // The change in the panel's words where it has them, and the gap by its code; the control plane's own text
  // stays for a refusal kept before it carried a code, or a code the panel has no words for.
  // The domain it shows is a name it knows, as are the servers it lists.
  const here: KnownNames = {
    has: (name) => known.has(name) || name === path.domain || path.ingress.some((i) => i.serverName === name),
  };
  const change = summaryInWords(path.refusedChange, i18n, here) ?? path.refusedChange;
  const why = (path.refusedGapReason && fleetGapWords(path.refusedGapReason, i18n)) || path.refusedReason;
  return (
    <Callout
      tone="warning"
      stacked
      title={t`Refused: ${change}`}
      actions={
        may && names && keep.length > 0 ? (
          <Button
            size="sm"
            onClick={() =>
              sheet.open({
                kind: "plan",
                make: () =>
                  createClient(DomainService, transport).planFleetDomain({
                    domain: path.domain,
                    fleet: true,
                    serverIds: keep,
                  }),
              })
            }
          >
            {t`Take ${names} off again`}
          </Button>
        ) : undefined
      }
    >
      {why}
    </Callout>
  );
}

/**
 * Whether a server is shown to serve the domain in each family, as the fleet
 * guard counts it before a change takes another server off (ADR 0147): two looks
 * of that family in a row, both within 15 s. What a refusal points at.
 */
function ProofLine({ ingress }: { ingress: TrafficIngress }) {
  const { t, i18n } = useLingui();
  const ago = (at: Date) => Math.max(0, Math.round((Date.now() - at.getTime()) / 1000));
  const shown: string[] = [];
  let latest: Date | undefined;
  for (const [family, at] of [
    ["IPv4", ingress.provenIpv4At],
    ["IPv6", ingress.provenIpv6At],
  ] as const) {
    if (!at) continue;
    shown.push(family);
    const when = timestampDate(at);
    if (!latest || when > latest) latest = when;
  }
  const families = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(shown);
  const seconds = latest ? ago(latest) : 0;
  // The control plane's reasons, by their words, in the panel's (ADR 0147).
  // Those of DNS say that passing HTTPS checks isn't proof: what DNS holds
  // isn't known to send visitors there.
  const dns: Record<string, string> = {
    "Dockwell doesn't read this domain's DNS": t`Not proven: Dockwell doesn't read this domain's DNS`,
    "Dockwell has no clear reading of this domain's DNS": t`Not proven: no clear reading of this domain's DNS`,
    "Its address isn't in this domain's DNS": t`Not proven: its address isn't in this domain's DNS`,
  };
  const reason = ingress.unprovenReason;
  const why = !reason
    ? ""
    : reason === "No look over IPv6 from here"
      ? t`Not shown over IPv6: no look over IPv6 from here`
      : (dns[reason] ?? t`Not shown over every family: no two looks in a row in the last 15 s`);
  if (!latest && !why) return null;
  const checkedOnly = reason in dns;
  const state = checkedOnly ? "checked" : latest && !why ? "proven" : why && !latest ? "unproven" : "partly";
  return (
    <span className="traffic-meta traffic-proof" data-proof={state}>
      {latest
        ? checkedOnly
          ? t`Answered HTTPS checks over ${families} ${seconds} s ago`
          : t`Shown serving over ${families} ${seconds} s ago`
        : null}
      {latest && why ? " · " : null}
      {why}
    </span>
  );
}

/** How an awaited server stands, shared across Traffic path, Domains rows, and the Ingress panel (#1049). */
export interface AwaitedLook {
  status: Status;
  reason: string;
  oldAgent: boolean;
  meshOff: boolean;
  fix?: ServerStateFix | undefined;
}

export function useAwaitedLook(): (awaited: TrafficAwaited, domain?: string) => AwaitedLook {
  const { t } = useLingui();
  const { servers } = useFleetView();
  const stateOf = useServerState();
  return (awaited, domain) => {
    // Overlay live WatchServers state on every awaited row so an offline transition shows immediately (F12).
    const known = servers?.find((s) => s.id === awaited.serverId);
    const liveAway = known !== undefined && serverStateKind(known.connection) !== "live";
    const away =
      liveAway || awaited.reason === TrafficAwaitedReason.DOWN || awaited.reason === TrafficAwaitedReason.WAITING_AGENT;
    const state = away
      ? stateOf(
          known && serverStateKind(known.connection) !== "live"
            ? known
            : {
                name: awaited.serverName,
                connection:
                  awaited.reason === TrafficAwaitedReason.WAITING_AGENT ? Connection.PENDING : Connection.UNREACHABLE,
              },
        )
      : undefined;
    if (state) {
      const when = state.kind === "waiting" ? t`added when it connects` : t`added when it's back`;
      return {
        status: state.status,
        reason: [state.word, state.heard, when].filter(Boolean).join(" · "),
        oldAgent: false,
        meshOff: false,
        fix: state.fix,
      };
    }
    const status: Status =
      awaited.reason === TrafficAwaitedReason.READY || awaited.reason === TrafficAwaitedReason.DNS_MOVE
        ? "deploying"
        : "degraded";
    const reason = (() => {
      switch (awaited.reason) {
        case TrafficAwaitedReason.OLD_AGENT:
          return domain ? t`Back · its agent is too old to serve ${domain}` : t`Back · its agent is too old`;
        case TrafficAwaitedReason.NO_FLEET_ADDRESS:
          return t`Back · its agent can't give replicas fleet addresses`;
        case TrafficAwaitedReason.MESH_OFF:
          return t`Back · its private network is off`;
        case TrafficAwaitedReason.READY:
          return t`Back · added within a minute`;
        case TrafficAwaitedReason.DNS_MOVE:
          return t`Back · added when the move ends`;
        default:
          return domain ? t`Not serving ${domain} yet` : t`Not serving yet`;
      }
    })();
    return {
      status,
      reason,
      oldAgent: awaited.reason === TrafficAwaitedReason.OLD_AGENT,
      meshOff: awaited.reason === TrafficAwaitedReason.MESH_OFF,
    };
  };
}

/**
 * A server the plan left out, which the control plane adds once it's back and can serve the domain (ADR 0120), with
 * why it isn't added yet and the way to it (#1049's review, M4).
 */
function AwaitedRow({ awaited, domain }: { awaited: TrafficAwaited; domain: string }) {
  const look = useAwaitedLook()(awaited, domain);
  const mayUpdate = useMayUpgradeAgents();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  return (
    <li className="traffic-item traffic-awaited">
      <StatusBadge status={look.status} label={<ServerName id={awaited.serverId} name={awaited.serverName} />} />
      <span className="traffic-reason">{look.reason}</span>
      {look.oldAgent && mayUpdate ? (
        <span className="traffic-actions">
          <UpgradeAgentLink serverIds={[awaited.serverId]} />
        </span>
      ) : look.meshOff && mayMesh.allowed ? (
        <span className="traffic-actions">
          <Button
            size="sm"
            onClick={() =>
              sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) })
            }
          >
            <Trans>Set up private network</Trans>
          </Button>
        </span>
      ) : look.fix ? (
        <span className="traffic-actions">
          <ServerStateFixButton state={look} />
        </span>
      ) : null}
    </li>
  );
}

/** A problem that holds for every replica on one server, once, with its docs. */
function ServerWideRow({
  serverId,
  serverName,
  problem: wide,
}: {
  serverId: string;
  serverName: string;
  problem: ServerWide;
}) {
  const problem = useServerProblem()(wide, serverId, <ServerName id={serverId} name={serverName} />);
  if (!problem) return null;
  return (
    <li className="traffic-item">
      <Problem>{problem.words}</Problem>
      {problem.action || problem.copy ? (
        <span className="traffic-actions">
          <ServerProblemActions problem={problem} />
        </span>
      ) : null}
    </li>
  );
}

function ReplicaRow({
  path,
  replica,
  serviceId,
}: {
  path: Path;
  replica: TrafficReplica;
  /** Its app, which its fix may be in. */
  serviceId?: string;
}) {
  const { t } = useLingui();
  const { servers } = useFleetView();
  const isLive = useLiveServerCheck();
  const stateOf = useServerState();
  const problemOf = useReplicaProblem();
  const mayMesh = useMay()(ChangeService.method.planServerMesh, { install: true });
  const sheet = useChangeSheet();
  const transport = useTransport();
  const known = servers?.find((s) => s.id === replica.serverId);
  const away = known && serverStateKind(known.connection) !== "live" ? stateOf(known) : undefined;
  const problem = away || path.oneServer ? undefined : problemOf(replica, { serviceId: serviceId || undefined });
  const hold = away ? undefined : replica.linkHold;
  const status: Status = away
    ? away.status
    : replica.draining
      ? "deploying"
      : hold?.passedOver && replicaStatus(replica.health) === "healthy"
        ? "degraded"
        : replicaStatus(replica.health);
  // Share the same "takes traffic" rule as the app page's Replicas (#1106): a stale sampled share never shows
  // when the replica cannot actually receive requests from any live ingress server.
  const takes = !away && replicaCanTakeTraffic(path, replica, isLive);
  const healthy = !away && !replica.draining && replicaStatus(replica.health) === "healthy";
  // Held out for its link: what says why is the hold, not the network.
  const heldForLink = healthy && Boolean(hold?.passedOver);
  const alone = !path.oneServer && healthy && path.mesh && !replica.reachable;
  const unreachableByMesh = !path.oneServer && healthy && !heldForLink && !takes && (!path.mesh || !replica.reachable);
  const blockedByIngress =
    healthy && !heldForLink && !takes && !unreachableByMesh && !replica.fleetAddressProblem && !replica.agentOutdated;
  const hasProblem = Boolean(problem || serverWideOf(replica));
  const canReviewMesh =
    healthy && !takes && path.mesh && !hasProblem && (alone || unreachableByMesh) && mayMesh.allowed;
  const awayReason = away ? (away.heard ? `${away.word} · ${away.heard}` : away.word) : "";
  const heldOut =
    !away && !replica.draining && !healthy
      ? replica.health === HealthState.UNHEALTHY
        ? t`Held out · failing health check`
        : replica.health === HealthState.STARTING
          ? t`Held out · starting`
          : replica.health === HealthState.NOT_RUNNING
            ? t`Not taking traffic · not running`
            : ""
      : "";
  const planMesh = () =>
    sheet.open({ kind: "plan", make: () => createClient(ChangeService, transport).planServerMesh({}) });
  return (
    <li className="traffic-item">
      <StatusBadge
        status={status}
        label={<ServerName id={replica.serverId} name={replica.serverName} />}
        meta={replica.region || undefined}
      />
      {away ? (
        <>
          <span className="traffic-reason">{awayReason}</span>
          {away.fix ? (
            <span className="traffic-actions">
              <ServerStateFixButton state={away} size="sm" />
            </span>
          ) : null}
        </>
      ) : (
        <>
          {replica.draining || takes || healthy || heldOut ? (
            <span className="traffic-meta traffic-share-line">
              {replica.draining ? (
                <span>{t`Draining`}</span>
              ) : heldForLink && hold ? (
                <span>
                  <LinkHoldState hold={hold} />
                </span>
              ) : takes ? (
                <>
                  <Share share={replica.share} />
                  <span>{t`${percent(replica.share)} of requests`}</span>
                  {alone ? <span>{t`Its own server alone reaches it`}</span> : null}
                  {hold ? (
                    <span>
                      <LinkHoldState hold={hold} />
                    </span>
                  ) : null}
                </>
              ) : healthy ? (
                <>
                  <span>{t`Not taking traffic`}</span>
                  {alone || unreachableByMesh ? (
                    <span>{t`Its own server alone reaches it`}</span>
                  ) : blockedByIngress ? (
                    <span>{t`No ingress server can reach it`}</span>
                  ) : null}
                </>
              ) : heldOut ? (
                <span>{heldOut}</span>
              ) : null}
            </span>
          ) : null}
          {canReviewMesh ? (
            <span className="traffic-actions">
              <Button variant="secondary" size="sm" onClick={planMesh}>
                <Trans>Review network plan</Trans>
              </Button>
            </span>
          ) : null}
          {hold ? (
            <>
              <Problem>
                <LinkHoldReason hold={hold} server={replica.serverName || replica.serverId} />
              </Problem>
              <span className="traffic-actions">
                <LinkHoldAction hold={hold} serverId={replica.serverId} />
              </span>
            </>
          ) : null}
          {problem?.words ? <Problem>{problem.words}</Problem> : null}
          {problem?.action ? (
            <span className="traffic-actions">
              <ReplicaActionButton action={problem.action} />
            </span>
          ) : null}
        </>
      )}
    </li>
  );
}
