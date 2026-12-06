// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import {
  Connection,
  FileService,
  type Server,
  SystemInit,
  SystemServiceAction,
  SystemServiceGuard,
  type SystemServiceInfo,
  type SystemServiceList,
  SystemServiceState,
} from "@dockwell/api";
import {
  Advanced,
  Button,
  Callout,
  Loading,
  Panel,
  PHONE_QUERY,
  SegmentedControl,
  Sheet,
  SkeletonRows,
  StatusBadge,
  Table,
  type TableColumn,
  Tag,
  useMediaQuery,
} from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useEffect, useRef, useState } from "react";

import { formatBytes } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { useMay } from "../auth/may";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import {
  ListPager,
  type ListPlace,
  type ListRouteProps,
  ListSearchField,
  sortableColumns,
  useListPlace,
  useRowMenu,
} from "../shell/ListTools";
import { type ListSearch, pagedRows, sortedRows } from "../shell/list";
import { ReadFailed } from "../shell/ReadFailed";
import { AgentOutdated, isAgentOutdated } from "./AgentOutdated";
import { ServerFrame } from "./ServerFrame";
import { SystemLog } from "./SystemLog";
import { useServerState } from "./serverState";
import {
  fileOf,
  inView,
  isMasked,
  isRunning,
  matchesService,
  primaryAction,
  STATE,
  type SystemView,
  startsAtBoot,
  startsWhenNeeded,
  type UnitActions,
  useSystemServices,
  useUnitActions,
  whyLine,
} from "./systemServices";
import { useControlPlaneNow } from "./useFleet";
import "./ServerPanels.css";
import "./ProcessesPage.css";
import "./SystemServicesPage.css";

/**
 * A server's system services (ADR 0067): its systemd units or OpenRC services,
 * failed first, then running ones, with a filter and a search. Each row has its
 * likely action, and a unit's sheet every action, its facts and its journal
 * (ADR 0082). An action is a plan, applied from the plan sheet.
 */
export interface SystemServicesSearch extends ListSearch {
  unit?: string;
}

const SORT_KEYS = ["name", "state", "atBoot", "memory", "pid"] as const;

export function SystemServicesPage({
  serverId,
  search,
  onSearch,
}: { serverId: string } & ListRouteProps<SystemServicesSearch>) {
  return (
    <ServerFrame id={serverId}>
      {(server) => <SystemServices server={server} search={search} onSearch={onSearch} />}
    </ServerFrame>
  );
}

