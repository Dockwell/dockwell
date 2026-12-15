// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  type Database,
  type DatabaseFailoverStatus,
  type DatabaseReplica,
  DatabaseService,
} from "@dockwell/api";
import {
  Button,
  Callout,
  Panel,
  PHONE_QUERY,
  SelectField,
  StatusBadge,
  type StatusBadgeProps,
  Table,
  type TableColumn,
  useMediaQuery,
} from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useState } from "react";

import { reasonOf, sentence } from "../../lib/errors";
import { formatBytes } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink } from "../servers/AgentUpdate";
import { useServerState } from "../servers/serverState";
import { useFleetView } from "../servers/useFleet";
import { When } from "../shell/When";
import { DatabaseFailoverRow } from "./DatabaseFailoverRow";

export function DatabaseReplicas({
  db,
  replicas,
  candidates,
  failover,
  meshEnabled,
  cacheAppendonly,
  canDisablePrimaryReplication,
  error,
  refresh,
}: {
  db: Database;
  replicas: DatabaseReplica[];
  candidates: DatabaseReplica[];
  failover?: DatabaseFailoverStatus | undefined;
  meshEnabled: boolean | undefined;
  cacheAppendonly: boolean | undefined;
  canDisablePrimaryReplication: boolean;
  error: unknown;
  refresh: () => void;
}) {
  const { t, i18n } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const may = useMay();
  const where = { environment: db.resource?.scope ?? "" };
  const add = may(DatabaseService.method.addDatabaseReplica, where);
  const promote = may(DatabaseService.method.promoteDatabaseReplica, where);
  const remove = may(DatabaseService.method.removeDatabaseReplica, where);
  const mayMesh = may(ChangeService.method.planServerMesh, { install: true });
  const { servers } = useFleetView();
  const stateOf = useServerState();
  const [selected, select] = useState("");
  const target = candidates.find((c) => c.serverId === selected) ?? candidates[0];
  const label = (r: DatabaseReplica) => r.serverName || r.serverId;
  const client = createClient(DatabaseService, transport);
  const phone = useMediaQuery(PHONE_QUERY);
  if (meshEnabled === undefined && !error) return null;
  const states: Record<string, { word: string; status: StatusBadgeProps["status"] }> = {
    streaming: { word: t`Streaming`, status: "healthy" },
    catching_up: { word: t`Catching up`, status: "deploying" },
    stopped: { word: t`Stopped`, status: "stopped" },
    retired: { word: t`Retired primary`, status: "stopped" },
    fence_pending: { word: t`Fencing pending`, status: "down" },
    fence_revoked: { word: t`Server revoked before fencing`, status: "down" },
    fence_removed: { word: t`Server removed before fencing`, status: "down" },
    target_fenced: { word: t`Broken`, status: "down" },
    broken: { word: t`Broken`, status: "down" },
    agent_outdated: { word: t`Update needed`, status: "degraded" },
  };
  // Seeding a replica again is removing it, then adding it on the same server: two reviewed plans from one button.
  // The first says it's the first and what comes next; only its Done opens the second, so × stops after the
  // removal (#1049's review, M3).
  const addAgain = (row: DatabaseReplica) => {
    const name = label(row);
    sheet.open({
      kind: "plan",
      make: () => client.removeDatabaseReplica({ id: db.id, server: row.serverId }),
      notes: [t`Step 1 of 2: remove the replica on ${name}. Step 2 seeds it again there, as a plan of its own.`],
      doneLabel: t`Review step 2`,
      onDoneButton: () =>
        sheet.open({
          kind: "plan",
          make: () => client.addDatabaseReplica({ id: db.id, server: row.serverId }),
          notes: [t`Step 2 of 2: seed the replica on ${name} again.`],
          onClose: () => refresh(),
        }),
      onClose: () => refresh(),
    });
  };
  const promotePlan = (row: DatabaseReplica) =>
    sheet.open({
      kind: "plan",
      make: () => client.promoteDatabaseReplica({ id: db.id, server: row.serverId }),
      onDone: refresh,
    });
  const addReplicaPlan = (serverId: string) =>
    sheet.open({
      kind: "plan",
      make: () => client.addDatabaseReplica({ id: db.id, server: serverId }),
      fixRefusal: (error, leave) => {
        if (reasonOf(error) !== "replica_agent_outdated") return undefined;
        const metadata = ConnectError.from(error).metadata;
        const server = metadata.get("Dockwell-Server-Id");
        if (!server) return undefined;
        const name = metadata.get("Dockwell-Server-Name") || server;
        return {
          message: t`${name}'s agent needs an update to add a replica`,
          action: <UpgradeAgentLink serverIds={[server]} onClick={leave} />,
        };
      },
      onDone: refresh,
    });
  /** The primary of a replica, as the fleet says its server is and as its database last read. */
  const primaryOf = (row: DatabaseReplica) => {
    const listed = servers?.find((s) => s.id === row.primaryServerId);
    const reading = db.readings.find((r) => r.serverId === row.primaryServerId);
    return {
      name: listed?.name ?? reading?.serverName ?? row.primaryServerId,
      state: listed ? stateOf(listed) : undefined,
      // Healthy as the server judges it before it removes anything: its database answered (#1049's review, H1).
      healthy: !row.primaryUnanswered && !reading?.unread,
      removed: row.primaryServerId !== "" && servers !== undefined && !listed,
    };
  };
  const failoverSaysPrimaryRemoved = failover?.reasonCode === "failover_primary_removed";
  const primaryFenced = failover?.reasonCode === "failover_primary_locally_fenced";
  const bannerOwnsPromote = (row: DatabaseReplica) =>
    ((failover?.state === "paused" &&
      (failover.reasonCode === "failover_restore_mismatch" ||
        failover.reasonCode === "failover_primary_locally_fenced")) ||
      (failover?.state === "degraded" && failover.reasonCode === "failover_failed")) &&
    (failover.standbyServerId === row.serverId || failover.blockingServerId === row.serverId);
  /**
   * Why a replica stopped streaming, with its one way on (#1049, D1 and the review's H1). The primary first: a down
   * primary leaves Promote as the way on, and an unhealthy one leaves nothing that deletes the replica, which may
   * hold the only good copy. Then the replica's own server. Only with both well is Seed replica again offered.
   */
  const stopped = (row: DatabaseReplica) => {
    const primary = primaryOf(row);
    if (primary.removed) {
      if (failoverSaysPrimaryRemoved) return null;
      return (
        <span className="database-replica-fix">
          <span>{t`The primary's server was removed`}</span>
        </span>
      );
    }
    if (primaryFenced) {
      return null;
    }
    if (primary.state && primary.state.kind !== "live") {
      const name = primary.name;
      return (
        <span className="database-replica-fix">
          <span>
            {primary.state.kind === "down"
              ? t`${name} is down, so streaming stopped`
              : t`${primary.state.title}, so streaming stopped`}
          </span>
          {bannerOwnsPromote(row) ? null : promote.allowed && row.canPromote ? (
            <Button size="sm" variant="secondary" onClick={() => promotePlan(row)}>
              <Trans>Promote replica</Trans>
            </Button>
          ) : (
            <RouterButtonLink
              to="/servers/$serverId"
              className="database-named-action"
              title={name}
              params={{ serverId: row.primaryServerId }}
              size="sm"
              variant="secondary"
            >
              {t`Open ${name}`}
            </RouterButtonLink>
          )}
        </span>
      );
    }
    if (!primary.healthy) {
      const name = primary.name;
      return (
        <span className="database-replica-fix">
          <span>{t`The primary isn't healthy, so streaming stopped`}</span>
          <RouterButtonLink
            to="/servers/$serverId"
            className="database-named-action"
            title={name}
            params={{ serverId: row.primaryServerId }}
            size="sm"
            variant="secondary"
          >
            {t`Open ${name}`}
          </RouterButtonLink>
        </span>
      );
    }
    const listed = servers?.find((s) => s.id === row.serverId);
    const away = listed ? stateOf(listed) : undefined;
    if (away && away.kind !== "live") {
      const name = label(row);
      return (
        <span className="database-replica-fix">
          <span>
            {away.kind === "down"
              ? t`${name} is down, so its replica stopped`
              : t`${away.title}, so its replica stopped`}
          </span>
          <RouterButtonLink
            to="/servers/$serverId"
            className="database-named-action"
            title={name}
            params={{ serverId: row.serverId }}
            size="sm"
            variant="secondary"
          >
            {t`Open ${name}`}
          </RouterButtonLink>
        </span>
      );
    }
    return (
      <span className="database-replica-fix">
        <span>{row.walStatus === "lost" ? t`Its slot lost the changes it needs` : t`Streaming stopped`}</span>
        {remove.allowed && add.allowed ? (
          <Button size="sm" variant="secondary" onClick={() => addAgain(row)}>
            <Trans>Seed replica again</Trans>
          </Button>
        ) : null}
      </span>
    );
  };
  /** A replica that stopped streaming, whose line says why and holds its one way on. */
  const stoppedState = (row: DatabaseReplica) =>
    row.walStatus === "lost" || row.state === "stopped" || row.state === "broken" || row.state === "target_fenced";
  /** The primary's state, for a replica that still runs: the fact alone, as Promote stays in the row's actions. */
  const primaryLine = (row: DatabaseReplica) => {
    const primary = primaryOf(row);
    if (primary.removed) {
      if (failoverSaysPrimaryRemoved) return null;
      return <span>{t`The primary's server was removed`}</span>;
    }
    const name = primary.name;
    return (
      <span>
        {primary.state && primary.state.kind !== "live"
          ? primary.state.kind === "down"
            ? t`${name} is down`
            : primary.state.title
          : t`The primary isn't healthy`}
      </span>
    );
  };
  /** A primary down, or not healthy: nothing that deletes the replica is offered, and its line says why. */
  const primaryWrong = (row: DatabaseReplica) => {
    const primary = primaryOf(row);
    if (primary.removed) return false;
    return (primary.state !== undefined && primary.state.kind !== "live") || !primary.healthy;
  };
  const isActiveFailoverStandby = (row: DatabaseReplica) =>
    (failover?.state === "counting_down" || failover?.state === "promoting") &&
    failover.standbyServerId === row.serverId &&
    row.state !== "target_fenced" &&
    row.state !== "stopped";
  const status = (row: DatabaseReplica) => {
    if (isActiveFailoverStandby(row)) {
      return (
        <div className="database-replica-details">
          <StatusBadge
            status="deploying"
            label={failover?.state === "promoting" ? t`Promoting` : t`Standing by`}
            labelIsState
          />
          {failover?.state === "promoting" ? (
            <Trans>Taking over as primary.</Trans>
          ) : (
            <Trans>Ready to promote once the write lease expires.</Trans>
          )}
        </div>
      );
    }
    const state = states[row.state];
    return (
      <div className="database-replica-details">
        <StatusBadge status={state?.status ?? "unknown"} label={state?.word ?? t`Unknown`} labelIsState />
        {row.cacheAgentUpdateNeeded ? <span>{t`Update needed`}</span> : null}
        {row.cacheAgentUpdateNeeded || row.state === "agent_outdated" ? (
          <UpgradeAgentLink serverIds={[row.serverId]} />
        ) : null}
        {row.state === "fence_pending" ? (
          failover?.reasonCode === "failover_failed" ? (
            <Trans>Fencing {label(row)} when it reconnects.</Trans>
          ) : (
            <Trans>Old primary on {label(row)} not fenced yet. Reconnect its agent and check Docker.</Trans>
          )
        ) : row.state === "fence_revoked" ? (
          <Link to="/servers/$serverId" params={{ serverId: row.serverId }} className="dw-link">
            <Trans>Open {label(row)} to stop the old primary</Trans>
          </Link>
        ) : row.state === "fence_removed" ? (
          // A removed server has no page to open: the fact, and where to act.
          <Trans>The old primary may still accept writes. Stop the old primary on {label(row)}.</Trans>
        ) : stoppedState(row) ? (
          stopped(row)
        ) : primaryWrong(row) || primaryOf(row).removed ? (
          // Streaming, or catching up, while the primary is away, unhealthy, or removed: why its removal isn't
          // offered (or that the primary's server left), with Promote left in its place (#1049's re-check, N1).
          primaryLine(row)
        ) : row.state === "catching_up" && !row.canPromote ? (
          <Trans>Promotion becomes available once the standby can apply changes.</Trans>
        ) : null}
      </div>
    );
  };
  const replicating = (row: DatabaseReplica) => row.state === "streaming" || row.state === "catching_up";
  const lag = (row: DatabaseReplica) => {
    const active = replicating(row);
    const hasMeta = Boolean(row.receivedLsn) || row.replayUnix > 0n;
    if (!active && !hasMeta) {
      return phone ? null : (
        <span className="databases-muted" aria-hidden="true">
          —
        </span>
      );
    }
    return (
      <div className="database-replica-details">
        {active ? (
          row.lagBytes === undefined && row.lagSeconds === undefined ? (
            <span>{phone ? t`Lag unknown` : t`Unknown`}</span>
          ) : (
            <code>
              {row.lagBytes === undefined ? "" : formatBytes(row.lagBytes, i18n.locale)}
              {row.lagBytes !== undefined && row.lagSeconds !== undefined ? " · " : ""}
              {row.lagSeconds === undefined ? "" : t`${String(row.lagSeconds)} s`}
            </code>
          )
        ) : null}
        {row.receivedLsn ? (
          <span>
            <Trans>Last position received: {row.receivedLsn}</Trans>
          </span>
        ) : null}
        {row.replayUnix > 0n ? (
          <When at={new Date(Number(row.replayUnix) * 1000)}>{(when) => t`Last replayed write: ${when}`}</When>
        ) : null}
      </div>
    );
  };
  const actions = (row: DatabaseReplica) => {
    if (isActiveFailoverStandby(row)) return null;
    if (row.retiredVolumeId) {
      return (
        <RouterButtonLink
          size="sm"
          variant="secondary"
          to="/volumes/$volumeId"
          params={{ volumeId: row.retiredVolumeId }}
        >
          {row.state === "retired" ? t`Open stopped copy` : t`Open old volume`}
        </RouterButtonLink>
      );
    }
    if (row.state === "retired") {
      // Rebuild lives in the top DatabaseFailoverBanner when failed_over so it is never duplicated.
      return null;
    }
    if (["fence_pending", "fence_revoked", "fence_removed", "promotion_unconfirmed"].includes(row.state)) return null;
    // With the primary wrong, nothing that deletes the replica is offered. Promote moves to a stopped replica's own
    // line; a replica that still runs keeps it here (the re-check's N1).
    const wrong = primaryWrong(row);
    const ownedByBanner = bannerOwnsPromote(row);
    const showPromote = promote.allowed && row.canPromote && !ownedByBanner && !(wrong && stoppedState(row));
    const showRemove = remove.allowed && !wrong && !primaryFenced;
    if (!showPromote && !showRemove) return null;
    const rowVariant = phone ? "secondary" : "ghost";
    return (
      <div className="database-replica-actions">
        {showPromote ? (
          <Button
            size="sm"
            variant={rowVariant}
            onClick={() =>
              sheet.open({
                kind: "plan",
                make: () => client.promoteDatabaseReplica({ id: db.id, server: row.serverId }),
                onDone: refresh,
              })
            }
          >
            <Trans>Promote replica</Trans>
          </Button>
        ) : null}
        {showRemove ? (
          <Button
            size="sm"
            variant={rowVariant}
            onClick={() =>
              sheet.open({
                kind: "plan",
                make: () => client.removeDatabaseReplica({ id: db.id, server: row.serverId }),
                onDone: refresh,
              })
            }
          >
            <Trans>Remove replica</Trans>
          </Button>
        ) : null}
      </div>
    );
  };
  const columns: TableColumn<DatabaseReplica>[] = phone
    ? [
        {
          key: "replica",
          primary: true,
          header: t`Server`,
          render: (row) => (
            <div className="database-replica-details">
              <code className="database-replica-name is-phone" title={label(row)}>
                {label(row)}
              </code>
              {status(row)}
              {lag(row)}
              {actions(row)}
            </div>
          ),
        },
      ]
    : [
        {
          key: "server",
          primary: true,
          header: t`Server`,
          render: (row) => (
            <code className="database-replica-name" title={label(row)}>
              {label(row)}
            </code>
          ),
        },
        { key: "state", header: t`State`, render: status },
        { key: "lag", header: t`Replication lag`, render: lag },
        { key: "actions", header: t`Actions`, align: "right", render: actions },
      ];
  const standbyToPin = replicas.find((row) => row.serverId === failover?.standbyServerId);
  return (
    <div>
      <Panel id="replicas" title={t`Replicas`}>
        <div className="database-external-body">
          <p className="database-line">
            <Trans>Replicas follow the primary. Keep backups to recover earlier data.</Trans>
          </p>
          {primaryFenced && failover?.state !== "paused" ? (
            <p className="database-line">
              <Trans>The replica may hold the only usable copy.</Trans>
            </p>
          ) : null}
          {meshEnabled === false ? (
            <Callout
              tone="warning"
              title={t`Private network is off`}
              actions={
                mayMesh.allowed ? (
                  <Button
                    size="sm"
                    onClick={() =>
                      sheet.open({
                        kind: "plan",
                        make: () => createClient(ChangeService, transport).planServerMesh({}),
                        onClose: () => refresh(),
                      })
                    }
                  >
                    <Trans>Set up private network</Trans>
                  </Button>
                ) : undefined
              }
            >
              <Trans>Replicas can't receive changes.</Trans>
            </Callout>
          ) : null}
          {error ? (
            <Callout
              tone="warning"
              title={t`Replicas could not be read`}
              actions={
                <Button size="sm" onClick={refresh}>
                  <Trans>Retry</Trans>
                </Button>
              }
            >
              {sentence(error)}
            </Callout>
          ) : null}
          {cacheAppendonly === false ? (
            <Callout
              tone="warning"
              title={t`Append-only persistence is off`}
              actions={
                <Button
                  size="sm"
                  {...add.off}
                  onClick={() =>
                    sheet.open({
                      kind: "plan",
                      make: () => client.addDatabaseReplica({ id: db.id, enableCachePersistence: true }),
                      onDone: refresh,
                    })
                  }
                >
                  <Trans>Turn on persistence</Trans>
                </Button>
              }
            >
              {failover?.reasonCode === "replica_cache_persistence" ? (
                <Trans>Automatic failover needs append-only persistence.</Trans>
              ) : (
                <Trans>Adding a replica restarts the cache, which can lose recent writes.</Trans>
              )}
            </Callout>
          ) : null}
          {canDisablePrimaryReplication && remove.allowed ? (
            <Button
              size="sm"
              variant="ghost"
              onClick={() =>
                sheet.open({
                  kind: "plan",
                  make: () => client.removeDatabaseReplica({ id: db.id, disablePrimaryReplication: true }),
                  onDone: refresh,
                })
              }
            >
              <Trans>Turn off primary replication settings</Trans>
            </Button>
          ) : null}
          {replicas.length ? (
            <Table
              className="database-replicas-table"
              caption={t`Database replicas`}
              density="compact"
              rows={replicas}
              columns={columns}
              rowKey="placementId"
            />
          ) : null}
          {add.allowed && target ? (
            // One server to add it on is named in the button; several, a picker beside it (#1049, G5).
            <div className="database-replicas-add">
              {candidates.length > 1 ? (
                <SelectField
                  label={t`Replica server`}
                  mono
                  names
                  value={target.serverId}
                  options={candidates.map((c) => ({ value: c.serverId, label: label(c) }))}
                  onChange={(event) => select(event.target.value)}
                />
              ) : null}
              <Button
                size={candidates.length > 1 ? "md" : "sm"}
                className="database-named-action"
                title={candidates.length === 1 ? label(target) : undefined}
                onClick={() => addReplicaPlan(target.serverId)}
              >
                {candidates.length > 1 ? <Trans>Add a replica</Trans> : t`Add a replica on ${label(target)}`}
              </Button>
            </div>
          ) : null}
          <DatabaseFailoverRow
            db={db}
            failover={failover}
            refresh={refresh}
            hasAddReplica={Boolean(add.allowed && target)}
            onAddReplica={add.allowed && target ? () => addReplicaPlan(target.serverId) : undefined}
            onPinReplica={
              standbyToPin && add.allowed && remove.allowed && !primaryFenced && !primaryWrong(standbyToPin)
                ? () => addAgain(standbyToPin)
                : undefined
            }
          />
        </div>
      </Panel>
    </div>
  );
}
