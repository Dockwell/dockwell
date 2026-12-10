// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeState, DatabaseEngine, DatabaseService, LinkPart, type ServiceInfo } from "@dockwell/api";
import {
  Button,
  Callout,
  cx,
  Icon,
  Loading,
  PHONE_QUERY,
  SelectField,
  Sheet,
  SkeletonField,
  useMediaQuery,
} from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type FormEvent, useEffect, useMemo, useRef, useState } from "react";

import { reasonOf, sentence } from "../../lib/errors";
import { RouterButtonLink } from "../../lib/links";
import { onApple } from "../../lib/platform";
import { useMay } from "../auth/may";
import { type Opening, PlanView } from "../changes/ChangeSheet";
import {
  engineAndVersion,
  firstReading,
  firstUser,
  isCacheEngine,
  readOf,
  supportsReplicas,
  useDatabases,
} from "../databases/useDatabases";
import { useFleetView } from "../servers/useFleet";
import { ReadFailed } from "../shell/ReadFailed";
import { RefLink } from "../shell/RefLink";
import { useAllVariables } from "../variables/VariablesPage";
import { environmentOf, nameOf } from "./app";
import {
  appNames,
  candidates,
  databaseHosts,
  databaseRunsBeside,
  holds,
  PARTS,
  passwordGuess,
  secretPart,
  serversOf,
  suggested,
} from "./connectDatabase";
import { usePlaces, useServices } from "./useServices";

import "./Apps.css";

/** The choice of a new database, named for the app. */
const NEW = "";
/** The fields a refusal can name, by its reason's end, as invalid_user. */
const FIELDS = ["id", "database", "user", "password_secret", "sets"] as const;
type Field = (typeof FIELDS)[number];
/** A name the link doesn't set. */
const UNSET = String(LinkPart.UNSPECIFIED);

/**
 * Connects an app from no catalog entry to a PostgreSQL, MySQL or MariaDB that
 * Dockwell runs, as one plan (ADR 0084, Connect a database). One choice a line,
 * defaults first: the server, the one in the app's own environment first; a new
 * database for the app, or one the server has, which keeps its data where it is,
 * signing in as a user there with the password the app holds now; and which of
 * the app's names the link sets, suggested from their names.
 */