function SystemServices({ server, search, onSearch }: { server: Server } & ListRouteProps<SystemServicesSearch>) {
  const { t } = useLingui();
  // Down, or waiting for its agent, in the words every fleet screen has for it (#1049).
  const title = useServerState()(server).title;
  const phone = useMediaQuery(PHONE_QUERY);
  const connected = server.connection === Connection.CONNECTED;
  const { list, error, retry } = useSystemServices(server.id, connected);
  const [view, setView] = useState<SystemView>("all");
  const place = useListPlace(search, onSearch, SORT_KEYS);
  const filter = place.query;
  const [open, setOpen] = useState(search.unit);
  const acts = useUnitActions(server.id);
  const all = list?.services ?? [];
  const failed = all.filter((s) => s.state === SystemServiceState.FAILED).length;
  const running = all.filter((s) => s.state === SystemServiceState.RUNNING).length;
  const shown = sortedRows(
    all.filter((service) => inView(service, view) && matchesService(service, filter)),
    place.sort,
    (service, key) => {
      switch (key) {
        case "state":
          return service.state;
        case "atBoot":
          return service.atBoot;
        case "memory":
          return service.memoryBytes !== undefined ? Number(service.memoryBytes) : undefined;
        case "pid":
          return service.mainPid || undefined;
        default:
          return service.name;
      }
    },
  );
  const page = pagedRows(shown, place.page);
  const opened = all.find((s) => s.name === open || (open === "docker.service" && s.name === "docker"));

  const views = [
    { value: "all" as const, label: t({ message: "All", context: "system services" }), count: all.length },
    { value: "failed" as const, label: t({ message: "Failed", context: "system services" }), count: failed },
    { value: "running" as const, label: t({ message: "Running", context: "system services" }), count: running },
  ];

  const failure = !error ? null : isAgentOutdated(error) ? (
    <AgentOutdated
      server={server}
    >{t`It's older than the control plane, so it can't list system services.`}</AgentOutdated>
  ) : (
    <ReadFailed error={error} title={t`Dockwell can't list ${server.name}'s system services`} onRetry={retry} />
  );
  // What shows when no row does: nothing typed in Failed is a server with nothing failed.
  const none =
    filter.trim() === "" && view === "failed"
      ? t`Nothing has failed on ${server.name}.`
      : filter.trim() === ""
        ? t`${server.name} lists no system services here.`
        : t`No system service matches.`;

  // The views and the filter, wherever there's a list to narrow, or one on its way, so it doesn't move in.
  const filterable = connected && (list ? list.init !== SystemInit.OTHER : !error);
  // Where they go while someone's in them, as when a read fails, focus goes to the section's heading rather
  // than to the page's start; anywhere else, it stays where it is.
  const heading = useRef<HTMLHeadingElement>(null);
  const lastInBar = useRef<HTMLElement | null>(null);
  const bar = useRef<HTMLDivElement>(null);
  // What in the bar has focus, and its going on to something else on the page, which is none of the bar's.
  // biome-ignore lint/correctness/useExhaustiveDependencies: the bar mounts and unmounts with filterable, and each one listens anew
  useEffect(() => {
    const el = bar.current;
    if (!el) return;
    const into = (event: FocusEvent) => {
      lastInBar.current = event.target as HTMLElement;
    };
    const away = (event: FocusEvent) => {
      const next = event.relatedTarget as Node | null;
      if (next && !el.contains(next)) lastInBar.current = null;
    };
    el.addEventListener("focusin", into);
    el.addEventListener("focusout", away);
    return () => {
      el.removeEventListener("focusin", into);
      el.removeEventListener("focusout", away);
    };
  }, [filterable]);
  useEffect(() => {
    const was = lastInBar.current;
    if (filterable || !was) return;
    lastInBar.current = null;
    const lost = document.activeElement === null || document.activeElement === document.body;
    if (!was.isConnected && lost) heading.current?.focus();
  }, [filterable]);

  let body: React.ReactNode;
  if (!connected) {
    body = (
      <p className="procs-note" role="status">
        {t`${title}, so its system services can't be read now. This page reads again when its agent connects.`}
      </p>
    );
  } else if (!list) {
    body =
      failure ??
      (phone ? (
        <Loading label={t`Reading the system services`} slow={t`${server.name} is slow to list its services`}>
          <Panel flush>
            <SkeletonRows rows={8} end="pill" />
          </Panel>
        </Loading>
      ) : (
        <ServiceTable
          rows={[]}
          place={place}
          onOpen={setOpen}
          caption={t`System services on ${server.name}`}
          none={none}
          server={server}
          list={undefined}
          acts={acts}
          loading
        />
      ));
  } else if (list.init === SystemInit.OTHER) {
    body = (
      <p className="procs-note" role="status">
        {t`${server.name} starts its services with an init Dockwell doesn't read. It reads systemd's and OpenRC's.`}
      </p>
    );
  } else if (phone) {
    body = <PhoneRows rows={page.rows} onOpen={setOpen} none={none} acts={acts} />;
  } else {
    body = (
      <ServiceTable
        rows={page.rows}
        place={place}
        onOpen={setOpen}
        caption={t`System services on ${server.name}`}
        none={none}
        server={server}
        list={list}
        acts={acts}
      />
    );
  }

  return (
    <section className="sys" aria-labelledby="sys-title">
      <h2 className="dw-sr" id="sys-title" ref={heading} tabIndex={-1}>
        {t`System services`}
      </h2>
      {filterable ? (
        <div className="procs-bar" ref={bar}>
          <SegmentedControl
            options={views}
            value={view}
            onChange={(next) => {
              setView(next);
              place.setPage(0);
            }}
            label={t`Show`}
            size="sm"
          />
          <span className="procs-spacer" />
          {connected && list && !error ? (
            <span className="procs-live">
              <span className="dw-live">
                <span className="dw-live-dot" />
                <Trans>Live</Trans>
              </span>
              <Trans>every 10 s</Trans>
            </span>
          ) : null}
          <div className="procs-filter">
            <ListSearchField
              placeholder={t`Filter by name or description`}
              label={t`Filter system services`}
              value={place.typed}
              onChange={place.setTyped}
            />
          </div>
        </div>
      ) : null}
      {list ? failure : null}
      {body}
      {connected && list?.init !== SystemInit.OTHER ? <ListPager page={page} onPage={place.setPage} /> : null}
      {opened && list ? (
        <ServiceSheet server={server} service={opened} list={list} acts={acts} onClose={() => setOpen(undefined)} />
      ) : null}
    </section>
  );
}

