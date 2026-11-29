// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type Database, type DatabaseReplica, DatabaseService } from "@dockwell/api";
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

import { sentence } from "../../lib/errors";
import { formatBytes, formatDateTime } from "../../lib/format";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";

export function DatabaseReplicas({
  db,
  replicas,
  candidates,
  meshEnabled,
  cacheAppendonly,
  canDisablePrimaryReplication,
  error,
  refresh,
}: {
  db: Database;
  replicas: DatabaseReplica[];
  candidates: DatabaseReplica[];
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
    target_fenced: { word: t`Broken`, status: "down" },
    broken: { word: t`Broken`, status: "down" },
  };
  const status = (row: DatabaseReplica) => {
    const state = states[row.state];
    return (
      <div className="database-replica-details">
        <StatusBadge status={state?.status ?? "unknown"} label={state?.word ?? t`Unknown`} labelIsState />
        {row.state === "fence_pending" ? (
          <Trans>Old primary on {label(row)} not fenced yet. Reconnect its agent and check Docker.</Trans>
        ) : row.state === "fence_revoked" ? (
          <Link to="/servers/$serverId" params={{ serverId: row.serverId }} className="dw-link">
            <Trans>Open server to stop the old primary</Trans>
          </Link>
        ) : row.walStatus === "lost" ? (
          <Trans>The slot lost required WAL. Remove the replica and add it again.</Trans>
        ) : row.state === "stopped" || row.state === "broken" || row.state === "target_fenced" ? (
          <Trans>
            Check the server and private network. If streaming cannot resume, remove and add the replica again.
          </Trans>
        ) : row.state === "catching_up" && !row.canPromote ? (
          <Trans>Promotion becomes available once the standby can apply changes.</Trans>
        ) : null}
      </div>
    );
  };
  const lag = (row: DatabaseReplica) => (
    <div className="database-replica-details">
      {row.lagBytes === undefined && row.lagSeconds === undefined ? (
        t`Unknown`
      ) : (
        <code>
          {row.lagBytes === undefined ? "" : formatBytes(row.lagBytes, i18n.locale)}
          {row.lagBytes !== undefined && row.lagSeconds !== undefined ? " · " : ""}
          {row.lagSeconds === undefined ? "" : t`${String(row.lagSeconds)} s`}
        </code>
      )}
      {row.receivedLsn ? <Trans>Last position received: {row.receivedLsn}</Trans> : null}
      {row.replayUnix > 0n ? (
        <Trans>Last replayed write: {formatDateTime(new Date(Number(row.replayUnix) * 1000), i18n.locale)}</Trans>
      ) : null}
    </div>
  );
  const actions = (row: DatabaseReplica) => {
    if (row.state === "retired" || row.state === "fence_pending" || row.state === "fence_revoked") return null;
    return (
      <div className="database-replica-actions">
        {promote.allowed && row.canPromote ? (
          <Button
            size="sm"
            variant="ghost"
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
        {remove.allowed ? (
          <Button
            size="sm"
            variant="ghost"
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
          header: t`Server`,
          render: (row) => (
            <div className="database-replica-details">
              <strong>{label(row)}</strong>
              {status(row)}
              {lag(row)}
              {actions(row)}
            </div>
          ),
        },
      ]
    : [
        { key: "server", header: t`Server`, render: label },
        { key: "state", header: t`State`, render: status },
        { key: "lag", header: t`Replication lag`, render: lag },
        { key: "actions", header: t`Actions`, render: actions },
      ];
  return (
    <div id="replicas">
      <Panel title={t`Replicas`}>
        <div className="database-external-body">
          <p className="database-line">
            <Trans>Replicas follow the primary. Keep backups to recover earlier data.</Trans>
          </p>
          {meshEnabled === false ? (
            <Callout tone="warning" title={t`Private network is off`}>
              <Trans>Turn on the private network on Servers so replicas can receive changes.</Trans>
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
              <Trans>Adding a replica restarts the cache, which can lose recent writes.</Trans>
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
              caption={t`Database replicas`}
              density="compact"
              rows={replicas}
              columns={columns}
              rowKey="placementId"
            />
          ) : null}
          {add.allowed && target ? (
            <div className="database-external-actions">
              {candidates.length === 1 ? (
                <span>{label(target)}</span>
              ) : (
                <SelectField
                  label={t`Replica server`}
                  value={target.serverId}
                  options={candidates.map((c) => ({ value: c.serverId, label: label(c) }))}
                  onChange={(event) => select(event.target.value)}
                />
              )}
              <Button
                size="sm"
                onClick={() =>
                  sheet.open({
                    kind: "plan",
                    make: () => client.addDatabaseReplica({ id: db.id, server: target.serverId }),
                    onDone: refresh,
                  })
                }
              >
                <Trans>Add a replica</Trans>
              </Button>
            </div>
          ) : null}
        </div>
      </Panel>
    </div>
  );
}
