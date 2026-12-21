// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { createConnectQueryKey, useQuery, useTransport } from "@connectrpc/connect-query";
import {
  type Alert,
  AlertService,
  AlertState,
  ChangeService,
  AlertRule_Condition as Condition,
  DatabaseService,
  DnsMovePhase,
  DnsProviderMoveAction,
  type Domain,
  DomainService,
  type ServiceInfo,
} from "@dockwell/api";
import { Button, ButtonLink, type ButtonProps, CopyButton } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useQueryClient } from "@tanstack/react-query";
import { type ReactNode, useState } from "react";

import { sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { environmentOf, nameOf } from "../apps/app";
import { useAllDomains } from "../apps/domains";
import { useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { shouldShowBatchNameservers } from "../domains/ZoneMoveBatchBody";
import { serviceCommands } from "../servers/commands";
import { useFleet } from "../servers/useFleet";
import { CheckNow } from "./CheckNow";
import { useChecks } from "./checks";

/** The host of an address, or "" for one that isn't a URL. */
function hostOf(address: string): string {
  try {
    return new URL(address).host;
  } catch {
    return "";
  }
}

/** Where an app answers: the address of a domain one of its routes covers, whole. */
function siteOf(service: ServiceInfo | undefined, domains: readonly Domain[]): string {
  if (!service) return "";
  const name = nameOf(service);
  const env = environmentOf(service);
  const domain = domains.find(
    (d) => d.environmentId === env && d.routes.some((r) => r.service === name && (r.path === "" || r.path === "/")),
  );
  return domain?.url ?? "";
}

/** The app a domain's whole-domain route sends to, by the host of an address. */
export function serviceAt(
  address: string,
  domains: readonly Domain[],
  services: readonly ServiceInfo[],
): ServiceInfo | undefined {
  const host = hostOf(address);
  if (host === "") return undefined;
  const domain = domains.find((d) => hostOf(d.url) === host);
  const route = domain?.routes.find((r) => r.path === "" || r.path === "/");
  if (!domain || !route) return undefined;
  return services.find((s) => environmentOf(s) === domain.environmentId && nameOf(s) === route.service);
}

/**
 * What an alert asks someone to do, as buttons rather than a sentence that says what
 * to look at (#794): an app that's down opens its site and its logs, an address that
 * doesn't answer does the same for the app behind it and opens its check, a server
 * that's gone quiet copies the command that starts its agent again, and each of the
 * rest opens where it's put right.
 */
export function AlertActions({ alert, size = "sm" }: { alert: Alert; size?: "sm" | "md" }) {
  const { t } = useLingui();
  const may = useMay();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const services = useServices().data ?? [];
  const domains = useAllDomains().last?.domains ?? [];
  const checks = useChecks().data?.checks ?? [];
  const fleet = useFleet();
  const servers = fleet.status === "connecting" ? [] : fleet.servers;
  const small = { size } as const;
  const open = (href: string) =>
    href ? (
      <ButtonLink key="site" href={href} target="_blank" rel="noreferrer" icon="external" size={size}>
        <Trans>Open the site</Trans>
      </ButtonLink>
    ) : null;
  const logs = (service: ServiceInfo | undefined) =>
    service ? (
      <RouterButtonLink key="logs" to="/apps/$serviceId/logs" params={{ serviceId: service.id }} icon="file" {...small}>
        <Trans>Its logs</Trans>
      </RouterButtonLink>
    ) : null;
  const server = alert.serverId ? (
    <RouterButtonLink
      key="server"
      to="/servers/$serverId"
      params={{ serverId: alert.serverId }}
      icon="server"
      {...small}
    >
      <Trans>Open the server</Trans>
    </RouterButtonLink>
  ) : null;
  const to = (key: string, path: "/domains" | "/backups" | "/catalog/sources" | "/alerts/checks", words: string) => (
    <RouterButtonLink key={key} to={path} icon="arrow-right" {...small}>
      {words}
    </RouterButtonLink>
  );

  if (alert.variant === "reserved_ip")
    return (
      <RouterButtonLink to="/domains" search={{ traffic: alert.subjectName }} icon="arrow-right" {...small}>
        <Trans>Use servers' own records</Trans>
      </RouterButtonLink>
    );
  if (alert.variant === "cloud_entry_targets" || alert.variant === "cloud_entry_unavailable")
    return to("domains", "/domains", t`Open Domains`);
  if (alert.variant === "cloud_entry_manual_detached" || alert.variant === "cloud_entry_manual_removed") {
    const domain = alert.subjectName;
    const canRemoveEntry =
      alert.variant === "cloud_entry_manual_detached" &&
      alert.state !== AlertState.RESOLVED &&
      domain !== "" &&
      may(ChangeService.method.planFleetEntry, { install: true }).allowed;
    return (
      <div className="alerts-actions">
        {canRemoveEntry ? (
          <Button
            variant="primary"
            size={size}
            onClick={(e) => {
              e.stopPropagation();
              const client = createClient(ChangeService, transport);
              sheet.open({
                kind: "plan",
                make: () => client.planFleetEntry({ domain, remove: true }),
              });
            }}
          >
            <Trans>Review entry removal</Trans>
          </Button>
        ) : null}
        {domain ? (
          <RouterButtonLink to="/domains" search={{ traffic: domain }} icon="arrow-right" {...small}>
            <Trans>Open Traffic path</Trans>
          </RouterButtonLink>
        ) : (
          to("domains", "/domains", t`Open Domains`)
        )}
      </div>
    );
  }

  let actions: (ReactNode | null)[] = [];
  switch (alert.condition) {
    case Condition.SERVICE_DOWN: {
      const app = services.find((s) => s.id === alert.subjectId);
      actions = [open(siteOf(app, domains)), logs(app)];
      if (!app && alert.subjectId)
        actions.push(
          <RouterButtonLink key="app" to="/apps/$serviceId" params={{ serviceId: alert.subjectId }} {...small}>
            <Trans>Open the app</Trans>
          </RouterButtonLink>,
        );
      break;
    }
    case Condition.CHECK_DOWN: {
      const check = checks.find((c) => c.id === alert.subjectId);
      const address = check?.spec?.address ?? (alert.where ? `https://${alert.where}/` : "");
      const app = serviceAt(address, domains, services);
      actions = [
        check ? <CheckNow key="now" name={check.name} size={size} /> : null,
        open(address),
        logs(app),
        to("check", "/alerts/checks", t`Its uptime check`),
      ];
      break;
    }
    case Condition.SERVER_UNREACHABLE: {
      const on = servers.find((s) => s.id === alert.serverId);
      const command = on ? serviceCommands(on).restartAgent : "sudo systemctl restart dockwell";
      actions = [
        <CopyButton
          key="copy"
          text={command}
          label={t`Copy the restart command`}
          copiedLabel={t`Restart command copied`}
          size={size}
        />,
        server,
      ];
      break;
    }
    case Condition.CHANGE_FAILED:
      if (alert.subjectId)
        actions = [
          alert.variant === "fleet_move_cleanup_retry" ? (
            <RetryFleetMoveCleanup key="retry" change={alert.subjectId} size={size} />
          ) : null,
          <RouterButtonLink
            key="change"
            to="/changes/$changeId"
            params={{ changeId: alert.subjectId }}
            icon="activity"
            {...small}
          >
            <Trans>Open the change</Trans>
          </RouterButtonLink>,
        ];
      break;
    case Condition.UPDATE_AVAILABLE:
      if (alert.subjectId)
        actions = [
          <RouterButtonLink
            key="app"
            to="/apps/$serviceId"
            params={{ serviceId: alert.subjectId }}
            icon="arrow-up"
            {...small}
          >
            <Trans>Open the app</Trans>
          </RouterButtonLink>,
        ];
      break;
    case Condition.CERTIFICATE_EXPIRING:
    case Condition.CERTIFICATE_FAILED:
    case Condition.DOMAIN_UNPUBLISHED:
      actions = [to("domains", "/domains", t`Open Domains`)];
      break;
    case Condition.DATABASE_UNREACHABLE:
      actions = [
        alert.subjectId ? (
          <RouterButtonLink key="app" to="/apps/$serviceId" params={{ serviceId: alert.subjectId }} {...small}>
            <Trans>Open the app</Trans>
          </RouterButtonLink>
        ) : null,
        <RouterButtonLink key="network" to="/servers" {...small}>
          <Trans>Open private network</Trans>
        </RouterButtonLink>,
      ];
      break;
    case Condition.DATABASE_REPLICA:
      actions = [
        <RouterButtonLink
          key="database"
          to="/databases/$serviceId"
          params={{ serviceId: alert.subjectId }}
          hash="replicas"
          {...small}
        >
          {alert.variant === "slot_wal" ? <Trans>Remove the replica</Trans> : <Trans>Open the database</Trans>}
        </RouterButtonLink>,
      ];
      break;
    case Condition.DATABASE_FAILOVER: {
      const stalled = alert.variant === "failover_sync_stalled" && alert.state !== AlertState.RESOLVED;
      const dbService = alert.subjectId ? services.find((s) => s.id === alert.subjectId) : undefined;
      actions = [
        stalled && alert.subjectId ? (
          <ResumeSyncWrites
            key="resume-writes"
            databaseId={alert.subjectId}
            environment={dbService ? environmentOf(dbService) : ""}
            size={size}
          />
        ) : null,
        alert.subjectId ? (
          <RouterButtonLink
            key="database"
            to="/databases/$serviceId"
            params={{ serviceId: alert.subjectId }}
            hash={stalled ? undefined : "replicas"}
            {...small}
          >
            <Trans>Open the database</Trans>
          </RouterButtonLink>
        ) : null,
        alert.variant === "failover_completed" ||
        alert.variant === "failover_completed_sync" ||
        alert.variant === "failover_completed_cache" ||
        alert.variant === "failover_sync_stalled" ||
        alert.variant === "failover_agent_downgraded" ||
        alert.variant === "failover_reboot_failed"
          ? server
          : null,
      ];
      break;
    }
    case Condition.BACKUP_FAILED:
    case Condition.BACKUP_LATE:
    case Condition.RESTORE_DRILL_FAILED:
    case Condition.RESTORE_DRILL_LATE:
      actions = [to("backups", "/backups", t`Open Backups`)];
      break;
    case Condition.CATALOG_SOURCE_STUCK:
      actions = [to("sources", "/catalog/sources", t`Open Catalog sources`)];
      break;
    case Condition.FLEET_UNPROVEN:
      // The refused change is planned again on each try; Traffic path says what each server lacks (ADR 0147).
      actions = alert.subjectId
        ? [
            <RouterButtonLink
              key="traffic"
              to="/domains"
              search={{ traffic: alert.subjectId }}
              icon="arrow-right"
              size={size}
            >
              <Trans>Open Traffic path</Trans>
            </RouterButtonLink>,
          ]
        : [];
      break;
    case Condition.DNS_MOVE_STALLED:
    case Condition.DNS_MOVE_COVERAGE:
    case Condition.OWNER_DNS_STALE:
    case Condition.DNS_MOVE_PARTIAL:
      actions = alert.subjectId
        ? alert.subjectId.startsWith("dmb_")
          ? [<DnsMoveBatchAlertActions key="move-batch" batchId={alert.subjectId} size={size} />]
          : [<DnsMoveActions key="move" domain={alert.subjectId} size={size} />]
        : [];
      break;
    default:
      actions = [server];
  }
  const shown = actions.filter((a) => a !== null && a !== undefined);
  if (shown.length === 0 && alert.condition !== Condition.SERVER_UNREACHABLE && server) shown.push(server);
  return shown.length > 0 ? <span className="alerts-actions">{shown}</span> : null;
}

function ResumeSyncWrites({
  databaseId,
  environment,
  size,
}: {
  databaseId: string;
  environment: string;
  size: ButtonProps["size"];
}) {
  const sheet = useChangeSheet();
  const transport = useTransport();
  const query = useQueryClient();
  const may = useMay()(
    DatabaseService.method.configureDatabaseFailover,
    environment ? { environment } : { install: true },
  );
  if (!may.allowed) return null;
  return (
    <Button
      size={size}
      variant="primary"
      onClick={(event) => {
        event.stopPropagation();
        sheet.open({
          kind: "plan",
          make: () =>
            createClient(DatabaseService, transport).configureDatabaseFailover({ id: databaseId, enabled: false }),
          onDone: () => {
            void query.invalidateQueries({
              queryKey: createConnectQueryKey({ schema: AlertService, cardinality: undefined }),
            });
            void query.invalidateQueries({
              queryKey: createConnectQueryKey({ schema: DatabaseService, cardinality: undefined }),
            });
          },
        });
      }}
    >
      <Trans>Resume writes without standby</Trans>
    </Button>
  );
}

function RetryFleetMoveCleanup({ change, size }: { change: string; size: ButtonProps["size"] }) {
  const { t } = useLingui();
  const transport = useTransport();
  const query = useQueryClient();
  const may = useMay()(ChangeService.method.retryFleetMoveCleanup, { install: true });
  const [busy, setBusy] = useState(false);
  const [said, setSaid] = useState("");
  if (!may.allowed) return null;
  const retry = async () => {
    setBusy(true);
    setSaid("");
    try {
      await createClient(ChangeService, transport).retryFleetMoveCleanup({ id: change });
      setSaid(t`Cleanup retry requested`);
      await query.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: AlertService, cardinality: undefined }),
      });
    } catch (error) {
      setSaid(sentence(error));
    } finally {
      setBusy(false);
    }
  };
  return (
    <span className="alerts-check-now">
      <Button
        size={size}
        variant="secondary"
        icon="refresh"
        loading={busy}
        onClick={(event) => {
          event.stopPropagation();
          void retry();
        }}
      >
        <Trans>Retry cleanup</Trans>
      </Button>
      <span role="status" className="alerts-check-now-said">
        {said}
      </span>
    </span>
  );
}