/** The line under a service's state: since when, and for a failed one, with what. */
function useStateLine() {
  const { t } = useLingui();
  const time = useTimeWords();
  const now = useControlPlaneNow(30_000);
  return (s: SystemServiceInfo): string => {
    const since = s.since ? time.ago(timestampDate(s.since), now) : "";
    if (s.state === SystemServiceState.FAILED) {
      const why = s.result ? (s.exitStatus ? t`${s.result}, status ${s.exitStatus}` : s.result) : "";
      return [since, why].filter(Boolean).join(" · ");
    }
    return since;
  };
}

/**
 * Whether a unit starts at boot, in words for the common states, and the init's
 * own word for the rest, as indirect or generated; the sheet says the word too.
 */
function useAtBoot() {
  const { t } = useLingui();
  return (word: string): string => {
    switch (word) {
      case "enabled":
      case "enabled-runtime":
        return t({ message: "Starts", context: "at boot" });
      case "disabled":
        return t({ message: "Doesn't start", context: "at boot" });
      case "static":
        return t({ message: "When needed", context: "at boot" });
      case "masked":
      case "masked-runtime":
        return t({ message: "Masked", context: "at boot" });
      case "":
        return "–";
      default:
        return word;
    }
  };
}

function State({ service, acts }: { service: SystemServiceInfo; acts?: UnitActions }) {
  const { i18n } = useLingui();
  const line = useStateLine()(service);
  const doing = useDoing();
  const state = STATE[service.state];
  const act = acts?.act?.name === service.name && acts.act.phase === "applying" ? acts.act : undefined;
  return (
    <div className="dw-cell procs-cell">
      {act ? (
        <StatusBadge status="deploying" label={doing(act.action)} labelIsState />
      ) : (
        <StatusBadge status={state.status} label={i18n._(state.word)} labelIsState />
      )}
      {line ? <span className="procs-sub">{line}</span> : null}
    </div>
  );
}

/** What an action under way reads as, on its unit's row: "Restarting…". */
function useDoing() {
  const { t } = useLingui();
  return (a: SystemServiceAction): string => {
    switch (a) {
      case SystemServiceAction.START:
        return t`Starting…`;
      case SystemServiceAction.STOP:
        return t`Stopping…`;
      case SystemServiceAction.RESTART:
        return t`Restarting…`;
      case SystemServiceAction.RELOAD:
        return t`Reloading…`;
      case SystemServiceAction.ENABLE:
        return t`Enabling…`;
      case SystemServiceAction.DISABLE:
        return t`Disabling…`;
      case SystemServiceAction.MASK:
        return t`Masking…`;
      case SystemServiceAction.UNMASK:
        return t`Unmasking…`;
    }
    return t`Applying…`;
  };
}

/** An action's button label, as its verb. */
function useVerb() {
  const { t } = useLingui();
  return (a: SystemServiceAction): string => {
    switch (a) {
      case SystemServiceAction.START:
        return t({ message: "Start", context: "system service" });
      case SystemServiceAction.STOP:
        return t({ message: "Stop", context: "system service" });
      case SystemServiceAction.RESTART:
        return t({ message: "Restart", context: "system service" });
      case SystemServiceAction.RELOAD:
        return t({ message: "Reload", context: "system service" });
      case SystemServiceAction.ENABLE:
        return t`Start at boot`;
      case SystemServiceAction.DISABLE:
        return t`Don't start at boot`;
      case SystemServiceAction.MASK:
        return t({ message: "Mask", context: "system service" });
      case SystemServiceAction.UNMASK:
        return t({ message: "Unmask", context: "system service" });
    }
    return "";
  };
}

/**
 * Why an action on a unit is off, in one line, or nothing: what Dockwell needs to
 * reach the server or run its apps, what the init refuses, an older agent, or
 * another action applying there (ADR 0082). The server refuses the same.
 */
