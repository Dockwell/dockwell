// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  type Change,
  ChangeService,
  ChangeState,
  ConnectionService,
  DatabaseService,
  type EnvironmentVariable,
  PreviewService,
  PreviewSharedValueKind,
} from "@dockwell/api";
import {
  Button,
  Callout,
  CopyButton,
  cx,
  Icon,
  Loading,
  Panel,
  PHONE_QUERY,
  Sheet,
  Skeleton,
  Switch,
  Table,
  type TableColumn,
  Tag,
  TextField,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import {
  type FormEvent,
  type ReactNode,
  type SetStateAction,
  useCallback,
  useEffect,
  useId,
  useMemo,
  useRef,
  useState,
} from "react";

import { sentence } from "../../lib/errors";
import { onApple } from "../../lib/platform";
import { useTimeWords } from "../../lib/time";
import { useActorWords } from "../activity/actor";
import { MayEdit } from "../auth/MayEdit";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { ConnectCustomSheet } from "../connections/ConnectCustomSheet";
import { ConnectStorageSheet } from "../connections/ConnectStorageSheet";
import { type LinkedName, useLinkedNames, usePartWords } from "../connections/useConnections";
import { useControlPlaneNow } from "../servers/useFleet";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import { EmptyState } from "../shell/EmptyState";
import { RevealsProvider, useReveals } from "../variables/useReveal";
import { OwnHiddenValue, SecretValue, useAllVariables } from "../variables/VariablesPage";
import { useApp } from "./AppContext";
import { environmentOf, isMoving, mayRestartApp, nameOf } from "./app";
import { ConnectDatabaseSheet } from "./ConnectDatabaseSheet";
import { envCountWords } from "./envCounts";
import {
  alsoRestarts,
  cantMakeSecret,
  cantShare,
  type EnvEdit,
  type EnvRow,
  envCounts,
  envEdits,
  envRows,
} from "./envEdit";
import { parseEnv, validEnvName } from "./form";
import { usePlaces, useServices } from "./useServices";
import { useWorkloadControls } from "./workload";

/**
 * What one app runs with, to change: the variables and secrets of its
 * environment it uses, by the names it sees them under, and what its own spec
 * sets. A new value is the app's own, shown as it is, or a secret of its
 * environment the app uses, which takes a passkey to reveal; one its
 * environment has already can be used as it is, and one of its own made shared
 * in a step. Nothing changes until a plan is reviewed and applied: each edit
 * waits in the list, and Review plan plans them together. No response carries a
 * secret's value, or one of the app's own that may be a secret, so those are
 * hidden, and an edit keeps what it doesn't change without reading it back
 * (ADR 0081).
 */
export function AppEnvironment({ changeFirst }: { changeFirst?: string | undefined } = {}) {
  const { t } = useLingui();
  const { service, state } = useApp();
  const phone = useMediaQuery(PHONE_QUERY);
  const sheet = useChangeSheet();
  const transport = useTransport();
  const places = usePlaces();
  const name = nameOf(service);
  const environment = environmentOf(service);
  const projectId = places.place(environment)?.scope ?? "";
  const store = useAllVariables(environment);
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { environment });
  const mayListSharedValues = may(PreviewService.method.listPreviewSharedValues, { environment });
  const maySharePreview = may(PreviewService.method.sharePreviewValue, { environment });
  const sharedValuesQuery = useQuery(
    PreviewService.method.listPreviewSharedValues,
    { project: projectId, environment },
    { enabled: mayListSharedValues.allowed && projectId !== "" && environment !== "" },
  );
  const previewSharedSet = useMemo(() => {
    const set = new Set<string>();
    for (const v of sharedValuesQuery.data?.values ?? []) {
      const k =
        v.kind === PreviewSharedValueKind.SECRET
          ? "secret"
          : v.kind === PreviewSharedValueKind.VARIABLE
            ? "variable"
            : v.kind === PreviewSharedValueKind.CONNECTION
              ? "connection"
              : "";
      if (k) set.add(`${k}:${v.name}`);
    }
    return set;
  }, [sharedValuesQuery.data]);
  // A secret it uses reveals here as on Variables, with a passkey, for a minute.
  const reveals = useReveals(environment);
  const [pending, setPending] = useDraft(service.id);
  const [previewShareError, setPreviewShareError] = useState<string | null>(null);
  const redeploy = mayRestartApp(service, state, may);
  const { restart } = useWorkloadControls();
  // While the plan sheet is open, it has the keyboard: ⌘↵ there applies.
  const reviewing = useRef(false);
  const [changing, setChanging] = useState<string | undefined>(changeFirst);
  const [importing, setImporting] = useState(false);
  const [connecting, setConnecting] = useState(false);
  // Counts the asks to type a new variable's key, from the Connect a database sheet.
  const [askedForKey, setAskedForKey] = useState(0);
  const mayConnect = useMay()(DatabaseService.method.connectDatabase, { environment });
  const [storing, setStoring] = useState(false);
  const mayStore = useMay()(ConnectionService.method.connectStorage, { environment });
  const [mapping, setMapping] = useState(false);
  const mayMap = useMay()(ConnectionService.method.connectCustom, { environment });
  const rows = useMemo(() => envRows(service, pending, store.data?.variables), [service, pending, store.data]);
  const moving = isMoving(state);
  const readable = service.spec !== undefined;

  const put = useCallback(
    (edit: EnvEdit) => {
      setPending((was) => new Map(was).set(edit.name, edit));
    },
    [setPending],
  );
  const revert = useCallback(
    (key: string) =>
      setPending((was) => {
        const next = new Map(was);
        next.delete(key);
        return next;
      }),
    [setPending],
  );

  const review = useCallback(() => {
    if (pending.size === 0 || moving) return;
    const only = pending.size === 1 ? [...pending.values()][0] : undefined;
    const key = only?.name ?? "";
    const summary =
      only?.op === "add" || only?.op === "use"
        ? t`Add ${key} to ${name}`
        : only?.op === "change"
          ? t`Change ${key} on ${name}`
          : only?.op === "share"
            ? t`Make ${key} on ${name} a shared variable`
            : only?.op === "secret"
              ? t`Make ${key} on ${name} a secret`
              : only?.op === "remove"
                ? t`Remove ${key} from ${name}`
                : t`Change the environment of ${name}`;
    reviewing.current = true;
    sheet.open({
      kind: "propose",
      summary,
      edits: envEdits(service, pending, store.data?.variables),
      onClose: (change: Change | undefined) => {
        reviewing.current = false;
        // Applied, or applying: what was pending is the app's now, or on its way.
        if (change && (change.state === ChangeState.APPLIED || change.state === ChangeState.APPLYING)) {
          setPending(new Map());
        }
      },
      fix: (reason) =>
        reason === "plan_stale"
          ? t`${name} changed after you started. Close this and review your edits again: they apply to what it is now.`
          : undefined,
    });
  }, [pending, moving, service, sheet, name, t, setPending, store.data]);

  // ⌘↵ or Ctrl ↵ reviews what's pending, from anywhere on the page.
  useEffect(() => {
    if (pending.size === 0) return;
    const onKey = (event: KeyboardEvent) => {
      // The plan sheet takes the key once it's open: there it applies, and here it would plan again.
      const inDialog = event.target instanceof Element && event.target.closest('[role="dialog"]') !== null;
      if (event.defaultPrevented || inDialog || reviewing.current) return;
      if (event.key === "Enter" && (onApple() ? event.metaKey : event.ctrlKey)) {
        event.preventDefault();
        review();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [pending.size, review]);

  const counts = useCountsWords(rows);
  // Applying asks for a passkey if anything it restarts is as good as root: this app,
  // or another that uses a value this changes, as the plan reads them.
  const apps = useServices().data;
  const others = alsoRestarts(service, rows);
  const asRoot = (s: { hostAccess: readonly { sameAsRoot: boolean }[] } | undefined) =>
    s?.hostAccess.some((a) => a.sameAsRoot) ?? false;
  const root = [
    ...(asRoot(service) ? [name] : []),
    ...others.filter((o) => asRoot(apps?.find((s) => s.id === o.id))).map((o) => o.name),
  ];
  // Names a link sets read from a connection: they change there, not here.
  const linked = useLinkedNames(environment, service);
  const togglePreviewShare = useCallback(
    async (row: EnvRow, nextShared: boolean) => {
      if (!row.now) return;
      const fromConn = linkOf(row, linked);
      let kind: PreviewSharedValueKind;
      let targetName: string;
      if (fromConn) {
        // L1: share or unshare the backing connection directly from the source environment's view.
        kind = PreviewSharedValueKind.CONNECTION;
        targetName = fromConn.connection;
      } else if (row.now.kind === "secret") {
        kind = PreviewSharedValueKind.SECRET;
        targetName = row.now.from;
      } else if (row.now.kind === "variable") {
        kind = PreviewSharedValueKind.VARIABLE;
        targetName = row.now.from;
      } else {
        // L2: scope service-level hidden inline variables by service/KEY.
        kind = PreviewSharedValueKind.VARIABLE;
        targetName = `${name}/${row.name}`;
      }
      setPreviewShareError(null);
      try {
        const client = createClient(PreviewService, transport);
        const res = await client.sharePreviewValue({
          id: environment,
          project: projectId,
          kind,
          name: targetName,
          shared: nextShared,
        });
        if (res.change?.id) {
          sheet.open({
            kind: "change",
            id: res.change.id,
            onClose: () => {
              void sharedValuesQuery.refetch();
            },
          });
        } else {
          void sharedValuesQuery.refetch();
        }
      } catch (err) {
        setPreviewShareError(sentence(err));
      }
    },
    [environment, linked, name, projectId, sheet, sharedValuesQuery, transport],
  );

  const columns = useColumns(
    phone,
    service.id,
    name,
    store.isPending,
    store.data?.variables,
    linked,
    previewSharedSet,
    maySharePreview.allowed,
    {
      change: (row) => setChanging(row.name),
      remove: (row) => put({ op: "remove", name: row.name }),
      share: (row) => put({ op: "share", name: row.name, value: row.now?.value ?? "" }),
      secret: (row) => put({ op: "secret", name: row.name }),
      show: (row, value) => put({ op: "change", name: row.name, value }),
      revert,
      togglePreviewShare: (row, next) => void togglePreviewShare(row, next),
    },
  );

  if (!readable) {
    return (
      <Callout tone="warning" title={t`${name}'s spec can't be read`}>
        {service.specUnreadable}
      </Callout>
    );
  }

  return (
    <RevealsProvider value={reveals}>
      <div className="app-environment">
        {service.meshName ? (
          <div className="app-env-head">
            <span className="app-env-mesh-name">
              <Trans>
                Reach {name} at <code>{service.meshName}</code>
              </Trans>
            </span>
            <CopyButton text={service.meshName} label={t`Copy private name`} copiedLabel={t`Private name copied`} />
          </div>
        ) : null}
        {service.meshDnsNeedsRedeploy && redeploy.offered ? (
          <Callout
            tone="info"
            title={t`Private names need a redeploy`}
            actions={
              <Button
                variant="secondary"
                size="sm"
                onClick={() => restart(service.id, undefined, t`Redeploy ${name} for private names`)}
                {...redeploy.grant.off}
              >
                <Trans>Redeploy</Trans>
              </Button>
            }
          >
            <Trans>Redeploy {name} so it can reach other apps by their private names.</Trans>
          </Callout>
        ) : null}
        {previewShareError ? (
          <Callout tone="critical" title={t`Can't update preview sharing`}>
            {previewShareError}
          </Callout>
        ) : null}
        {/* For someone who may not plan here, it's there to read, with why (ADR 0059). */}
        <MayEdit offer={mayPlan}>
          <div className="app-env-head">
            <span className="app-env-counts">{counts}</span>
            <span className="app-env-spacer" />
            {phone ? (
              // Three buttons don't fit a phone's line, so they're one menu there (#795).
              <ActionMenu
                label={t`Import or connect`}
                actions={[
                  {
                    id: "import",
                    icon: "upload",
                    label: t`Import .env`,
                    disabled: store.data === undefined,
                    onSelect: () => setImporting(true),
                  },
                  {
                    id: "database",
                    icon: "database",
                    label: t`Connect a database`,
                    disabled: moving,
                    off: mayConnect.allowed ? undefined : mayConnect.reason || undefined,
                    onSelect: () => setConnecting(true),
                  },
                  {
                    id: "custom",
                    icon: "link",
                    label: t`Add from a connection`,
                    disabled: moving,
                    off: mayMap.allowed ? undefined : mayMap.reason || undefined,
                    onSelect: () => setMapping(true),
                  },
                  {
                    id: "storage",
                    icon: "archive",
                    label: t`Connect storage`,
                    disabled: moving,
                    off: mayStore.allowed ? undefined : mayStore.reason || undefined,
                    onSelect: () => setStoring(true),
                  },
                ]}
              />
            ) : (
              <>
                <Button
                  variant="ghost"
                  icon="upload"
                  disabled={store.data === undefined}
                  onClick={() => setImporting(true)}
                >
                  <Trans>Import .env</Trans>
                </Button>
                <Button
                  variant="secondary"
                  icon="database"
                  disabled={moving}
                  off={mayConnect.allowed ? undefined : mayConnect.reason || undefined}
                  onClick={() => setConnecting(true)}
                >
                  <Trans>Connect a database</Trans>
                </Button>
                <Button
                  variant="secondary"
                  icon="link"
                  disabled={moving}
                  off={mayMap.allowed ? undefined : mayMap.reason || undefined}
                  onClick={() => setMapping(true)}
                >
                  <Trans>Add from a connection</Trans>
                </Button>
                <Button
                  variant="secondary"
                  icon="archive"
                  disabled={moving}
                  off={mayStore.allowed ? undefined : mayStore.reason || undefined}
                  onClick={() => setStoring(true)}
                >
                  <Trans>Connect storage</Trans>
                </Button>
              </>
            )}
          </div>

          {store.error ? (
            <Callout
              tone="warning"
              title={t`Can't read the environment's variables and secrets`}
              actions={
                <Button
                  size="sm"
                  variant="secondary"
                  icon="refresh"
                  loading={store.isFetching}
                  onClick={() => void store.refetch()}
                >
                  <Trans>Try again</Trans>
                </Button>
              }
            >
              {sentence(store.error)} <Trans>Their values stay hidden, and Add waits until they load.</Trans>
            </Callout>
          ) : null}

          <AddForm
            key={changing ?? "add"}
            name={name}
            rows={rows}
            store={store.data?.variables}
            reading={store.data === undefined}
            changing={rows.find((row) => row.name === changing)}
            askedForKey={askedForKey}
            onAdd={put}
            onDone={() => setChanging(undefined)}
          />

          {rows.length === 0 ? (
            // With nothing set, a table would be four column heads over one sentence, and a lone one on a phone.
            <EmptyState icon="key" title={t`No variables yet`}>
              <Trans>It runs with only what its image sets.</Trans>
            </EmptyState>
          ) : (
            <Panel flush>
              {phone ? (
                // A phone stacks each one, as a table's columns don't fit (#795).
                <ul className="app-env-phone-list" aria-label={t`Environment variables of ${name}`}>
                  {rows.map((row) => (
                    <li
                      key={row.name}
                      className={cx("app-env-phone-row", row.pending?.op === "remove" && "app-env-removed")}
                    >
                      {columns[0]?.render?.({ ...row, id: row.name })}
                    </li>
                  ))}
                </ul>
              ) : (
                <Table
                  columns={columns}
                  rows={rows.map((row) => ({ ...row, id: row.name }))}
                  rowClassName={(row) => (row.pending?.op === "remove" ? "app-env-removed" : undefined)}
                  density="compact"
                  caption={t`Environment variables of ${name}`}
                />
              )}
            </Panel>
          )}

          <p className="app-note">
            <Trans>
              Shared values change in{" "}
              <Link to="/variables" search={{ environment, app: service.id }}>
                Variables
              </Link>
              , for every app that uses them.
            </Trans>
          </p>
        </MayEdit>
        {pending.size > 0 ? (
          <PendingBar
            name={name}
            pending={pending}
            others={others.map((o) => o.name)}
            root={root}
            moving={moving}
            phone={phone}
            onDiscard={() => setPending(new Map())}
            onReview={review}
          />
        ) : null}

        {connecting ? (
          <ConnectDatabaseSheet
            service={service}
            onClose={() => setConnecting(false)}
            onAddVariable={() => {
              setConnecting(false);
              setChanging(undefined);
              setAskedForKey((n) => n + 1);
            }}
          />
        ) : null}

        {mapping ? <ConnectCustomSheet service={service} onClose={() => setMapping(false)} /> : null}

        {storing ? <ConnectStorageSheet service={service} onClose={() => setStoring(false)} /> : null}

        {importing ? (
          <ImportSheet
            rows={rows}
            store={store.data?.variables ?? []}
            onClose={() => setImporting(false)}
            onImport={(edits) => {
              setPending((was) => {
                const next = new Map(was);
                for (const edit of edits) next.set(edit.name, edit);
                return next;
              });
              setImporting(false);
            }}
          />
        ) : null}
      </div>
    </RevealsProvider>
  );
}

/**
 * Edits not yet planned, by app, kept while the panel is open, so leaving the tab
 * and coming back finds them. Never stored anywhere, as a secret's value may be
 * among them, so a reload loses them, and the page asks before one.
 */
const drafts = new Map<string, ReadonlyMap<string, EnvEdit>>();

/** Forgets every app's edits not yet planned, as a test starts from none. */
export function forgetDrafts(): void {
  drafts.clear();
}

function useDraft(
  id: string,
): [ReadonlyMap<string, EnvEdit>, (next: SetStateAction<ReadonlyMap<string, EnvEdit>>) => void] {
  const [state, setState] = useState(() => ({ id, pending: drafts.get(id) ?? new Map<string, EnvEdit>() }));
  const pending = state.id === id ? state.pending : (drafts.get(id) ?? new Map<string, EnvEdit>());
  const set = useCallback(
    (next: SetStateAction<ReadonlyMap<string, EnvEdit>>) =>
      setState((was) => {
        const from = was.id === id ? was.pending : (drafts.get(id) ?? new Map<string, EnvEdit>());
        const value = typeof next === "function" ? next(from) : next;
        if (value.size === 0) drafts.delete(id);
        else drafts.set(id, value);
        return { id, pending: value };
      }),
    [id],
  );
  // A reload would lose them, so the browser asks first.
  useEffect(() => {
    if (pending.size === 0) return;
    const onLeave = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener("beforeunload", onLeave);
    return () => window.removeEventListener("beforeunload", onLeave);
  }, [pending.size]);
  return [pending, set];
}

/** "3 variables · 1 secret · 2 set on this app", for what it has now. */
function useCountsWords(rows: readonly EnvRow[]): string {
  let plain = 0;
  let secrets = 0;
  for (const row of rows) {
    if (row.now?.kind === "secret") secrets++;
    else if (row.now?.kind === "variable" || row.now?.kind === "own") plain++;
  }
  return envCountWords(plain, secrets);
}

const MARK: Record<EnvEdit["op"], string> = { add: "+", use: "+", change: "~", share: "~", secret: "~", remove: "−" };

/** The runtime owns PORT; the app's environment can't override it. */
function runtimePort(row: EnvRow): boolean {
  return row.now?.kind === "runtime" && row.name === "PORT";
}

/** What a row's actions do. */
interface RowActions {
  change: (row: EnvRow) => void;
  remove: (row: EnvRow) => void;
  share: (row: EnvRow) => void;
  /** Makes one of the app's own a secret, with the value it has. */
  secret: (row: EnvRow) => void;
  /** Shows one of the app's own that was hidden, with the value a passkey revealed. */
  show: (row: EnvRow, value: string) => void;
  revert: (name: string) => void;
  /** Marks or unmarks a saved value as "Shared with previews" (ADR 0139). */
  togglePreviewShare: (row: EnvRow, nextShared: boolean) => void;
}

function previewShareKey(row: EnvRow, serviceName: string, linked: ReadonlyMap<string, LinkedName>): string | null {
  if (!row.now || row.pending) return null;
  const fromConn = linkOf(row, linked);
  if (fromConn) return `connection:${fromConn.connection}`;
  if (row.now.kind === "secret") return `secret:${row.now.from}`;
  if (row.now.kind === "variable") return `variable:${row.now.from}`;
  if (row.now.kind === "own") return `variable:${serviceName}/${row.name}`;
  return null;
}

/** The link to a connection a row's name reads through, if any: one of the environment's, not changed here. */
function linkOf(row: EnvRow, linked: ReadonlyMap<string, LinkedName>): LinkedName | undefined {
  const now = row.now;
  if (row.pending || !now || (now.kind !== "variable" && now.kind !== "secret")) return undefined;
  return linked.get(now.from);
}

function useColumns(
  phone: boolean,
  service: string,
  serviceName: string,
  loading: boolean,
  store: readonly EnvironmentVariable[] | undefined,
  linked: ReadonlyMap<string, LinkedName>,
  previewShared: ReadonlySet<string>,
  canShareWithPreviews: boolean,
  on: RowActions,
): TableColumn<EnvRow & { id: string }>[] {
  const { t } = useLingui();
  const shareOff = useShareOff();
  const secretOff = useSecretOff();
  const partWord = usePartWords();
  const value = (row: EnvRow) => {
    const from = linkOf(row, linked);
    // A value read through a link has none of its own here: it's the connection's part.
    if (from && !row.stored?.value) {
      return row.now?.kind === "secret" ? (
        <Masked label={from.customField || partWord[from.part]} />
      ) : (
        <span className="app-muted">{from.customField || partWord[from.part]}</span>
      );
    }
    return <Value row={row} loading={loading} service={service} onShow={(v) => on.show(row, v)} />;
  };
  const source = (row: EnvRow) => <Source row={row} from={linkOf(row, linked)} />;
  const key = (row: EnvRow) => {
    const op = row.pending?.op;
    const said =
      op === "add" || op === "use"
        ? t`added, not applied`
        : op === "change" || op === "share" || op === "secret"
          ? t`changed, not applied`
          : op === "remove"
            ? t`removed, not applied`
            : "";
    const psKey = previewShareKey(row, serviceName, linked);
    const isPreviewShared = psKey !== null && previewShared.has(psKey);
    return (
      <span className="app-env-key">
        <span aria-hidden="true" className={cx("app-env-mark", op && `is-${op}`)}>
          {op ? MARK[op] : "·"}
        </span>
        <code className="app-env-name">{row.name}</code>
        {isPreviewShared ? <Tag>{t`Shared with previews`}</Tag> : null}
        {said ? <span className="dw-sr">, {said}</span> : null}
      </span>
    );
  };
  const actions = (row: EnvRow) => {
    const name = row.name;
    const psKey = previewShareKey(row, serviceName, linked);
    const sharedNow = psKey !== null && previewShared.has(psKey);
    // Its connection's page changes it, or disconnects the link, but admins can toggle
    // preview sharing for the connection directly from this source environment (L1).
    if (linkOf(row, linked)) {
      return (
        <span className="app-env-actions">
          {canShareWithPreviews && psKey !== null ? (
            <Button
              className="app-env-act-preview-share"
              size="sm"
              variant="ghost"
              icon="branch"
              aria-label={sharedNow ? t`Stop sharing ${name} with previews` : t`Share ${name} with previews`}
              title={sharedNow ? t`Stop sharing with previews` : t`Share with previews`}
              onClick={() => on.togglePreviewShare(row, !sharedNow)}
            />
          ) : null}
        </span>
      );
    }
    return row.pending ? (
      <span className="app-env-actions">
        <Button
          className="app-env-act-remove"
          size="sm"
          variant="ghost"
          icon="undo"
          aria-label={t`Revert ${name}`}
          onClick={() => on.revert(row.name)}
        />
      </span>
    ) : (
      <span className="app-env-actions">
        {runtimePort(row) ? null : (
          <Button
            className="app-env-act-edit"
            size="sm"
            variant="ghost"
            icon="edit"
            aria-label={t`Change ${name}`}
            onClick={() => on.change(row)}
          />
        )}
        {row.now?.kind === "own" && row.now.value !== undefined ? (
          <Button
            className="app-env-act-share"
            size="sm"
            variant="ghost"
            icon="layers"
            aria-label={t`Make ${name} shared`}
            onClick={() => on.share(row)}
            off={shareOff(cantShare(row, store), name) || undefined}
          />
        ) : row.now?.kind === "own" ? (
          // One that's hidden may be a secret: it becomes one, with the value it has, unread.
          <Button
            className="app-env-act-share"
            size="sm"
            variant="ghost"
            icon="lock"
            aria-label={t`Make ${name} a secret`}
            onClick={() => on.secret(row)}
            off={secretOff(cantMakeSecret(row, store), name) || undefined}
          />
        ) : null}
        {canShareWithPreviews && psKey !== null ? (
          <Button
            className="app-env-act-preview-share"
            size="sm"
            variant="ghost"
            icon="branch"
            aria-label={sharedNow ? t`Stop sharing ${name} with previews` : t`Share ${name} with previews`}
            title={sharedNow ? t`Stop sharing with previews` : t`Share with previews`}
            onClick={() => on.togglePreviewShare(row, !sharedNow)}
          />
        ) : null}
        {row.now?.kind === "runtime" ? null : (
          <Button
            className="app-env-act-remove"
            size="sm"
            variant="ghost"
            icon="trash"
            aria-label={t`Remove ${name}`}
            onClick={() => on.remove(row)}
          />
        )}
      </span>
    );
  };
  // A phone's row: the key, then its value and where it's from beneath, and its actions one menu (#795).
  const menu = (row: EnvRow) => {
    const name = row.name;
    const psKey = previewShareKey(row, serviceName, linked);
    const sharedNow = psKey !== null && previewShared.has(psKey);
    if (linkOf(row, linked)) {
      if (!canShareWithPreviews || psKey === null) return null;
      return (
        <ActionMenu
          label={t`Actions for ${name}`}
          actions={[
            {
              id: "preview-share",
              icon: "branch",
              label: sharedNow ? t`Stop sharing with previews` : t`Share with previews`,
              onSelect: () => on.togglePreviewShare(row, !sharedNow),
            },
          ]}
        />
      );
    }
    if (row.pending) return actions(row);
    const items: MenuAction[] = [];
    if (!runtimePort(row)) items.push({ id: "change", icon: "edit", label: t`Change`, onSelect: () => on.change(row) });
    if (row.now?.kind === "own" && row.now.value !== undefined)
      items.push({
        id: "share",
        icon: "layers",
        label: t`Make it shared`,
        off: shareOff(cantShare(row, store), name) || undefined,
        onSelect: () => on.share(row),
      });
    else if (row.now?.kind === "own")
      items.push({
        id: "secret",
        icon: "lock",
        label: t`Make it a secret`,
        off: secretOff(cantMakeSecret(row, store), name) || undefined,
        onSelect: () => on.secret(row),
      });
    if (canShareWithPreviews && psKey !== null) {
      items.push({
        id: "preview-share",
        icon: "branch",
        label: sharedNow ? t`Stop sharing with previews` : t`Share with previews`,
        onSelect: () => on.togglePreviewShare(row, !sharedNow),
      });
    }
    if (row.now?.kind !== "runtime")
      items.push({ id: "remove", icon: "trash", label: t`Remove`, danger: true, onSelect: () => on.remove(row) });
    return <ActionMenu label={t`Actions for ${name}`} actions={items} />;
  };
  if (phone) {
    return [
      {
        key: "who",
        primary: true,
        header: t`Key`,
        render: (row) => (
          <>
            <span className="app-env-phone-head">
              {key(row)}
              {menu(row)}
            </span>
            <span className="app-env-phone-value">{value(row)}</span>
            <span className="app-env-source">{source(row)}</span>
          </>
        ),
      },
    ];
  }
  return [
    { key: "name", primary: true, header: t`Key`, width: "28%", render: key },
    { key: "value", header: t`Value`, render: value },
    { key: "source", header: t`Source`, width: 200, muted: true, render: source },
    { key: "updated", header: t`Updated`, width: 160, render: (row) => <Updated row={row} /> },
    { key: "more", header: <span className="dw-sr">{t`Actions`}</span>, width: 112, align: "right", render: actions },
  ];
}

/** Why an own value can't be made shared, in words, or "" when it can. */
function useShareOff(): (why: ReturnType<typeof cantShare>, name: string) => string {
  const { t } = useLingui();
  return (why, name) =>
    why === "secret"
      ? t`The environment has a secret ${name} already. Rename one to share this.`
      : why === "other"
        ? t`The environment has a variable ${name} with another value. Rename one to share this.`
        : why === "reading"
          ? t`Waits until the environment's variables and secrets load.`
          : "";
}

/** Why one of the app's own values can't be made a secret, in words, or "" when it can. */
function useSecretOff(): (why: ReturnType<typeof cantMakeSecret>, name: string) => string {
  const { t } = useLingui();
  return (why, name) =>
    why === "secret"
      ? t`The environment has a secret ${name} already. Rename one to keep this as a secret.`
      : why === "variable"
        ? t`The environment has a variable ${name} already. Rename one to keep this as a secret.`
        : why === "reading"
          ? t`Waits until the environment's variables and secrets load.`
          : "";
}

/** Dots for a value no one reads here. */
function Masked({ label }: { label?: ReactNode }) {
  const { t } = useLingui();
  return (
    <span className="app-env-masked-row">
      <span className="app-env-masked" role="img" aria-label={t`Hidden`}>
        ••••••••••••
      </span>
      {label ? <span className="app-muted">{label}</span> : null}
    </span>
  );
}

function Value({
  row,
  loading,
  service,
  onShow,
}: {
  row: EnvRow;
  loading: boolean;
  service: string;
  onShow: (value: string) => void;
}) {
  const { t } = useLingui();
  const edit = row.pending;
  const kind = edit?.op === "add" || edit?.op === "use" ? (edit.secret ? "secret" : "variable") : row.now?.kind;
  if (edit?.op === "remove") return <span className="app-muted">{t`Removed`}</span>;
  if (edit?.op === "add") {
    // Its Source says it's a new secret.
    return kind === "secret" ? <Masked /> : <code className="app-env-to">{edit.value}</code>;
  }
  if (edit?.op === "share") return <code className="app-env-value">{edit.value}</code>;
  if (edit?.op === "secret") return <Masked />;
  if (edit?.op === "change") {
    if (kind === "secret" || edit.secret || edit.hidden) return <Masked label={t`New value`} />;
    const from = kind === "variable" ? row.stored?.value : (row.now?.value ?? row.runtimeValue);
    return (
      <span className="app-env-diff">
        {from === undefined ? (
          <span className="app-env-masked" role="img" aria-label={t`Hidden`}>
            ••••
          </span>
        ) : (
          <code className="app-env-from">{from}</code>
        )}
        <Icon name="arrow-right" size={12} />
        <code className="app-env-to">{edit.value}</code>
      </span>
    );
  }
  if (kind === "own") {
    // One that may be a secret reveals with a passkey, as a secret does, and can be said to be none.
    return row.now?.value === undefined ? (
      <OwnHiddenValue service={service} name={row.name} onShow={onShow} />
    ) : (
      <code className="app-env-value">{row.now.value}</code>
    );
  }
  if (kind === "runtime") return <code className="app-env-value">{row.runtimeValue}</code>;
  if (row.stored) {
    if (row.stored.secret) return <SecretValue variable={row.stored} />;
    return <code className="app-env-value">{row.stored.value}</code>;
  }
  if (kind === "secret") return <Masked />;
  if (loading) {
    return (
      <Loading label={t`Loading value`}>
        <Skeleton text="code-sm" width={96} inline />
      </Loading>
    );
  }
  return <span className="app-muted">{t`Not loaded`}</span>;
}

function Source({ row, from: link }: { row: EnvRow; from?: LinkedName | undefined }) {
  const { t } = useLingui();
  if (link) {
    const connection = link.connection;
    return (
      <Link to="/connections/$name" params={{ name: connection }} className="dw-link">
        {t`From ${connection}`}
      </Link>
    );
  }
  const edit = row.pending;
  if (edit?.op === "add") return <>{edit.secret ? t`New secret` : t`Set on this app`}</>;
  if (edit?.op === "share") return <>{t`Shared variable`}</>;
  if (edit?.op === "secret") return <>{t`New secret`}</>;
  if (edit?.op === "change" && edit.secret) return <>{t`New secret`}</>;
  if (edit?.op === "use") {
    const from = edit.from;
    return <>{edit.secret ? t`Secret ${from}` : t`Variable ${from}`}</>;
  }
  const now = row.now;
  if (!now) return null;
  if (now.kind === "runtime" && edit?.op === "change") return <>{t`Set on this app`}</>;
  const from = now.from;
  const named = from !== now.name;
  switch (now.kind) {
    case "variable":
      return <>{named ? t`Variable ${from}` : t`Variable`}</>;
    case "secret":
      return <>{named ? t`Secret ${from}` : t`Secret`}</>;
    case "own":
      return <>{t`Set on this app`}</>;
    case "runtime":
      return <>{t`Set by its runtime`}</>;
  }
}

function Updated({ row }: { row: EnvRow }) {
  const { t } = useLingui();
  const words = useTimeWords();
  const actor = useActorWords();
  const now = useControlPlaneNow(60_000);
  if (row.pending) return <span className="app-muted">{t`Not applied`}</span>;
  const stored = row.stored;
  if (!stored) return <span className="app-muted">—</span>;
  // Who, as Activity says it: a person by name, and a token the CLI made by where it ran.
  const by = stored.updatedBy ? actor(stored.updatedBy) : undefined;
  return (
    <span className="app-env-updated">
      {by ? <span title={by.full === by.name ? undefined : by.full}>{by.name}</span> : null}
      {stored.updateTime ? <span className="app-muted">{words.ago(timestampDate(stored.updateTime), now)}</span> : null}
    </span>
  );
}

interface AddFormProps {
  name: string;
  rows: readonly EnvRow[];
  store: readonly EnvironmentVariable[] | undefined;
  /** What the environment has isn't read yet, or couldn't be: a new name waits for it. */
  reading: boolean;
  /** The row whose value is changing; a new one when unset. */
  changing: EnvRow | undefined;
  /** Grows each time something asks for a new variable's key: the key field takes focus. */
  askedForKey: number;
  onAdd: (edit: EnvEdit) => void;
  onDone: () => void;
}

/**
 * Adds a value or a secret, or gives one the app has a new value. Neither
 * plans anything yet: each waits in the list for Review plan. A name the app
 * has is changed in its row; one its environment has already is used as it is,
 * rather than changed for every app that uses it. One of the app's own changes
 * as its own, shown, or as a secret: one that's hidden starts as a secret, as
 * it may be one.
 */
function AddForm({ name: app, rows, store, reading, changing, askedForKey, onAdd, onDone }: AddFormProps) {
  const { t } = useLingui();
  const [key, setKey] = useState(changing?.name ?? "");
  // One of its own that's shown starts from what it is; anything else, from nothing.
  const [value, setValue] = useState(changing?.now?.kind === "own" ? (changing.now.value ?? "") : "");
  const own = changing?.now?.kind === "own" || (changing?.now?.kind === "runtime" && !runtimePort(changing));
  const [secret, setSecret] = useState(changing?.now?.kind === "own" && changing.now.value === undefined);
  const [error, setError] = useState<string>();
  const [inStore, setInStore] = useState<EnvironmentVariable>();
  const suggestions = useId();
  const valueField = useRef<HTMLInputElement>(null);
  const keyField = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (askedForKey > 0) keyField.current?.focus();
  }, [askedForKey]);

  useEffect(() => {
    if (changing) valueField.current?.focus();
  }, [changing]);

  const unused = (store ?? []).filter((v) => !rows.some((row) => row.name === v.name));
  // What the environment has is offered as the key is typed, and one named takes Use in Add's
  // place, as it is, with nothing to type (#797).
  const match = changing ? undefined : unused.find((v) => v.name === key.trim());
  const matchName = match?.name ?? "";

  const submit = (event: FormEvent) => {
    event.preventDefault();
    setInStore(undefined);
    if (changing) {
      const target = changing.name;
      if (own && secret) {
        // A secret goes into the environment, where one of that name would be changed for every app.
        const there = store?.find((v) => v.name === target);
        if (there) {
          setError(
            there.secret
              ? t`The environment has a secret ${target} already. Rename one to keep this as a secret.`
              : t`The environment has a variable ${target} already. Rename one to keep this as a secret.`,
          );
          return;
        }
        if (value === "") {
          setError(t`A secret needs a value.`);
          valueField.current?.focus();
          return;
        }
      }
      onAdd(own ? { op: "change", name: target, value, secret } : { op: "change", name: target, value });
      onDone();
      return;
    }
    if (match) {
      takeStored(match);
      return;
    }
    const trimmed = key.trim();
    if (!validEnvName(trimmed)) {
      setError(t`Use letters, digits and underscores, starting with a letter or underscore.`);
      keyField.current?.focus();
      return;
    }
    if (rows.some((row) => row.name === trimmed)) {
      setError(t`${app} has ${trimmed} already. Change it in its row below.`);
      keyField.current?.focus();
      return;
    }
    const there = store?.find((v) => v.name === trimmed);
    if (there) {
      setInStore(there);
      setError(
        there.secret
          ? t`The environment has a secret ${trimmed} already. Use it as it is, or choose another name.`
          : t`The environment has a variable ${trimmed} already. Use it as it is, or choose another name.`,
      );
      keyField.current?.focus();
      return;
    }
    onAdd({ op: "add", name: trimmed, value, secret });
    setKey("");
    setValue("");
    setSecret(false);
    setError(undefined);
    keyField.current?.focus();
  };

  const takeStored = (v: EnvironmentVariable) => {
    onAdd({ op: "use", name: v.name, from: v.name, secret: v.secret });
    setKey("");
    setValue("");
    setError(undefined);
    setInStore(undefined);
  };

  const target = changing?.name ?? "";
  const storedName = inStore?.name ?? "";
  return (
    <Panel flush className="app-env-form-panel">
      <form
        className="app-env-form"
        aria-label={changing ? t`Change ${target}` : t`Add a variable`}
        onSubmit={submit}
        noValidate
      >
        <div className="app-env-field is-key">
          <TextField
            ref={keyField}
            mono
            placeholder="NEW_KEY"
            aria-label={t`Key`}
            value={key}
            disabled={changing !== undefined}
            invalid={error !== undefined}
            onChange={(event) => {
              setKey(event.target.value);
              setError(undefined);
              setInStore(undefined);
            }}
            list={unused.length > 0 && !changing ? suggestions : undefined}
            autoComplete="off"
            spellCheck={false}
          />
          {unused.length > 0 && !changing ? (
            <datalist id={suggestions}>
              {unused.map((v) => (
                <option key={v.id} value={v.name}>
                  {v.secret ? t`A secret of the environment` : t`A variable of the environment`}
                </option>
              ))}
            </datalist>
          ) : null}
        </div>
        <div className="app-env-field is-value">
          <TextField
            ref={valueField}
            mono
            placeholder={changing ? t`new value` : t`value`}
            aria-label={changing ? t`New value of ${target}` : t`Value`}
            value={match ? "" : value}
            disabled={match !== undefined}
            {...(match ? { placeholder: match.secret ? t`the environment's secret` : t`the environment's value` } : {})}
            onChange={(event) => setValue(event.target.value)}
            autoComplete="off"
            spellCheck={false}
          />
        </div>
        {(!changing && !match) || own ? (
          <Switch
            label={t`Secret`}
            checked={secret}
            onChange={(on) => {
              setSecret(on);
              setError(undefined);
            }}
          />
        ) : null}
        <div className="app-env-form-buttons">
          {changing ? (
            <>
              <Button type="button" variant="ghost" onClick={onDone}>
                <Trans>Cancel</Trans>
              </Button>
              {/* A secret goes into the environment, which might have one of the name: it waits to know. */}
              <Button type="submit" icon="check" disabled={own && secret && reading}>
                <Trans>Change</Trans>
              </Button>
            </>
          ) : match ? (
            <Button type="submit" icon="plus">
              <Trans>Use {matchName}</Trans>
            </Button>
          ) : (
            <Button type="submit" icon="plus" disabled={reading}>
              <Trans>Add</Trans>
            </Button>
          )}
        </div>
        {error ? (
          <p className="app-env-form-error" role="alert">
            {error}
            {inStore ? (
              <Button type="button" size="sm" variant="secondary" onClick={() => takeStored(inStore)}>
                <Trans>Use {storedName}</Trans>
              </Button>
            ) : null}
          </p>
        ) : null}
        {match ? (
          <p className="app-env-form-note">
            {match.secret ? (
              <Trans>Uses the environment's secret {matchName} as it is.</Trans>
            ) : (
              <Trans>Uses the environment's variable {matchName} as it is.</Trans>
            )}
          </p>
        ) : null}
        {changing ? (
          <p className="app-env-form-note">
            {own && secret ? (
              <Trans>It becomes a secret of the environment, which takes a passkey to reveal.</Trans>
            ) : changing.now?.kind === "own" && changing.now.value === undefined ? (
              <Trans>It's hidden, as it may be a secret, so type the whole value it should have.</Trans>
            ) : changing.now?.kind === "own" ? (
              <Trans>Only this app has it.</Trans>
            ) : changing.now?.kind === "runtime" ? (
              <Trans>This app uses the new value instead of its runtime's default.</Trans>
            ) : changing.now?.kind === "secret" ? (
              <Trans>Type the whole value: every app that uses this secret gets it.</Trans>
            ) : (
              <Trans>Every app that uses this variable gets the new value.</Trans>
            )}
          </p>
        ) : null}
      </form>
    </Panel>
  );
}

interface PendingBarProps {
  name: string;
  pending: ReadonlyMap<string, EnvEdit>;
  /** Other apps a changed value restarts too. */
  others: readonly string[];
  /** What applying restarts that's as good as root on a server, so applying asks for a passkey. */
  root: readonly string[];
  moving: boolean;
  phone: boolean;
  onDiscard: () => void;
  onReview: () => void;
}

/** What's waiting to be planned, what applying it will do, and the way to plan it. */
function PendingBar({ name, pending, others, root, moving, phone, onDiscard, onReview }: PendingBarProps) {
  const { t, i18n } = useLingui();
  const { added, changed, removed } = envCounts(pending);
  const total = pending.size;
  const joined = (names: readonly string[]) => new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(names);
  const also = joined(others);
  const rooted = joined(root);
  return (
    <section aria-label={t`Unapplied changes`} className="app-env-bar">
      <div className="app-env-bar-text">
        <div className="app-env-bar-head">
          <span className="app-env-bar-title">
            {plural(total, { one: "# unapplied change", other: "# unapplied changes" })}
          </span>
          <span className="app-env-bar-counts">
            {added > 0 ? (
              <span>
                <span className="app-env-mark is-add" aria-hidden="true">
                  +
                </span>{" "}
                <Trans>{added} added</Trans>
              </span>
            ) : null}
            {changed > 0 ? (
              <span>
                <span className="app-env-mark is-change" aria-hidden="true">
                  ~
                </span>{" "}
                <Trans>{changed} changed</Trans>
              </span>
            ) : null}
            {removed > 0 ? (
              <span>
                <span className="app-env-mark is-remove" aria-hidden="true">
                  −
                </span>{" "}
                <Trans>{removed} removed</Trans>
              </span>
            ) : null}
          </span>
        </div>
        <span className="app-env-bar-note">
          {moving
            ? t`A change is applying to ${name}. Review this once it ends.`
            : others.length > 0
              ? t`Review plan shows what this does first. Applying it restarts ${name}, and ${also}, which use what changes too.`
              : t`Review plan shows what this does first. Applying it restarts ${name}.`}
        </span>
        {root.length > 0 ? (
          <span className="app-env-bar-root">
            <Icon name="key" size={14} />
            {root.length === 1 ? (
              <Trans>{rooted} is as good as root on its server, so applying this asks for your passkey.</Trans>
            ) : (
              <Trans>{rooted} are as good as root on their servers, so applying this asks for your passkey.</Trans>
            )}
          </span>
        ) : null}
      </div>
      <span className="app-env-spacer" />
      <div className="app-env-bar-buttons">
        <Button variant="ghost" onClick={onDiscard}>
          <Trans>Discard</Trans>
        </Button>
        <Button
          variant="primary"
          icon="commit"
          disabled={moving}
          kbd={phone ? undefined : onApple() ? "⌘↵" : "Ctrl ↵"}
          onClick={onReview}
        >
          <Trans>Review plan</Trans>
        </Button>
      </div>
    </section>
  );
}

interface ImportSheetProps {
  rows: readonly EnvRow[];
  /** What the environment has, read: a name among it is used as it is. */
  store: readonly EnvironmentVariable[];
  onClose: () => void;
  onImport: (edits: EnvEdit[]) => void;
}

/**
 * Reads an .env file's text into edits: a name the app has gets the new value,
 * and the rest are added, as variables or, with the switch, as secrets.
 */
function ImportSheet({ rows, store, onClose, onImport }: ImportSheetProps) {
  const { t, i18n } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const [text, setText] = useState("");
  const [secret, setSecret] = useState(false);
  const [error, setError] = useState<string>();
  const parsed = text.trim() === "" ? undefined : parseEnv(text);
  const count = parsed?.length ?? 0;
  // A name the environment has already is used as it is, as Add offers it: changing it from
  // here would change it for every app that uses it, unseen.
  const edits = (parsed ?? []).map(({ name, value }): EnvEdit => {
    const had = rows.find((row) => row.name === name && row.now);
    if (had) {
      // One of the app's own that reads hidden stays hidden: a pasted file says nothing of
      // whether it's a secret. One it shows stays shown, and one of the environment's changes there.
      const hidden = (had.now?.kind === "own" || had.now?.kind === "runtime") && had.now.value === undefined;
      return hidden ? { op: "change", name, value, hidden } : { op: "change", name, value };
    }
    const there = store.find((v) => v.name === name);
    return there ? { op: "use", name, from: there.name, secret: there.secret } : { op: "add", name, value, secret };
  });
  const used = edits.filter((e) => e.op === "use").map((e) => e.name);
  const usedList = new Intl.ListFormat(i18n.locale, { type: "conjunction" }).format(used);
  const submit = (event: FormEvent) => {
    event.preventDefault();
    if (!parsed) {
      setError(t`Each line needs a NAME=value, as an .env file has them. Lines that start with # are skipped.`);
      return;
    }
    if (rows.some((row) => runtimePort(row) && parsed.some((value) => value.name === row.name))) {
      setError(t`PORT is set by its runtime, so it can't be imported. Remove PORT from this file.`);
      return;
    }
    onImport(edits);
  };
  return (
    <Sheet
      open
      title={t`Import .env`}
      onClose={onClose}
      className={cx("app-sheet", phone && "is-phone")}
      footer={
        <>
          <Button variant="ghost" size={phone ? "lg" : "md"} onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button
            variant="primary"
            size={phone ? "lg" : "md"}
            type="submit"
            form="app-env-import"
            disabled={count === 0}
          >
            {plural(count, { one: "Import # value", other: "Import # values" })}
          </Button>
        </>
      }
    >
      <form id="app-env-import" className="app-env-import" onSubmit={submit} noValidate>
        <label className="app-env-import-label" htmlFor="app-env-import-text">
          <Trans>Paste the file's text</Trans>
        </label>
        <textarea
          id="app-env-import-text"
          className="app-env-import-text"
          rows={10}
          spellCheck={false}
          placeholder={"LOG_LEVEL=info\nDATABASE_URL=postgres://…"}
          value={text}
          aria-invalid={error !== undefined}
          onChange={(event) => {
            setText(event.target.value);
            setError(undefined);
          }}
        />
        {error ? (
          <p className="app-env-form-error" role="alert">
            {error}
          </p>
        ) : (
          <p className="app-env-form-note">
            <Trans>A name the app has gets the new value.</Trans>
          </p>
        )}
        {used.length > 0 ? (
          <p className="app-env-form-note" role="status">
            {used.length === 1 ? (
              <Trans>The environment has {usedList} already, so the app uses its value: change it in Variables.</Trans>
            ) : (
              <Trans>
                The environment has {usedList} already, so the app uses their values: change them in Variables.
              </Trans>
            )}
          </p>
        ) : null}
        <Switch
          label={t`Keep the new ones as secrets`}
          description={t`Their values are hidden, and revealing one takes your passkey.`}
          checked={secret}
          onChange={setSecret}
        />
      </form>
    </Sheet>
  );
}