/**
 * What resumes or cancels a DNS provider move, as its Traffic path offers it now
 * (ADR 0138, section 8): copy the nameservers, finish, turn off DNSSEC or check
 * again; cancel when that's safe; and Traffic path itself, which says the rest.
 */
function DnsMoveActions({ domain, size }: { domain: string; size: ButtonProps["size"] }) {
  const { t } = useLingui();
  const transport = useTransport();
  const sheet = useChangeSheet();
  const read = useQuery(DomainService.method.getTrafficPath, { domain });
  const path = read.data?.path;
  const move = path?.dnsMove;
  const batch = move?.batch;
  const may = useMay();
  const mayMove = batch
    ? batch.canAct
    : may(
        DomainService.method.planDnsProviderMove,
        path?.environmentId ? { environment: path.environmentId } : undefined,
      ).allowed;
  const admin = may(ChangeService.method.proposeChange, { install: true }).allowed;
  const [checking, setChecking] = useState(false);
  const client = createClient(DomainService, transport);
  const plan = (action: DnsProviderMoveAction, releaseWithoutDelete = false) =>
    sheet.open({
      kind: "plan",
      make: () =>
        client.planDnsProviderMove({
          domain,
          action,
          releaseWithoutDelete,
          ...(batch ? { zoneBatch: true, batchId: batch.id } : {}),
        }),
      onClose: () => void read.refetch(),
    });
  const stop = (act: () => void) => (event: { stopPropagation: () => void }) => {
    event.stopPropagation();
    act();
  };
  const check = async () => {
    setChecking(true);
    try {
      await client.getTrafficPath({ domain, checkDnsMove: true });
      await read.refetch();
    } finally {
      setChecking(false);
    }
  };
  const showNameservers = batch
    ? shouldShowBatchNameservers(batch)
    : Boolean(move && move.expectedNameservers.length > 0);
  const expectedNameservers = batch ? batch.expectedNameservers : (move?.expectedNameservers ?? []);
  const canDisableDnssec = batch ? batch.canDisableDnssec : Boolean(move?.canDisableDnssec);
  const canFinish = batch ? batch.canFinish : Boolean(move?.canFinish);
  const canCancel = batch ? batch.canCancel : Boolean(move?.canCancel);
  const fromUnreadable = batch ? batch.fromUnreadable : Boolean(move?.fromUnreadable);
  const toUnreadable = batch ? batch.toUnreadable : Boolean(move?.toUnreadable);
  const phase = batch ? batch.phase : move?.phase;
  const siblingTotal = !batch && move ? move.siblingZoneDomains.length + move.hiddenSiblingZoneDomains : 0;
  return (
    <>
      {move && showNameservers && expectedNameservers.length > 0 ? (
        <CopyButton
          text={expectedNameservers.join("\n")}
          label={t`Copy nameservers`}
          copiedLabel={t`Nameservers copied`}
          size={size}
        />
      ) : null}
      {siblingTotal > 0 && move?.canStartZoneBatch && mayMove ? (
        <Button
          size={size}
          variant="primary"
          onClick={stop(() =>
            sheet.open({
              kind: "plan",
              make: () =>
                client.planDnsProviderMove({
                  domain,
                  action: DnsProviderMoveAction.START,
                  dnsProvider: move.toProvider,
                  zoneBatch: true,
                }),
              onClose: () => void read.refetch(),
            }),
          )}
        >
          <Trans>Move zone</Trans>
        </Button>
      ) : null}
      {canDisableDnssec && admin ? (
        <Button size={size} variant="secondary" onClick={stop(() => plan(DnsProviderMoveAction.DISABLE_DNSSEC))}>
          <Trans>Turn off DNSSEC</Trans>
        </Button>
      ) : null}
      {canFinish && mayMove && (!fromUnreadable || admin) ? (
        <Button size={size} variant="primary" onClick={stop(() => plan(DnsProviderMoveAction.FINISH, fromUnreadable))}>
          {fromUnreadable ? <Trans>Finish and release old records</Trans> : <Trans>Finish move</Trans>}
        </Button>
      ) : null}
      {move && admin ? (
        <Button size={size} variant="secondary" loading={checking} onClick={stop(() => void check())}>
          <Trans>Check again</Trans>
        </Button>
      ) : null}
      {phase === DnsMovePhase.RELEASING && admin ? (
        <Button size={size} variant="primary" onClick={stop(() => plan(DnsProviderMoveAction.RELEASE))}>
          <Trans>Release DNS management</Trans>
        </Button>
      ) : null}
      {canCancel && mayMove && (!toUnreadable || admin) ? (
        <Button size={size} variant="ghost" onClick={stop(() => plan(DnsProviderMoveAction.CANCEL, toUnreadable))}>
          {toUnreadable ? <Trans>Cancel and release new records</Trans> : <Trans>Cancel move</Trans>}
        </Button>
      ) : null}
      {move && (toUnreadable || fromUnreadable) && admin ? (
        <RouterButtonLink to="/settings/integrations" hash="integrations-dns" size={size}>
          <Trans>Open DNS connections</Trans>
        </RouterButtonLink>
      ) : null}
      <RouterButtonLink to="/domains" search={{ traffic: domain }} icon="arrow-right" size={size}>
        <Trans>Open Traffic path</Trans>
      </RouterButtonLink>
    </>
  );
}