function useWhyNot(server: Server, list: SystemServiceList | undefined, acts: UnitActions) {
  const { t } = useLingui();
  const name = server.name;
  return (s: SystemServiceInfo, a: SystemServiceAction): string | undefined => {
    if (list && !list.acts) return t`Its agent is older than the control plane, so it can't act on system services`;
    const cuts = a === SystemServiceAction.STOP || a === SystemServiceAction.DISABLE || a === SystemServiceAction.MASK;
    switch (s.guard) {
      case SystemServiceGuard.DOCKWELL:
        return t`Dockwell runs as this service`;
      case SystemServiceGuard.DOCKER:
        if (cuts) return t`Every app on ${name} runs in Docker`;
        break;
      case SystemServiceGuard.SSH:
        if (cuts) return t`It's how you reach ${name} over SSH`;
        break;
      case SystemServiceGuard.NETWORK:
        if (cuts) return t`${name} reaches the network through it`;
        break;
      case SystemServiceGuard.SYSTEM:
        if (cuts) return t`${name}'s services and sign-ins go through it`;
        break;
    }
    const starts = a === SystemServiceAction.START || a === SystemServiceAction.RESTART;
    if (starts && s.startRefused) return t`It starts when another unit needs it`;
    if (a === SystemServiceAction.STOP && s.stopRefused) return t`It stops with the unit that needs it`;
    if ((a === SystemServiceAction.ENABLE || a === SystemServiceAction.DISABLE) && startsWhenNeeded(s))
      return t`It starts when another unit needs it`;
    if (acts.busy && acts.act?.name !== s.name) {
      const other = acts.act?.name ?? "";
      return t`Waits for the action on ${other} to end`;
    }
    return undefined;
  };
}

/** A unit's one likely action, on its row. */
function RowAction({
  service,
  server,
  list,
  acts,
}: {
  service: SystemServiceInfo;
  server: Server;
  list: SystemServiceList | undefined;
  acts: UnitActions;
}) {
  const verb = useVerb();
  const whyNot = useWhyNot(server, list, acts);
  const { t } = useLingui();
  const failed = acts.failure?.name === service.name ? acts.failure : undefined;
  const action = failed?.action ?? primaryAction(service);
  const mine = acts.act?.name === service.name;
  const label = failed ? t({ message: "Retry", context: "system service" }) : verb(action);
  // A failed unit's action, and one under way or that failed, stays in view; the rest show on the row's hover or focus.
  const shown = failed !== undefined || mine || service.state === SystemServiceState.FAILED;
  return (
    <span className="sys-act" data-shown={shown ? "" : undefined}>
      <Button
        size="sm"
        variant="secondary"
        loading={mine}
        off={whyNot(service, action)}
        aria-label={`${label} ${service.name}`}
        onClick={(event) => {
          event.stopPropagation();
          acts.plan(service.name, action);
        }}
      >
        {label}
      </Button>
    </span>
  );
}

/**
 * A unit's name and what it says it is, and for one that failed, the line its own
 * process wrote that says why, or what an action on it said as it failed.
 */
function Name({ service, acts, server }: { service: SystemServiceInfo; acts?: UnitActions; server?: Server }) {
  const { t } = useLingui();
  const failure = acts?.failure?.name === service.name ? acts.failure.why : "";
  // The unit's own words first, which only an admin reads, then what the action said.
  const own = service.state === SystemServiceState.FAILED ? whyLine(service.why) : "";
  const why = own || failure;
  const open = useFileLink(server, own);
  return (
    <div className="dw-cell procs-cell">
      <span className="sys-name">
        <span className="procs-name">{service.name}</span>
        {service.needed ? <Tag words>{t`Dockwell needs it`}</Tag> : null}
      </span>
      {service.description ? <span className="procs-sub">{service.description}</span> : null}
      {why ? (
        <span className={own ? "sys-why-line" : "sys-why-line sys-failed"} title={why}>
          {why}
        </span>
      ) : null}
      {open ? (
        <Link
          className="sys-why-open"
          to="/servers/$serverId/files"
          params={{ serverId: open.serverId }}
          search={open.search}
          title={open.path}
          onClick={(event) => event.stopPropagation()}
        >
          {open.label}
        </Link>
      ) : null}
    </div>
  );
}

/**
 * Where a failure line's file opens, at its line, in the server's Files (#800): for
 * someone who may read its files, and only where the line names one.
 */
function useFileLink(
  server: Server | undefined,
  why: string,
): { serverId: string; search: { file: string; line?: number }; label: string; path: string } | undefined {
  const { t } = useLingui();
  const may = useMay()(FileService.method.listFiles).allowed;
  const file = why ? fileOf(why) : undefined;
  if (!server || !may || !file) return undefined;
  const name = file.path.split("/").at(-1) ?? file.path;
  const line = file.line;
  return {
    serverId: server.id,
    search: line ? { file: file.path, line } : { file: file.path },
    label: line ? t`Open ${name} at line ${line}` : t`Open ${name}`,
    path: file.path,
  };
}