export function ConnectDatabaseSheet({
  service,
  preset,
  onClose,
  onAddVariable,
}: {
  service: ServiceInfo;
  /** What's chosen already, as a database's Users tab opens it for one of its users (#798). */
  preset?: { server: string; database?: string; user?: string; password?: string };
  onClose: () => void;
  /** Closes the sheet for the Environment tab's own form, with its key ready to type. */
  onAddVariable: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const phone = useMediaQuery(PHONE_QUERY);
  const client = useMemo(() => createClient(DatabaseService, transport), [transport]);
  const may = useMay();
  const places = usePlaces();
  const name = nameOf(service);
  const environment = environmentOf(service);
  const databases = useDatabases(true);
  const hasFleet = (useFleetView().servers?.length ?? 0) > 1;
  const store = useAllVariables(environment);
  const services = useServices().data;
  const placements = useMemo(() => new Map(services?.map((item) => [item.id, item])), [services]);
  // Only a server in a project where the person may make its user: a developer or more.
  const servers = useMemo(
    () =>
      candidates(databases.data?.databases ?? [], service, hasFleet, placements).filter(
        (db) => may(DatabaseService.method.connectDatabase, { environment: db.resource?.scope ?? "" }).allowed,
      ),
    [databases.data, service, hasFleet, placements, may],
  );
  const names = useMemo(() => appNames(service, store.data?.variables), [service, store.data]);
  const [picked, setServer] = useState<string | undefined>(preset?.server);
  const server = servers.find((db) => db.id === picked) ?? servers[0];
  const replicaRows = useQuery(
    DatabaseService.method.listDatabaseReplicas,
    { id: server?.id ?? "" },
    { enabled: hasFleet && supportsReplicas(server?.engine) && server?.resource?.scope === environment, retry: false },
  );
  const replicas = replicaRows.data?.replicas.filter((r) => r.state === "streaming") ?? [];
  const [readFrom, setReadFrom] = useState("");
  const cache = isCacheEngine(server?.engine);
  const hosts = server ? databaseHosts(server, placements.get(server.id)) : [];
  const remote = server !== undefined && !databaseRunsBeside(hosts, serversOf(service));
  const needsReplica = cache;
  const mongo = server?.engine === DatabaseEngine.MONGODB;
  const replicaSet = mongo && remote && server.readings.some((r) => r.replicaSet);
  const remoteServer = remote && hosts.length === 1 ? hosts[0] : undefined;
  const readReplica = replicas.find((r) => r.serverId === readFrom) ?? (needsReplica ? replicas[0] : undefined);
  const has = holds(server);
  const clickHouse = server?.engine === DatabaseEngine.CLICKHOUSE;
  const hasAdminPassword = Boolean(
    server?.readings.length &&
      server.readings.every((r) => r.clickhousePasswordVerified && !r.checksNoOne && !r.unread),
  );
  const [wantsAdministrator, setAdministrator] = useState(false);
  const administrator = !remote && (wantsAdministrator || (clickHouse && !hasAdminPassword));
  const dedicated = clickHouse && !administrator;
  const accounts = dedicated ? (readOf(firstReading(server))?.users ?? []).filter((u) => u.resourceId) : [];
  const availableDatabases = mongo ? [] : dedicated ? accounts.flatMap((u) => u.databases) : has.databases;
  const [pickedDatabase, setDatabase] = useState(preset?.database ?? NEW);
  const database = mongo
    ? NEW
    : clickHouse && !availableDatabases.includes(pickedDatabase)
      ? !dedicated && availableDatabases.includes("default")
        ? "default"
        : dedicated
          ? NEW
          : (availableDatabases[0] ?? NEW)
      : pickedDatabase;
  const [user, setUser] = useState<string | undefined>(preset?.user);
  const [password, setPassword] = useState<string | undefined>(preset?.password);
  const [chosen, setParts] = useState<Map<string, LinkPart>>();
  const allowedPart = (part: LinkPart) =>
    (part !== LinkPart.NATIVE_PORT || clickHouse) &&
    (part !== LinkPart.KEY_PREFIX || cache) &&
    (part !== LinkPart.PASSWORD || !clickHouse || dedicated || Boolean(server?.passwordSecret));
  const parts = new Map([...(chosen ?? suggested(names))].filter(([, part]) => allowedPart(part)));
  const existing = database !== NEW;
  const signsInAs =
    user ?? (has.users.includes(has.owners.get(database) ?? "") ? has.owners.get(database) : has.users[0]) ?? "";
  const passwordIn = password ?? passwordGuess(names);
  // Checking takes an admin where the server's environment is protected; otherwise
  // the plan checks it as it applies.
  const mayCheck = may(DatabaseService.method.checkDatabaseSignIn, {
    environment: server?.resource?.scope ?? "",
  }).allowed;
  const maySetPassword = may(DatabaseService.method.changeDatabasePassword, {
    environment: server?.resource?.scope ?? "",
  });
  const signIn = useSignInCheck(client, {
    on: !cache && !clickHouse && mayCheck && existing && server !== undefined && signsInAs !== "" && passwordIn !== "",
    id: server?.id ?? "",
    user: signsInAs,
    database,
    appProject: places.environments.find((e) => e.id === environment)?.scope ?? "",
    appEnvironment: environment,
    passwordSecret: passwordIn,
  });
  const refused = existing && (signIn.state === "no" || signIn.state === "admin" || signIn.state === "noRights");
  const secrets = names.filter((n) => n.secret);
  const [busy, setBusy] = useState(false);
  const [errors, setErrors] = useState<Partial<Record<Field, string>>>({});
  const [failure, setFailure] = useState<string>();
  const [plan, setPlan] = useState<Opening>();
  const field = useRef<HTMLSelectElement>(null);
  const place = (scope: string | undefined) => places.environments.find((e) => e.id === scope)?.label ?? "";
  const partWord: Record<number, string> = {
    [LinkPart.HOST]: t`Host`,
    [LinkPart.PORT]: clickHouse ? t`HTTP port` : t`Port`,
    [LinkPart.NATIVE_PORT]: t`Native port`,
    [LinkPart.ADDRESS]: t`Host and port`,
    [LinkPart.DATABASE]: t({ message: "Database name", context: "what a variable holds" }),
    [LinkPart.USER]: t`User`,
    [LinkPart.PASSWORD]: t`Password`,
    [LinkPart.URL]: t`Connection URL`,
    [LinkPart.KEY_PREFIX]: t`Key prefix`,
  };
  const setsAny = [...parts.values()].some((p) => p !== LinkPart.UNSPECIFIED);
  const loading = databases.isPending || store.isPending;
  const failed = [databases, store].find((query) => query.isError && !query.data);
  const canReview =
    !loading &&
    !failed &&
    !!server &&
    setsAny &&
    !replicaSet &&
    !refused &&
    (!needsReplica || !!readReplica) &&
    (!clickHouse || (administrator ? !!database : hasAdminPassword));

  const ask = async (event?: FormEvent) => {
    event?.preventDefault();
    if (busy || !server || !canReview) return;
    setBusy(true);
    setErrors({});
    setFailure(undefined);
    const sets: Record<string, LinkPart> = {};
    for (const [n, p] of parts) if (p !== LinkPart.UNSPECIFIED) sets[n] = p;
    try {
      const res = await client.connectDatabase({
        id: server.id,
        app: name,
        appProject: places.environments.find((e) => e.id === environment)?.scope ?? "",
        appEnvironment: environment,
        database: cache ? "" : database,
        user: cache
          ? ""
          : dedicated
            ? (accounts.find((u) => u.databases.includes(database))?.name ?? "")
            : !clickHouse && existing
              ? signsInAs
              : "",
        dedicatedUser: dedicated,
        replicaServer: readReplica?.serverId ?? "",
        passwordSecret: !cache && !clickHouse && existing ? passwordIn : "",
        sets,
      });
      if (res.change) {
        const change = res.change;
        setPlan({
          kind: "plan",
          make: () => Promise.resolve({ change }),
          retryLabel: t`Choose again`,
          onDone: onClose,
          onClose: (after) => {
            if (!after || after.state === ChangeState.PLANNED || after.state === ChangeState.FAILED) setPlan(undefined);
            else onClose();
          },
        });
      }
    } catch (err) {
      const reason = reasonOf(err);
      const at = reason.slice("invalid_".length);
      if (reason.startsWith("invalid_") && FIELDS.includes(at as Field)) setErrors({ [at as Field]: sentence(err) });
      else if (reason === "mongodb_topology")
        setFailure(t`Choose a standalone MongoDB or a MongoDB router for a link across servers`);
      else if (reason === "mongodb_srv")
        setFailure(t`Use a mongodb:// URL with a host and port, or choose a database beside the app`);
      else setFailure(sentence(err));
    }
    setBusy(false);
  };

  return (
    <Sheet
      open
      over={plan ? <PlanView opening={plan} /> : undefined}
      initialFocusRef={field}
      title={t`Connect ${name} to a database`}
      subtitle={t`Its values come from the link, and follow the database`}
      onClose={onClose}
      className={cx("app-sheet", phone && "is-phone")}
      footer={
        <>
          <span className="dw-sheet-note">
            <Icon name="commit" size={14} />
            <Trans>Nothing changes until you apply the plan</Trans>
          </span>
          <Button variant="ghost" size={phone ? "lg" : "md"} onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button
            variant="primary"
            size={phone ? "lg" : "md"}
            loading={busy}
            disabled={!canReview}
            kbd={phone ? undefined : onApple() ? "⌘↵" : "Ctrl ↵"}
            onClick={() => void ask()}
          >
            <Trans>Review plan</Trans>
          </Button>
        </>
      }
    >
      <form
        className="app-form"
        aria-label={t`Connect a database`}
        onSubmit={(event) => void ask(event)}
        onKeyDown={(event) => {
          if (event.key === "Enter" && (event.metaKey || event.ctrlKey)) void ask(event);
        }}
      >
        {failure ? <Callout tone="critical">{failure}</Callout> : null}
        {failed ? (
          <ReadFailed
            title={t`Can't load database choices`}
            error={failed.error}
            onRetry={() => void failed.refetch()}
            retrying={failed.isFetching}
          />
        ) : loading ? (
          <Loading label={t`Loading database choices`} className="app-connect-loading">
            <SkeletonField />
            <SkeletonField />
            <SkeletonField />
          </Loading>
        ) : servers.length === 0 ? (
          <Callout
            tone="info"
            title={
              hasFleet
                ? t`No database in this fleet`
                : t`No database on ${service.deployments[0]?.serverName ?? t`its server`}`
            }
            actions={
              <RouterButtonLink to="/databases" size="sm" onClick={onClose}>
                <Trans>Open Databases</Trans>
              </RouterButtonLink>
            }
          >
            <Trans>It connects to PostgreSQL, MySQL, MariaDB, MongoDB or ClickHouse managed by Dockwell.</Trans>
          </Callout>
        ) : server ? (
          <>
            <SelectField
              ref={field}
              label={t`Database server`}
              value={server.id}
              error={errors.id}
              options={servers.map((db) => ({
                value: db.id,
                label: [
                  db.resource?.name ?? "",
                  engineAndVersion(db),
                  hasFleet
                    ? databaseHosts(db, placements.get(db.id))
                        .map((host) => host.serverName || host.serverId)
                        .join(", ")
                    : "",
                  db.resource?.scope === environment ? "" : place(db.resource?.scope),
                ]
                  .filter(Boolean)
                  .join(" · "),
              }))}
              onChange={(event) => {
                setServer(event.target.value);
                setReadFrom("");
                setDatabase(NEW);
                setUser(undefined);
                setErrors({});
              }}
            />
            {remoteServer || server.port || server.httpPort ? (
              <p className="app-connect-caption">
                {remoteServer ? (
                  <Trans>
                    On{" "}
                    <RefLink kind="server" id={remoteServer.serverId} look="plain">
                      {remoteServer.serverName || remoteServer.serverId}
                    </RefLink>
                  </Trans>
                ) : null}
                {remoteServer && (server.port || server.httpPort) ? " · " : null}
                {clickHouse && server.httpPort && server.port ? (
                  <Trans>
                    HTTP port <code>{server.httpPort}</code> · Native port <code>{server.port}</code>
                  </Trans>
                ) : server.port || server.httpPort ? (
                  <Trans>
                    Port <code>{server.port || server.httpPort}</code>
                  </Trans>
                ) : null}
              </p>
            ) : null}
            {replicaSet ? (
              <Callout tone="warning" title={t`MongoDB uses a replica set`}>
                <Trans>Choose a standalone MongoDB or a MongoDB router for a link across servers</Trans>
              </Callout>
            ) : null}
          </>
        ) : null}
        {!loading && !failed && server && !replicaSet ? (
          <>
            {replicas.length ? (
              <SelectField
                label={t`Reads from`}
                value={readReplica?.serverId ?? ""}
                hint={readReplica ? t`This connection is read-only` : undefined}
                options={[
                  ...(needsReplica ? [] : [{ value: "", label: t`Primary` }]),
                  ...replicas.map((r) => ({ value: r.serverId, label: t`Replica on ${r.serverName}` })),
                ]}
                onChange={(event) => setReadFrom(event.target.value)}
              />
            ) : null}
            {clickHouse ? (
              <SelectField
                label={t`Access`}
                value={administrator ? "administrator" : "app"}
                options={[
                  { value: "app", label: t`User for this app`, disabled: !hasAdminPassword },
                  { value: "administrator", label: t`Database administrator`, disabled: remote },
                ]}
                onChange={(event) => {
                  setAdministrator(event.target.value === "administrator");
                  setDatabase(NEW);
                  setErrors({});
                }}
              />
            ) : null}
            {clickHouse && !hasAdminPassword ? (
              <Callout
                tone="info"
                actions={
                  <Button
                    size="sm"
                    {...maySetPassword.off}
                    onClick={() =>
                      setPlan({
                        kind: "plan",
                        make: () => client.changeDatabasePassword({ id: server.id }),
                        onClose: () => setPlan(undefined),
                      })
                    }
                  >
                    <Trans>Set a password</Trans>
                  </Button>
                }
              >
                <Trans>Set an administrator password to give this app its own user.</Trans>
              </Callout>
            ) : null}
            {!cache ? (
              <SelectField
                label={t`Database`}
                value={database}
                error={errors.database}
                hint={existing ? t`Its data stays where it is` : undefined}
                options={[
                  ...(!clickHouse || dedicated ? [{ value: NEW, label: t`A new one for ${name}` }] : []),
                  ...availableDatabases.map((d) => ({ value: d, label: d })),
                ]}
                onChange={(event) => {
                  setDatabase(event.target.value);
                  setUser(undefined);
                  setErrors({});
                }}
              />
            ) : null}
            {needsReplica && !replicaRows.isPending && !replicas.length ? (
              <Callout
                tone="info"
                title={t`No streaming replica`}
                actions={
                  <Link
                    to="/databases/$serviceId"
                    params={{ serviceId: server.id }}
                    hash="replicas"
                    className="dw-link"
                    onClick={onClose}
                  >
                    <Trans>Add a replica</Trans>
                  </Link>
                }
              >
                <Trans>This app needs a streaming replica for its read-only connection.</Trans>
              </Callout>
            ) : null}
            {clickHouse && administrator ? (
              <p className="app-connect-caption">
                <Trans>
                  Administrator <code>{firstUser(server, readOf(firstReading(server)))}</code> can read and change every
                  database. Only one app link can use this administrator.
                </Trans>
              </p>
            ) : null}
            {existing && !cache && !clickHouse ? (
              <>
                <SelectField
                  label={t`Signs in as`}
                  value={signsInAs}
                  error={
                    errors.user ??
                    (signIn.state === "admin"
                      ? t`${signsInAs} reaches past ${database}, as the server's administrator does, so it reaches every app's data. Give ${name} a new database of its own.`
                      : signIn.state === "noRights"
                        ? t`${signsInAs} has no rights in ${database}, so ${name} couldn't use it. Pick the user that owns it.`
                        : undefined)
                  }
                  hint={t`Never its administrator`}
                  options={has.users.map((u) => ({ value: u, label: u }))}
                  onChange={(event) => setUser(event.target.value)}
                />
                {signIn.state === "admin" ? (
                  <Button
                    size="sm"
                    variant="secondary"
                    className="app-connect-fix"
                    onClick={() => {
                      setDatabase(NEW);
                      setUser(undefined);
                    }}
                  >
                    <Trans>Use a new database</Trans>
                  </Button>
                ) : null}
                <SelectField
                  label={t`Its password is in`}
                  value={passwordIn}
                  error={
                    errors.password_secret ??
                    (signIn.state === "no"
                      ? t`${signsInAs} doesn't sign in with ${passwordIn}, so ${name} couldn't reach its data. Pick the secret that holds its password.`
                      : undefined)
                  }
                  hint={
                    signIn.state === "checking" ? (
                      t`Checking it signs in`
                    ) : signIn.state === "ok" ? (
                      <span className="app-connect-ok">
                        <Icon name="check" size={14} />
                        <Trans>Signs in</Trans>
                      </span>
                    ) : signIn.state === "error" ? (
                      <span title={signIn.said}>
                        <Trans>Couldn't check now. The plan checks it as it applies.</Trans>
                      </span>
                    ) : mayCheck ? undefined : (
                      t`Checked as the plan applies`
                    )
                  }
                  mono
                  options={[
                    ...(passwordIn ? [] : [{ value: "", label: t`Pick a secret` }]),
                    ...secrets.map((s) => ({ value: s.name, label: s.name })),
                  ]}
                  onChange={(event) => setPassword(event.target.value)}
                />
              </>
            ) : null}
            <fieldset
              className="app-connect-sets"
              aria-describedby={errors.sets ? "app-connect-sets-error" : undefined}
            >
              <legend className="dw-text-label">
                <Trans>What {name} reads</Trans>
              </legend>
              {names.map((n) => (
                <SelectField
                  key={n.name}
                  label={n.name}
                  mono
                  size="sm"
                  value={String(parts.get(n.name) ?? LinkPart.UNSPECIFIED)}
                  options={[
                    { value: UNSET, label: t`Not set` },
                    ...[...PARTS, LinkPart.KEY_PREFIX]
                      .filter((p) => allowedPart(p) && (n.secret || !secretPart(p)))
                      .map((p) => ({
                        value: String(p),
                        label: partWord[p] ?? "",
                      })),
                  ]}
                  onChange={(event) => {
                    const next = new Map(parts);
                    next.set(n.name, Number(event.target.value) as LinkPart);
                    setParts(next);
                  }}
                />
              ))}
              {names.length === 0 && !loading ? (
                <p className="app-connect-caption">
                  <Trans>{name} reads no variable or secret of its environment.</Trans>{" "}
                  <Button size="sm" variant="secondary" onClick={onAddVariable}>
                    <Trans>Add a variable</Trans>
                  </Button>
                </p>
              ) : null}
              {errors.sets ? (
                <p id="app-connect-sets-error" className="dw-field-error" role="alert">
                  {errors.sets}
                </p>
              ) : null}
            </fieldset>
          </>
        ) : null}
        <button type="submit" hidden />
      </form>
    </Sheet>
  );
}

/** How the check of a sign-in stands, as the sheet shows it. */
interface SignInCheck {
  state: "idle" | "checking" | "ok" | "no" | "admin" | "noRights" | "error";
  said: string;
}

/** How long a choice waits for another before it's checked, so changing several checks once. */
const CHECK_AFTER_MS = 400;

/**
 * Checks, as each is chosen, that the user signs in with the password the app's
 * secret holds, from another host, as taking it on does, so no one learns at apply
 * that it's wrong (ADR 0084). Only the latest choice's answer counts.
 */
function useSignInCheck(
  client: ReturnType<typeof createClient<typeof DatabaseService>>,
  ask: {
    on: boolean;
    id: string;
    user: string;
    database: string;
    appProject: string;
    appEnvironment: string;
    passwordSecret: string;
  },
): SignInCheck {
  const [check, setCheck] = useState<SignInCheck>({ state: "idle", said: "" });
  const { on, id, user, database, appProject, appEnvironment, passwordSecret } = ask;
  useEffect(() => {
    if (!on) {
      setCheck({ state: "idle", said: "" });
      return;
    }
    let current = true;
    setCheck({ state: "checking", said: "" });
    const timer = setTimeout(() => {
      client
        .checkDatabaseSignIn({ id, user, database, appProject, appEnvironment, passwordSecret })
        .then((res) => {
          if (!current) return;
          if (res.administrator) setCheck({ state: "admin", said: "" });
          else if (res.signsIn && res.noRights) setCheck({ state: "noRights", said: "" });
          else setCheck({ state: res.signsIn ? "ok" : "no", said: res.said });
        })
        .catch((err: unknown) => {
          if (current) setCheck({ state: "error", said: sentence(err) });
        });
    }, CHECK_AFTER_MS);
    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [client, on, id, user, database, appProject, appEnvironment, passwordSecret]);
  return check;
}
