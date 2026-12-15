// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate, timestampMs } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  type Backup,
  BackupService,
  ChangeService,
  type Database,
  DatabaseEngine,
  type DatabaseReading,
  type DatabaseReplica,
  DatabaseService,
  type LinkReach,
  LinkReachProblem,
  type ServiceInfo,
  UpdateSource,
  VariableService,
} from "@dockwell/api";
import {
  Button,
  Callout,
  ConnectionCard,
  type ConnectionItem,
  cx,
  Metric,
  type MetricProps,
  Panel,
  PHONE_QUERY,
  SelectField,
  Skeleton,
  StatusBadge,
  Table,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { sentence } from "../../lib/errors";
import { formatBytes, formatDateTime, formatFixed } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { appOf } from "../apps/app";
import { DangerZone } from "../apps/DangerZone";
import { offered, UpdateCard } from "../apps/updates";
import { usePlaces, useServices } from "../apps/useServices";
import { useWorkloadControls } from "../apps/workload";
import { BackUpSheet } from "../backups/BackUpSheet";
import { useDestinations } from "../backups/DestinationsPanel";
import { usePolicies } from "../backups/PoliciesPanel";
import { useBackUpDaily } from "../backups/PolicySheet";
import { useMethodWord, useScheduleWords } from "../backups/words";
import { CompanionsPanel } from "../catalog/Companions";
import { useUpgradeUnavailable } from "../catalog/useCatalog";
import { useChangeSheet } from "../changes/ChangeSheet";
import { UpgradeAgentLink } from "../servers/AgentUpdate";
import { useFleetView } from "../servers/useFleet";
import { useReveals } from "../variables/useReveal";
import { DatabaseFailoverBanner } from "./DatabaseFailoverBanner";
import { useThisDatabase } from "./DatabaseLayout";
import { DatabaseReplicas } from "./DatabaseReplicas";
import { ExternalAccess } from "./ExternalAccess";
import { LinkedAppNames, LinkReachStatus, linkReaders } from "./LinkReachStatus";
import "../servers/ServerMetrics.css";
import { MayEdit } from "../auth/MayEdit";
import { useMay } from "../auth/may";
import { useRestoreWhole } from "../backups/RestoreWhole";
import { RefLink } from "../shell/RefLink";
import { When } from "../shell/When";
import {
  connectionURL,
  engineName,
  firstReading,
  firstUser,
  policiesOf,
  readOf,
  speaksSQL,
  supportsReplicas,
  useBackupHow,
  useDatabaseDeleteUsers,
  useOwnInstall,
  useUnreadWord,
} from "./useDatabases";

/**
 * A database at a glance (Database-Detail): its numbers as it last said them, how it's
 * backed up, how its services reach it, and who and what is in it.
 */
export function DatabaseOverview() {
  const db = useThisDatabase();
  const transport = useTransport();
  const sheet = useChangeSheet();
  const may = useMay();
  const { servers } = useFleetView();
  const hasFleet = (servers?.length ?? 0) > 1;
  const sqlReplication = db.engine === DatabaseEngine.MYSQL || db.engine === DatabaseEngine.MARIADB;
  const replicas = useQuery(
    DatabaseService.method.listDatabaseReplicas,
    { id: db.id },
    {
      enabled: (hasFleet && supportsReplicas(db.engine)) || sqlReplication,
      refetchInterval: (query) => {
        const state = query.state.data?.failover?.state;
        return state === "counting_down" || state === "promoting" ? 2_000 : 15_000;
      },
      retry: false,
    },
  );
  const failover = replicas.data?.failover;
  const promotePerm = may(DatabaseService.method.promoteDatabaseReplica, { environment: db.resource?.scope ?? "" });
  const standbyReplica = failover?.standbyServerId
    ? replicas.data?.replicas.find((r) => r.serverId === failover.standbyServerId)
    : undefined;
  const onPromoteStandby =
    promotePerm.allowed && standbyReplica?.canPromote
      ? () =>
          sheet.open({
            kind: "plan",
            make: () =>
              createClient(DatabaseService, transport).promoteDatabaseReplica({
                id: db.id,
                server: standbyReplica.serverId,
              }),
            onDone: () => void replicas.refetch(),
          })
      : undefined;
  const reading = firstReading(db);
  const read = readOf(reading);
  const install = useOwnInstall(db);
  const clickHouse = db.engine === DatabaseEngine.CLICKHOUSE;
  const unprotected = db.readings.some((r) => r.checksNoOne);
  const plaintext = db.readings.some((r) => r.clickhousePasswordVerified && r.clickhousePlaintextPassword);
  const passwordVerified =
    db.readings.length > 0 && db.readings.every((r) => !r.unread && r.clickhousePasswordVerified && !r.checksNoOne);
  const unboundedLogs = db.readings.some((r) => r.clickhouseUnboundedLogs);
  return (
    <div className="database-overview">
      <DatabaseFailoverBanner
        db={db}
        failover={failover}
        refresh={() => void replicas.refetch()}
        onPromoteStandby={onPromoteStandby}
      />
      {reading && !read ? <UnreadNote db={db} reading={reading} /> : null}
      {clickHouse && (unprotected || plaintext) ? <ClickHousePasswordStatus db={db} unprotected={unprotected} /> : null}
      {clickHouse && unboundedLogs ? <ClickHouseLogsStatus db={db} /> : null}
      {!clickHouse && read?.checksNoOne ? <ChecksNoOne db={db} read={read} /> : null}
      <FromServer db={db} reading={reading} />
      <UpgradeNote db={db} />
      <DatabaseUpdate db={db} />
      {hasFleet ? <DatabaseLinkedApps db={db} /> : null}
      {db.engine === DatabaseEngine.MONGODB && read ? <MongoLine read={read} /> : null}
      <Numbers db={db} reading={reading} read={read} />
      <div id="connect" className="database-panels dw-card-row">
        <BackupsPanel db={db} />
        <ConnectionPanel db={db} read={read} replicas={replicas.data?.replicas ?? []} />
      </div>
      {(hasFleet && supportsReplicas(db.engine)) || replicas.data?.canDisablePrimaryReplication ? (
        <DatabaseReplicas
          db={db}
          replicas={replicas.data?.replicas ?? []}
          candidates={replicas.data?.candidates ?? []}
          failover={replicas.data?.failover}
          meshEnabled={hasFleet ? replicas.data?.meshEnabled : true}
          cacheAppendonly={replicas.data?.cacheAppendonly}
          canDisablePrimaryReplication={replicas.data?.canDisablePrimaryReplication ?? false}
          error={replicas.error}
          refresh={() => void replicas.refetch()}
        />
      ) : null}
      {!clickHouse || passwordVerified || db.externalAccess ? <ExternalAccess db={db} /> : null}
      <CompanionsPanel install={install} />
      {speaksSQL(db.engine) && db.engine !== DatabaseEngine.CLICKHOUSE && read ? <WhoIsIn db={db} read={read} /> : null}
      <DatabaseDanger db={db} />
    </div>
  );
}

function DatabaseLinkedApps({ db }: { db: Database }) {
  const links = useQuery(DatabaseService.method.listLinkReach, { serviceId: db.id }, { refetchInterval: 30_000 });
  const services = useServices().data;
  const service = services?.find((s) => s.id === db.id);
  const across = links.data?.links.filter((app) => app.reach.length > 0) ?? [];
  if (across.length === 0) return null;
  return (
    <Panel title={<Trans>Apps on other servers</Trans>}>
      <ul className="database-path-rows">
        {across.flatMap((app) => {
          const readers = linkReaders(app, services);
          return app.reach.map((r) => {
            const ports = r.ports.length > 0 ? r.ports : db.port ? [db.port] : [];
            return (
              <li key={`${app.environmentId}/${app.link}/${r.serverId}`} className="database-path-row">
                <div className="database-path-main">
                  <div className="database-path-names">
                    <LinkedAppNames readers={readers} />
                    {r.serverId ? (
                      <RefLink kind="server" id={r.serverId} look="plain">
                        {r.server}
                      </RefLink>
                    ) : (
                      r.server
                    )}
                  </div>
                  <span className="databases-muted">
                    {engineName(r.engine || db.engine)}
                    {ports.length > 0 ? (
                      <>
                        {" "}
                        ·{" "}
                        <Trans>
                          TCP <code>{ports.join(", ")}</code>
                        </Trans>
                      </>
                    ) : null}
                  </span>
                  <span className="databases-muted">
                    <LinkReachStatus
                      problem={r.problem}
                      port={r.problemPort}
                      rttMicros={r.rttMicros}
                      idle={<Trans>Not checked yet</Trans>}
                    />
                  </span>
                </div>
                {r.problem ? <DatabaseLinkAction db={db} reach={r} service={service} readers={readers} /> : null}
              </li>
            );
          });
        })}
      </ul>
    </Panel>
  );
}

function DatabaseLinkAction({
  db,
  reach,
  service,
  readers,
}: {
  db: Database;
  reach: LinkReach;
  service?: ServiceInfo;
  readers: ReturnType<typeof linkReaders>;
}) {
  const { t } = useLingui();
  const may = useMay();
  const { changeRun, restart } = useWorkloadControls();
  const where = { environment: db.resource?.scope ?? "" };
  const name = db.resource?.name ?? "";
  switch (reach.problem) {
    case LinkReachProblem.NOT_ANSWERED: {
      const resource = service?.resource;
      return service && resource ? (
        <Button
          size="sm"
          onClick={() => changeRun(resource, service.revision, true)}
          {...may(ChangeService.method.proposeChange, where).off}
        >
          <Trans>Start {name}</Trans>
        </Button>
      ) : null;
    }
    case LinkReachProblem.NO_PATH:
    case LinkReachProblem.TIMED_OUT:
      return (
        <RouterButtonLink to="/servers" size="sm">
          <Trans>Open private network</Trans>
        </RouterButtonLink>
      );
    case LinkReachProblem.REFUSED:
      return (
        <RouterButtonLink to="/apps/$serviceId/logs" params={{ serviceId: db.id }} size="sm">
          <Trans>Open {name}'s logs</Trans>
        </RouterButtonLink>
      );
    case LinkReachProblem.ADDRESS_TAKEN:
      return (
        <Button
          size="sm"
          onClick={() => restart(db.id, undefined, t`Redeploy ${name}`)}
          {...may(ChangeService.method.restartService, where).off}
        >
          <Trans>Redeploy {name}</Trans>
        </Button>
      );
    case LinkReachProblem.AGENT_OUTDATED:
      return <UpgradeAgentLink serverIds={[reach.serverId, reach.databaseServerId].filter(Boolean)} />;
    case LinkReachProblem.UNREADABLE: {
      // A shared link can feed several readers. Their own links above already open each one.
      const reader = readers.length === 1 ? readers[0] : undefined;
      return reader?.service ? (
        <RouterButtonLink to="/apps/$serviceId" params={{ serviceId: reader.service.id }} size="sm">
          <Trans>Open {reader.name}</Trans>
        </RouterButtonLink>
      ) : null;
    }
    default:
      return null;
  }
}

/** The first five people and services that can sign in, with the full list one step away. */
function WhoIsIn({ db, read }: { db: Database; read: DatabaseReading }) {
  const { t } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const users = read.users.filter((u) => !u.system);
  const shown = users.slice(0, 5);
  const own = read.databases.filter((d) => !d.system).length;
  const counts = [
    plural(users.length, { one: "# user", other: "# users" }),
    plural(own, { one: "# database of your own", other: "# databases of your own" }),
  ].join(" · ");
  const accessOf = (user: (typeof users)[number]) =>
    user.superuser ? t`Can do anything` : user.canSignIn ? t`Signs in` : t`Can't sign in`;
  return (
    <Panel
      title={t`Users`}
      flush={users.length > 0}
      className={cx(phone && users.length > 0 && "databases-phone")}
      actions={
        <RouterButtonLink to="/databases/$serviceId/users" params={{ serviceId: db.id }} size="sm" variant="ghost">
          <Trans>Open users</Trans>
        </RouterButtonLink>
      }
    >
      {users.length > 0 ? (
        phone ? (
          <>
            <span className="dw-sr">{counts}</span>
            {shown.map((user) => {
              const id = JSON.stringify([user.name, user.host, user.authDatabase]);
              return (
                <div key={id} className="databases-phone-row is-static">
                  <span className="databases-phone-text">
                    <span className="databases-phone-name databases-name">{user.name}</span>
                    <span className="databases-phone-sub">
                      <span>{accessOf(user)}</span>
                      {user.databases.length > 0 ? (
                        <>
                          <span aria-hidden="true">·</span>
                          <code>{user.databases.join(", ")}</code>
                        </>
                      ) : null}
                    </span>
                  </span>
                </div>
              );
            })}
          </>
        ) : (
          <Table
            caption={counts}
            className="database-users-table"
            density="compact"
            rows={shown.map((user) => ({
              ...user,
              id: JSON.stringify([user.name, user.host, user.authDatabase]),
            }))}
            rowKey="id"
            columns={[
              { key: "name", primary: true, header: t`User`, render: (user) => <code>{user.name}</code> },
              {
                key: "role",
                header: t`Access`,
                render: accessOf,
              },
              {
                key: "databases",
                header: t`Databases`,
                render: (user) => (user.databases.length > 0 ? <code>{user.databases.join(", ")}</code> : "—"),
              },
            ]}
          />
        )
      ) : (
        <p className="database-line">{t`No users yet`}</p>
      )}
    </Panel>
  );
}

/**
 * Deleting the database, as an app's danger zone has it: the last thing in its project takes the
 * project too, behind a switch that's on (ADR 0074). The users Dockwell made in it go with it, as
 * nothing else can hold them, and its service goes first, so their databases stay in its volume.
 */
function DatabaseDanger({ db }: { db: Database }) {
  const { t } = useLingui();
  const may = useMay();
  const service = useServices().data?.find((s) => s.id === db.id);
  const scope = db.resource?.scope ?? "";
  const { alongside } = useDatabaseDeleteUsers(db);
  if (!service) return null;
  return (
    <MayEdit offer={may(ChangeService.method.proposeChange, { environment: scope })}>
      <DangerZone
        service={service}
        title={t`Danger zone`}
        after="/databases"
        alongside={alongside}
        stays={
          <Trans>
            Stops it and removes its container. Its volume stays, with every database and user in it. You review a plan
            first.
          </Trans>
        }
      />
    </MayEdit>
  );
}

function ClickHousePasswordStatus({ db, unprotected }: { db: Database; unprotected: boolean }) {
  const { t } = useLingui();
  const transport = useTransport();
  const sheet = useChangeSheet();
  const may = useMay()(DatabaseService.method.changeDatabasePassword, { environment: db.resource?.scope ?? "" });
  return (
    <Callout
      tone="warning"
      title={unprotected ? t`ClickHouse takes no password` : t`ClickHouse stores a readable password in its data`}
      actions={
        <Button
          size="sm"
          {...may.off}
          onClick={() =>
            sheet.open({
              kind: "plan",
              make: () => createClient(DatabaseService, transport).changeDatabasePassword({ id: db.id }),
            })
          }
        >
          {unprotected ? t`Set a password` : t`Rotate password`}
        </Button>
      }
    >
      {unprotected ? t`Anyone who can reach it can sign in.` : t`Copies of its data can contain the password.`}
    </Callout>
  );
}

function ClickHouseLogsStatus({ db }: { db: Database }) {
  const { t } = useLingui();
  const transport = useTransport();
  const sheet = useChangeSheet();
  const may = useMay()(DatabaseService.method.boundClickHouseLogs, { environment: db.resource?.scope ?? "" });
  return (
    <Callout
      tone="warning"
      title={t`ClickHouse logs can fill its disk`}
      actions={
        <Button
          size="sm"
          {...may.off}
          onClick={() =>
            sheet.open({
              kind: "plan",
              make: () => createClient(DatabaseService, transport).boundClickHouseLogs({ id: db.id }),
            })
          }
        >
          {t`Limit log growth`}
        </Button>
      }
    >
      {t`The plan restarts ClickHouse with rotating warning logs and stops writing system log tables.`}
    </Callout>
  );
}

/**
 * A MongoDB that runs without --auth, as its image does with no root user set:
 * anything that reaches its port signs in as anyone.
 */
function ChecksNoOne({ db, read }: { db: Database; read: DatabaseReading }) {
  const { t } = useLingui();
  const engine = engineName(db.engine);
  const set = read.replicaSet;
  return (
    <Callout
      tone="warning"
      title={t`${engine} lets anyone in`}
      actions={
        <RouterButtonLink to="/apps/$serviceId/environment" params={{ serviceId: db.id }} size="sm">
          <Trans>Its environment</Trans>
        </RouterButtonLink>
      }
    >
      {set ? (
        <Trans>
          Give it a <code>--keyFile</code> every member of {set} shares, make a root user, then set{" "}
          <code>MONGO_INITDB_ROOT_USERNAME</code> and <code>MONGO_INITDB_ROOT_PASSWORD</code>.
        </Trans>
      ) : (
        <Trans>
          Make a root user in it, then set <code>MONGO_INITDB_ROOT_USERNAME</code> and{" "}
          <code>MONGO_INITDB_ROOT_PASSWORD</code>.
        </Trans>
      )}
    </Callout>
  );
}

/**
 * What MongoDB says of its upgrades and its backups, as facts on a line: the features
 * its data may use, and whether a backup is one moment and can come back into it.
 */
function MongoLine({ read }: { read: DatabaseReading }) {
  const { t } = useLingui();
  const features = read.featureCompatibility;
  const release = read.version.split(".").slice(0, 2).join(".");
  const set = read.replicaSet;
  const facts = [
    features && features !== release ? t`Data at ${features}'s features, which its next upgrade raises` : "",
    set
      ? t`Replica set ${set}: each backup is one moment, and can't be restored into a member yet`
      : t`Runs alone: a backup isn't one moment while something writes`,
  ].filter(Boolean);
  return <p className="database-line">{facts.join(" · ")}</p>;
}

/** On a database that runs on several servers, which one its numbers are from. */
function FromServer({ db, reading }: { db: Database; reading: DatabaseReading | undefined }) {
  const { t } = useLingui();
  const count = db.readings.length;
  if (count < 2 || !reading) return null;
  const server = reading.serverName;
  return (
    <p className="database-line">{t`Its numbers, databases and users are as ${server} says, one of the ${count} servers it runs on.`}</p>
  );
}

/** A newer release of the catalog entry it came from, and what upgrading does first. */
/**
 * What's newer than the image a database runs, as an app's page has it (ADR 0079). A
 * catalog install's says it in UpgradeNote, with what its plan backs up.
 */
function DatabaseUpdate({ db }: { db: Database }) {
  const service = useServices().data?.find((s) => s.id === db.id);
  if (!service || service.update?.source === UpdateSource.CATALOG || !offered(service.update)) return null;
  return <UpdateCard service={service} />;
}

function UpgradeNote({ db }: { db: Database }) {
  const { t } = useLingui();
  const install = useOwnInstall(db);
  const how = useBackupHow(db);
  const next = install?.upgrade?.version ?? "";
  // A release that can't be planned where it runs is no upgrade to take: the page's
  // header says why, on every tab, and a phone's, which has no room for it, here
  // (#771's review, M2).
  const unavailableOf = useUpgradeUnavailable();
  const unavailable = install ? unavailableOf(install) : "";
  const phone = useMediaQuery(PHONE_QUERY);
  if (!install?.upgrade || (unavailable && !phone)) return null;
  const engine = engineName(db.engine);
  const dumpOf = how.database || engine;
  const now = install.pin?.version ?? "";
  return (
    <Callout
      tone="info"
      title={next === now ? t`A change to how ${engine} ${now} runs is out` : t`${engine} ${next} is out`}
    >
      {unavailable
        ? `${unavailable}.`
        : db.engine === DatabaseEngine.CLICKHOUSE
          ? t`ClickHouse upgrades in place. Moving to a new major version requires a backup first.`
          : how.known && how.dump
            ? t`Its plan backs up the data with ${dumpOf}'s dump first; undoing it keeps the data as ${next} left it.`
            : t`Its plan backs up its volumes first; undoing it keeps the data as ${next} left it.`}
    </Callout>
  );
}

/** Whether Dockwell backs a database up: its data is in a volume Dockwell made. */
export function backsUp(db: Database): boolean {
  return db.volume !== "" && !db.volumeExternal && db.volumeId !== "";
}

/** Why a database has no backups, and what to do about it. */
export function NoBackups({ db, className }: { db: Database; className?: string }) {
  const { t } = useLingui();
  const volume = db.volume;
  return (
    <Panel title={t`Backups`} actions={<StatusBadge status="stopped" label={t`None`} />} className={className}>
      <p className="database-line">
        {db.volumeExternal ? (
          <Trans>
            Its data is in <code>{volume}</code>, a volume Dockwell didn't make, which it doesn't back up.
          </Trans>
        ) : (
          <Trans>Its data isn't in a volume, so it goes with its container.</Trans>
        )}
      </p>
      {db.volumeExternal ? null : (
        <div className="databases-panel-actions dw-card-footer">
          <RouterButtonLink to="/apps/$serviceId/settings" params={{ serviceId: db.id }} size="sm">
            <Trans>Give it a volume</Trans>
          </RouterButtonLink>
        </div>
      )}
    </Panel>
  );
}

/** Why the database said nothing of itself, with what follows from it. */
function UnreadNote({ db, reading }: { db: Database; reading: DatabaseReading }) {
  const { t } = useLingui();
  const engine = engineName(db.engine);
  return (
    <Callout tone="warning" title={t`${engine} didn't say how it is`}>
      {/* What Docker or the database said can run to a whole command line: its first clause, and the rest on asking. */}
      <span className="database-said">{gist(reading.unread)}</span>
      {gist(reading.unread) !== reading.unread ? (
        <details className="database-details">
          <summary>
            <Trans context="what a database or Docker said when it couldn't be read">What it said</Trans>
          </summary>
          <span className="database-said">{reading.unread}</span>
        </details>
      ) : null}
    </Callout>
  );
}

/**
 * The first sentence of what a database or Docker said, or its first clause, as what
 * follows can be a whole command line, with its first letter a capital.
 */
export function gist(said: string): string {
  const clause = said.split(/(?<=\.) |: /, 1)[0] ?? said;
  const short = clause.replace(/\.$/, "");
  return short.charAt(0).toUpperCase() + short.slice(1);
}

/** Its four numbers, as it said them a moment ago. Nothing keeps their history yet, so there's no trend. */
function Numbers({
  db,
  reading,
  read,
}: {
  db: Database;
  reading: DatabaseReading | undefined;
  read: DatabaseReading | undefined;
}) {
  const { t, i18n } = useLingui();
  const time = useTimeWords();
  const unreadWord = useUnreadWord();
  const phone = useMediaQuery(PHONE_QUERY);
  const locale = i18n.locale;
  const none = "—";
  const unreadCaption = read ? undefined : unreadWord(reading?.unread, reading?.serverId);
  const sql = speaksSQL(db.engine);
  const clickHouse = db.engine === DatabaseEngine.CLICKHOUSE;
  const connections = Number(read?.connections ?? 0n);
  const most = Number(read?.maxConnections ?? 0n);
  const [size, unit] = read ? splitBytes(formatBytes(read.sizeBytes, locale)) : [none, ""];
  const databases = read?.databases.length ?? 0;
  const keys = Number(read?.keys ?? 0n);
  const up = read ? time.span(Number(read.uptimeSeconds) * 1000) : "";
  const started = read?.readTime
    ? formatDateTime(new Date(timestampMs(read.readTime) - Number(read.uptimeSeconds) * 1000), locale)
    : "";
  const mostWords = most.toLocaleString(locale);
  const metrics: (MetricProps & { id: string })[] = [
    {
      id: "connections",
      label: t`Connections`,
      value: read ? connections.toLocaleString(locale) : none,
      unit: read && most > 0 ? t`of ${mostWords}` : undefined,
      caption: read ? (most > 0 ? t`The most it takes is ${mostWords}` : t`It sets no most`) : unreadCaption,
    },
    {
      id: "size",
      label: t({ message: "Size", context: "how much data" }),
      value: size,
      unit,
      caption: read
        ? sql
          ? plural(databases, { one: "On disk, in # database", other: "On disk, across # databases" })
          : plural(keys, { one: "In memory, with # key", other: "In memory, with # keys" })
        : unreadCaption,
    },
    {
      id: "cache",
      label: t`Cache hit`,
      value: read?.cacheHit !== undefined ? formatFixed(read.cacheHit * 100, 1, locale) : none,
      unit: read?.cacheHit !== undefined ? "%" : undefined,
      caption: read
        ? read.cacheHit !== undefined
          ? clickHouse
            ? t`Marks served from cache`
            : sql
              ? t`Reads served from memory`
              : t`Keys asked for that were there`
          : t`Nothing read yet`
        : unreadCaption,
    },
    {
      id: "up",
      label: t`Up for`,
      value: read ? up : none,
      caption: read ? (started ? t`Since ${started}` : undefined) : unreadCaption,
    },
  ];
  return (
    <div className={cx("metrics", phone && "is-compact")}>
      {metrics.map(({ id, caption, ...metric }) => (
        <div key={id} className="dw-panel metrics-panel">
          <Metric {...metric} caption={phone ? undefined : caption} />
        </div>
      ))}
    </div>
  );
}

/** "4.8" and "GB" of "4.8 GB", as a metric shows a number and its unit apart. */
function splitBytes(words: string): [string, string] {
  const i = words.lastIndexOf(" ");
  return i < 0 ? [words, ""] : [words.slice(0, i), words.slice(i + 1)];
}

/** How the database is backed up, and the way to take one now. */
function BackupsPanel({ db }: { db: Database }) {
  const { t, i18n } = useLingui();
  const policies = usePolicies().data?.policies ?? [];
  const destinations = useDestinations().data?.destinations ?? [];
  const backUpDaily = useBackUpDaily();
  const method = useMethodWord();
  const schedule = useScheduleWords();
  const time = useTimeWords();
  const { fleet } = useFleetView();
  const [taking, setTaking] = useState(false);
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { environment: db.resource?.scope ?? "" });
  const whole = useRestoreWhole();
  const restore = (backup: Backup) => whole.restore(backup);
  const engine = engineName(db.engine);
  const how = useBackupHow(db);
  const dumpOf = how.database || engine;
  const policy = policiesOf(db, policies)[0];
  const newest = db.newestBackup;
  const latest = db.latestBackup;
  const latestError = latest?.error ?? "";
  const servers = db.readings.map((r) => r.serverName).join(", ");
  const destination = policy?.spec?.destination ?? "";
  if (!backsUp(db)) return <NoBackups db={db} className="database-backups" />;
  const took =
    newest?.startedAt && newest.finishedAt
      ? time.span(timestampMs(newest.finishedAt) - timestampMs(newest.startedAt))
      : "";
  return (
    <Panel
      title={t`Backups`}
      actions={
        policy ? (
          <StatusBadge status="healthy" label={t`On schedule`} />
        ) : (
          <StatusBadge status="stopped" label={t`Only by hand`} />
        )
      }
      className="database-backups"
    >
      <dl className="databases-facts">
        <div className="databases-fact">
          <dt>{t`How`}</dt>
          <dd>
            {db.engine === DatabaseEngine.CLICKHOUSE ? (
              t`A volume copy can contain partial writes`
            ) : !how.known ? (
              how.failed ? (
                t`Its server didn't say`
              ) : (
                <Skeleton width={200} inline />
              )
            ) : how.dump ? (
              t`${dumpOf}'s own dump, while it runs: nothing stops`
            ) : (
              t`A copy of its files, which stops it a moment`
            )}
          </dd>
        </div>
        <div className="databases-fact">
          <dt>{t`When`}</dt>
          <dd className="databases-fact-inline">
            {policy?.spec ? (
              schedule(policy.spec)
            ) : (
              <>
                <span>{t`Not scheduled`}</span>
                <span className="databases-muted" aria-hidden="true">
                  ·
                </span>
                <button
                  type="button"
                  className="databases-inline-act"
                  disabled={!mayPlan.allowed}
                  title={mayPlan.reason || undefined}
                  onClick={() =>
                    backUpDaily(
                      [{ id: db.volumeId, name: db.volume, environment: db.resource?.scope ?? "" }],
                      destinations,
                    )
                  }
                >
                  <Trans>Back up daily</Trans>
                </button>
              </>
            )}
          </dd>
        </div>
        <div className="databases-fact">
          <dt>{t`Newest`}</dt>
          <dd>
            {newest?.startedAt ? (
              <>
                <When at={timestampDate(newest.startedAt)} />
                {[" ", method(newest.method, newest.database), formatBytes(newest.sizeBytes, i18n.locale), took]
                  .filter(Boolean)
                  .join(" · ")}
              </>
            ) : (
              t`None yet`
            )}
          </dd>
        </div>
        {latest ? (
          <div className="databases-fact">
            <dt>{t`Since`}</dt>
            <dd>{latestError ? t`The last one failed: ${latestError}` : t`One is running now`}</dd>
          </div>
        ) : null}
        <div className="databases-fact">
          <dt>{t`Kept on`}</dt>
          <dd>
            {destination
              ? t`${servers}, and sealed on ${destination}`
              : fleet
                ? t`${servers}, unencrypted`
                : t`This server's disk, unencrypted`}
          </dd>
        </div>
      </dl>
      <div className="databases-panel-actions dw-card-footer">
        <Button size="sm" icon="archive" onClick={() => setTaking(true)}>
          <Trans>Back up now</Trans>
        </Button>
        {newest?.onServer ? (
          <Button
            size="sm"
            variant="ghost"
            icon="undo"
            onClick={() => restore(newest)}
            {...may(BackupService.method.restoreBackup, { environment: newest.environmentId }).off}
          >
            <Trans>Restore the newest</Trans>
          </Button>
        ) : null}
        <RouterButtonLink to="/databases/$serviceId/backups" params={{ serviceId: db.id }} variant="ghost" size="sm">
          <Trans>All its backups</Trans>
        </RouterButtonLink>
      </div>
      {taking ? (
        <BackUpSheet
          volumes={[{ id: db.volumeId, name: db.volume, environment: db.resource?.scope ?? "" }]}
          chosen={db.volumeId}
          onClose={() => setTaking(false)}
        />
      ) : null}
      {whole.confirming}
    </Panel>
  );
}