function ServiceTable({
  rows,
  place,
  onOpen,
  caption,
  none,
  server,
  list,
  acts,
  loading = false,
}: {
  rows: readonly SystemServiceInfo[];
  place: ListPlace;
  onOpen: (name: string) => void;
  caption: string;
  none: string;
  server: Server;
  list: SystemServiceList | undefined;
  acts: UnitActions;
  /** The first list is on its way: the table draws its rows' shapes under its real header. */
  loading?: boolean;
}) {
  const { t, i18n } = useLingui();
  const atBoot = useAtBoot();
  const context = useRowMenu<SystemServiceInfo>();
  const actionsFor = (service: SystemServiceInfo): MenuAction[] => [
    { id: "open", label: t`Open`, onSelect: () => onOpen(service.name) },
  ];
  const columns: TableColumn<SystemServiceInfo>[] = [
    { key: "name", primary: true, header: t`Service`, render: (s) => <Name service={s} acts={acts} server={server} /> },
    { key: "state", header: t`State`, width: 220, render: (s) => <State service={s} acts={acts} /> },
    { key: "atBoot", header: t`At boot`, width: 112, muted: true, render: (s) => atBoot(s.atBoot) },
    {
      key: "memory",
      header: t`Memory`,
      width: 96,
      align: "right",
      render: (s) => (s.memoryBytes !== undefined ? formatBytes(s.memoryBytes, i18n.locale) : "–"),
    },
    { key: "pid", header: t`PID`, width: 84, align: "right", mono: true, muted: true, render: (s) => s.mainPid || "–" },
    {
      key: "action",
      header: <span className="dw-sr">{t`Action`}</span>,
      width: 120,
      align: "right",
      render: (s) => (
        <span className="list-row-actions">
          <RowAction service={s} server={server} list={list} acts={acts} />
          <ActionMenu label={t`Actions for ${s.name}`} actions={actionsFor(s)} />
        </span>
      ),
    },
  ];
  return (
    <>
      <Table
        className="procs-table"
        columns={sortableColumns(columns, place, SORT_KEYS)}
        rows={rows}
        rowKey="name"
        onRowClick={(s) => onOpen(s.name)}
        onRowContextMenu={(service, at, row) =>
          context.open(service, at, row, {
            label: t`Actions for ${service.name}`,
            actions: actionsFor(service),
          })
        }
        caption={caption}
        loading={loading}
        loadingRows={10}
        loadingLabel={t`Reading the system services`}
        slow={t`${server.name} is slow to list its services`}
        empty={<p className="procs-note">{none}</p>}
      />
      {context.element}
    </>
  );
}

function PhoneRows({
  rows,
  onOpen,
  none,
  acts,
}: {
  rows: readonly SystemServiceInfo[];
  onOpen: (name: string) => void;
  none: string;
  acts: UnitActions;
}) {
  const { t } = useLingui();
  if (rows.length === 0) return <p className="procs-note">{none}</p>;
  return (
    <ul className="procs-rows" aria-label={t`System services`}>
      {rows.map((s) => (
        <li key={s.name} className="procs-row">
          <button type="button" className="sys-row" onClick={() => onOpen(s.name)}>
            <Name service={s} acts={acts} />
            <State service={s} acts={acts} />
          </button>
        </li>
      ))}
    </ul>
  );
}

/**
 * A unit's sheet: why it failed, with Restart; its actions, each off with why where
 * it can't be taken; its facts; and its journal (ADR 0082).
 */