/**
 * Z10: Actions for a zone move batch stall alert, linking to the zone's batch
 * view on Domains (?batch=<id>) rather than an individual member's Traffic path,
 * and withholding Copy nameservers while unjoined or blocked domains hold the switch (Z1).
 */
function DnsMoveBatchAlertActions({ batchId, size }: { batchId: string; size: ButtonProps["size"] }) {
  const { t } = useLingui();
  const transport = useTransport();
  const sheet = useChangeSheet();
  const read = useQuery(DomainService.method.listTrafficPaths, {});
  const batch = read.data?.moveBatches.find((b) => b.id === batchId);
  const anchorDomain = batch?.members[0]?.domain ?? "";
  const may = useMay();
  const admin = may(ChangeService.method.proposeChange, { install: true }).allowed;
  const [checking, setChecking] = useState(false);
  const client = createClient(DomainService, transport);
  const plan = (action: DnsProviderMoveAction, releaseWithoutDelete = false) => {
    if (!batch || !anchorDomain) return;
    sheet.open({
      kind: "plan",
      make: () =>
        client.planDnsProviderMove({
          domain: anchorDomain,
          action,
          zoneBatch: true,
          batchId: batch.id,
          releaseWithoutDelete,
        }),
      onClose: () => void read.refetch(),
    });
  };
  const stop = (act: () => void) => (event: { stopPropagation: () => void }) => {
    event.stopPropagation();
    act();
  };
  const check = async () => {
    if (!anchorDomain) return;
    setChecking(true);
    try {
      await client.getTrafficPath({ domain: anchorDomain, checkDnsMove: true });
      await read.refetch();
    } finally {
      setChecking(false);
    }
  };
  const showNameservers = Boolean(batch && shouldShowBatchNameservers(batch));
  return (
    <>
      {batch && showNameservers ? (
        <CopyButton
          text={batch.expectedNameservers.join("\n")}
          label={t`Copy nameservers`}
          copiedLabel={t`Nameservers copied`}
          size={size}
        />
      ) : null}
      {batch && anchorDomain && batch.canJoin && batch.joinableUnjoined > 0 ? (
        <Button size={size} variant="primary" onClick={stop(() => plan(DnsProviderMoveAction.JOIN_BATCH))}>
          {plural(batch.joinableUnjoined, { one: "Add # domain to move", other: "Add # domains to move" })}
        </Button>
      ) : null}
      {batch && anchorDomain && batch.canDisableDnssec && admin ? (
        <Button size={size} variant="secondary" onClick={stop(() => plan(DnsProviderMoveAction.DISABLE_DNSSEC))}>
          <Trans>Turn off DNSSEC</Trans>
        </Button>
      ) : null}
      {batch && anchorDomain && batch.canFinish && batch.canAct && (!batch.fromUnreadable || admin) ? (
        <Button
          size={size}
          variant="primary"
          onClick={stop(() => plan(DnsProviderMoveAction.FINISH, batch.fromUnreadable))}
        >
          {batch.fromUnreadable ? <Trans>Finish and release old records</Trans> : <Trans>Finish move</Trans>}
        </Button>
      ) : null}
      {batch && anchorDomain && admin ? (
        <Button size={size} variant="secondary" loading={checking} onClick={stop(() => void check())}>
          <Trans>Check again</Trans>
        </Button>
      ) : null}
      {batch && anchorDomain && batch.phase === DnsMovePhase.RELEASING && admin ? (
        <Button size={size} variant="primary" onClick={stop(() => plan(DnsProviderMoveAction.RELEASE))}>
          <Trans>Release DNS management for {batch.zone}</Trans>
        </Button>
      ) : null}
      {batch && anchorDomain && batch.canCancel && batch.canAct && (!batch.toUnreadable || admin) ? (
        <Button
          size={size}
          variant="ghost"
          onClick={stop(() => plan(DnsProviderMoveAction.CANCEL, batch.toUnreadable))}
        >
          {batch.toUnreadable ? <Trans>Cancel and release new records</Trans> : <Trans>Cancel move</Trans>}
        </Button>
      ) : null}
      {batch && (batch.toUnreadable || batch.fromUnreadable) && admin ? (
        <RouterButtonLink to="/settings/integrations" hash="integrations-dns" size={size}>
          <Trans>Open DNS connections</Trans>
        </RouterButtonLink>
      ) : null}
      <RouterButtonLink to="/domains" search={{ batch: batchId }} icon="arrow-right" size={size}>
        <Trans>Open zone move</Trans>
      </RouterButtonLink>
    </>
  );
}