/**
 * Everything an app needs to connect, to copy rather than read: where it answers, as
 * whom, and the password, masked until it's revealed with a passkey (ADR 0022), with a
 * connection string that holds them all.
 */
function ConnectionPanel({
  db,
  read,
  replicas,
}: {
  db: Database;
  read: DatabaseReading | undefined;
  replicas: DatabaseReplica[];
}) {
  const { t } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const ready = replicas.filter((r) => r.state === "streaming" && r.host);
  const [readFrom, setReadFrom] = useState("");
  const standby = ready.find((r) => r.serverId === readFrom);
  const endpoint = standby ? { ...db, host: standby.host, port: standby.port } : db;
  const places = usePlaces();
  const service = useServices().data?.find((s) => s.id === db.id);
  const environment = db.resource?.scope ?? "";
  const place = places.label(environment);
  const published = (service ? appOf(service) : undefined)?.ports.find((p) => p.containerPort === db.port);
  const secret = db.passwordSecret;
  const variables = useQuery(
    VariableService.method.listVariables,
    { environment },
    { enabled: secret !== "" && environment !== "" },
  );
  const secretId = variables.data?.variables.find((v) => v.secret && v.name === secret)?.id ?? "";
  const reveals = useReveals();
  const shown = secretId ? reveals.get(secretId) : {};
  const may = useMay();
  const where = { environment };
  const revealOff = may(VariableService.method.revealSecret, where).off.off;
  const sql = speaksSQL(db.engine);
  const sheet = useChangeSheet();
  const transport = useTransport();
  // A new password, generated by the control plane, in the database and its secret at once (ADR 0038).
  const changePassword = () =>
    sheet.open({
      kind: "plan",
      make: () => createClient(DatabaseService, transport).changeDatabasePassword({ id: db.id }),
      onClose: () => {
        if (secretId) reveals.hide(secretId);
      },
    });
  const items: ConnectionItem[] = [
    {
      label: t`Host`,
      value: endpoint.host,
      hint: standby ? t`Private network, read-only` : place ? t`From apps in ${place}` : t`From apps beside it`,
    },
    ...(db.engine === DatabaseEngine.CLICKHOUSE
      ? [
          { label: t`HTTP port`, value: String(db.httpPort || 8123) },
          { label: t`Native port`, value: String(db.port) },
        ]
      : [{ label: t`Port`, value: String(endpoint.port) }]),
    // One that checks no one has no user to sign in as.
    ...(sql && firstUser(db, read) && !read?.checksNoOne ? [{ label: t`User`, value: firstUser(db, read) }] : []),
    ...(published && !standby
      ? [
          {
            label: t`On the server`,
            value: `${published.hostIp && published.hostIp !== "0.0.0.0" ? published.hostIp : "127.0.0.1"}:${published.hostPort}`,
            hint:
              published.hostIp === "127.0.0.1" ? t`From this server alone` : t`From anywhere that reaches this server`,
          },
        ]
      : []),
  ];
  const targetPicker =
    ready.length > 0 ? (
      <SelectField
        aria-label={t`Connection target`}
        title={standby ? t`Replica on ${standby.serverName}` : t`Primary`}
        className="database-target-select"
        size={phone ? "lg" : "sm"}
        value={standby?.serverId ?? ""}
        options={[
          { value: "", label: t`Primary` },
          ...ready.map((r) => ({ value: r.serverId, label: t`Replica on ${r.serverName}` })),
        ]}
        onChange={(event) => setReadFrom(event.target.value)}
      />
    ) : undefined;
  return (
    <ConnectionCard
      className="database-connection"
      actions={targetPicker}
      items={items}
      secret={
        secret && !read?.checksNoOne
          ? {
              label: t`Password`,
              value: shown.value,
              busy: shown.busy ?? false,
              problem: shown.problem ?? (variables.error ? sentence(variables.error) : undefined),
              hint: (
                <Trans>
                  Kept in the secret <code>{secret}</code>
                </Trans>
              ),
              revealOff,
              // MongoDB keeps its root user's password in its data, which a new secret doesn't change.
              action:
                db.engine === DatabaseEngine.MONGODB ? undefined : (
                  <Button
                    size="sm"
                    variant="ghost"
                    onClick={changePassword}
                    {...may(DatabaseService.method.changeDatabasePassword, where).off}
                  >
                    <Trans>Change password</Trans>
                  </Button>
                ),
              onReveal: () => {
                if (secretId) reveals.reveal(secretId);
              },
              onHide: () => {
                if (secretId) reveals.hide(secretId);
              },
            }
          : undefined
      }
      note={
        read?.checksNoOne
          ? t`It takes no password, as it checks no one.`
          : !secret && sql && db.engine !== DatabaseEngine.CLICKHOUSE
            ? t`Its password is in its own environment, sealed, so it has no secret to reveal.`
            : undefined
      }
      connectionString={{
        label: db.engine === DatabaseEngine.CLICKHOUSE ? t`HTTP connection URL` : t`Connection string`,
        build: (password) => {
          const url = connectionURL(endpoint, read, password);
          if (!standby || !url || db.engine !== DatabaseEngine.POSTGRESQL) return url;
          return `${url}${url.includes("?") ? "&" : "?"}target_session_attrs=read-only`;
        },
      }}
    />
  );
}