function ServiceSheet({
  server,
  service,
  list,
  acts,
  onClose,
}: {
  server: Server;
  service: SystemServiceInfo;
  list: SystemServiceList;
  acts: UnitActions;
  onClose: () => void;
}) {
  const { t, i18n } = useLingui();
  const line = useStateLine()(service);
  const atBoot = useAtBoot();
  const verb = useVerb();
  const whyNot = useWhyNot(server, list, acts);
  const time = useTimeWords();
  const now = useControlPlaneNow(30_000);
  const state = STATE[service.state];
  const openrc = list.init === SystemInit.OPENRC;
  const masked = isMasked(service);
  const running = isRunning(service);
  const failed = service.state === SystemServiceState.FAILED;
  const mine = (a: SystemServiceAction) => acts.act?.name === service.name && acts.act.action === a;
  const button = (a: SystemServiceAction, variant: "primary" | "secondary" = "secondary") => (
    <Button
      key={a}
      size="sm"
      variant={variant}
      loading={mine(a)}
      off={whyNot(service, a)}
      onClick={() => acts.plan(service.name, a)}
    >
      {verb(a)}
    </Button>
  );
  const primary = primaryAction(service);
  const actions: SystemServiceAction[] = [];
  if (!masked && running) {
    actions.push(SystemServiceAction.STOP);
    if (service.canReload && !openrc) actions.push(SystemServiceAction.RELOAD);
  }
  const boot =
    masked || startsWhenNeeded(service)
      ? undefined
      : startsAtBoot(service, list.init)
        ? SystemServiceAction.DISABLE
        : SystemServiceAction.ENABLE;
  const failure = acts.failure?.name === service.name ? acts.failure : undefined;
  const failedAgo = service.since ? time.ago(timestampDate(service.since), now) : "";
  const why = whyLine(service.why);
  const open = useFileLink(server, failed ? why : "");
  return (
    <Sheet open title={service.name} subtitle={t`On ${server.name}`} onClose={onClose}>
      <div className="sys-sheet">
        {failure ? (
          <Callout
            tone="critical"
            title={t`It didn't work`}
            actions={
              <Button size="sm" variant="ghost" onClick={() => acts.open(failure.changeId)}>
                <Trans>Open the change</Trans>
              </Button>
            }
          >
            <code className="sys-why">{failure.why}</code>
          </Callout>
        ) : failed ? (
          <Callout
            tone="critical"
            title={failedAgo ? t`Failed ${failedAgo}` : t`Failed`}
            actions={
              <>
                {open ? (
                  <RouterButtonLink
                    size="sm"
                    to="/servers/$serverId/files"
                    params={{ serverId: open.serverId }}
                    search={open.search}
                    title={open.path}
                    icon="file"
                  >
                    {open.label}
                  </RouterButtonLink>
                ) : null}
                {button(SystemServiceAction.RESTART, "primary")}
              </>
            }
          >
            {why ? <code className="sys-why">{why}</code> : service.result ? <code>{service.result}</code> : null}
          </Callout>
        ) : null}
        {service.description ? <p className="sys-desc">{service.description}</p> : null}
        <div className="sys-actions">
          {failed && !failure ? null : button(primary, "primary")}
          {actions.map((a) => button(a))}
          {boot !== undefined ? button(boot) : null}
        </div>
        <dl className="facts">
          <dt>{t`State`}</dt>
          <dd>
            <StatusBadge status={state.status} label={i18n._(state.word)} labelIsState />
            {line ? <span className="procs-sub"> {line}</span> : null}
          </dd>
          {service.detail ? (
            <>
              <dt>{t`Init state`}</dt>
              <dd>
                <code>{service.detail}</code>
              </dd>
            </>
          ) : null}
          <dt>{t`At boot`}</dt>
          <dd>
            {service.atBoot ? (
              <>
                {atBoot(service.atBoot)} <code>{service.atBoot}</code>
              </>
            ) : (
              t`Not started at boot`
            )}
          </dd>
          {service.mainPid ? (
            <>
              <dt>{t`Main process`}</dt>
              <dd>
                <code>{service.mainPid}</code>
              </dd>
            </>
          ) : null}
          {service.memoryBytes !== undefined ? (
            <>
              <dt>{t`Memory`}</dt>
              <dd>{formatBytes(service.memoryBytes, i18n.locale)}</dd>
            </>
          ) : null}
          {service.needed ? (
            <>
              <dt>{t`Dockwell`}</dt>
              <dd>{t`Needs it on ${server.name}`}</dd>
            </>
          ) : null}
        </dl>
        {list.acts ? <SystemLog serverId={server.id} server={server.name} unit={service.name} /> : null}
        {openrc ? null : (
          <Advanced
            label={t({ message: "More", context: "system service actions" })}
            summary={masked ? t`Masked: nothing starts it` : t`Mask, so nothing starts it`}
          >
            <div className="sys-actions">
              {masked ? button(SystemServiceAction.UNMASK) : button(SystemServiceAction.MASK)}
            </div>
          </Advanced>
        )}
      </div>
    </Sheet>
  );
}
