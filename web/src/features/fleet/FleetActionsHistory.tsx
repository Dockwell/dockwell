// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { useInfiniteQuery, useQuery } from "@connectrpc/connect-query";
import { type Change, ChangeService, ChangeState, StepState, SystemServiceAction } from "@dockwell/api";
import {
  Button,
  Callout,
  Icon,
  type IconName,
  Loading,
  Panel,
  PHONE_QUERY,
  SkeletonRows,
  StatusBadge,
  Table,
  type TableColumn,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMemo, useState } from "react";

import { sentence } from "../../lib/errors";
import { formatDateTime } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { useChangeSheet } from "../changes/ChangeSheet";
import { useChangeWords } from "../changes/words";
import { useControlPlaneNow } from "../servers/useFleet";
import { EmptyState } from "../shell/EmptyState";
import { Page } from "../shell/Page";
import "./FleetActionsHistory.css";

/** How often the newest page is read again: while one there is under way, and otherwise. A test shortens them. */
export const POLL = { active: 5_000, idle: 30_000 };

/** How many fleet actions a page of the list reads. */
const PAGE = 25;

/** How many servers a row names before it counts the rest. */
const NAMED = 3;

/** What a fleet action did, as its plan says: the host step it took on each server (ADR 0094). */
type Did = "ssh" | "docker" | "updates" | "unit" | "upgrade" | "reboot" | "other";

/** A fleet action as the list shows it: what it did, where, how it ran and how it ended. */
export interface FleetActionRow {
  id: string;
  change: Change;
  did: Did;
  icon: IconName;
  title: string;
  /** The servers it ran on, by name, in the order they went. */
  servers: string[];
  waves: number;
  /** Who started it, and when: applied, or planned until then. */
  by: string;
  at: Date | undefined;
  /** How it ended, beyond its state's word: the server that failed, or how far it got. */
  result: string;
}

/** What a change's plan did to its servers, for the list's title. */
function didOf(change: Change): { did: Did; unit?: { name: string; action: SystemServiceAction }; version?: string } {
  for (const r of change.plan?.resources ?? []) {
    if (r.sshKeys) return { did: "ssh" };
    if (r.dockerUpgrade) return { did: "docker", version: r.dockerUpgrade.to };
    if (r.agentUpgrade) return { did: "upgrade", version: r.agentUpgrade.to };
    if (r.reboot) return { did: "reboot" };
    if (r.install) return { did: "updates" };
    if (r.unit) return { did: "unit", unit: { name: r.unit.name, action: r.unit.action } };
  }
  return { did: "other" };
}

/** The servers a change ran on, by name: its waves', or its plan's servers with something to do. */
function serversOf(change: Change): string[] {
  const waves = change.plan?.rollout?.waves ?? [];
  if (waves.length > 0) return waves.flatMap((w) => w.serverNames);
  return (change.plan?.servers ?? []).filter((s) => !s.offline && !s.removed).map((s) => s.serverName);
}

/** The list's words for a fleet action, in the active locale. */
function useRows(changes: readonly Change[]): FleetActionRow[] {
  const { t } = useLingui();
  return useMemo(() => {
    // In the words a unit's step uses (UnitPlan), or the change's own summary for an
    // action this panel doesn't know.
    const unitTitle = (name: string, action: SystemServiceAction, summary: string) => {
      switch (action) {
        case SystemServiceAction.START:
          return t`Start ${name}`;
        case SystemServiceAction.STOP:
          return t`Stop ${name}`;
        case SystemServiceAction.RESTART:
          return t`Restart ${name}`;
        case SystemServiceAction.RELOAD:
          return t`Reload ${name}`;
        case SystemServiceAction.ENABLE:
          return t`Start ${name} at boot`;
        case SystemServiceAction.DISABLE:
          return t`Stop ${name} starting at boot`;
        case SystemServiceAction.MASK:
          return t`Mask ${name}`;
        case SystemServiceAction.UNMASK:
          return t`Unmask ${name}`;
      }
      return summary;
    };
    return changes.map((change) => {
      const { did, unit, version } = didOf(change);
      const servers = serversOf(change);
      const title =
        did === "ssh"
          ? t`Rotate an SSH key`
          : did === "docker"
            ? t`Upgrade Docker`
            : did === "upgrade"
              ? version
                ? t`Upgrade agents to ${version}`
                : t`Upgrade agents`
              : did === "reboot"
                ? t`Reboot`
                : did === "unit" && unit
                  ? unitTitle(unit.name, unit.action, change.summary)
                  : did === "updates"
                    ? t`Apply OS updates`
                    : change.summary;
      const icon: IconName =
        did === "reboot"
          ? "refresh"
          : did === "upgrade"
            ? "deploy"
            : did === "unit"
              ? "terminal"
              : did === "updates"
                ? "download"
                : "server";
      const actor = change.appliedBy ?? change.proposedBy;
      const when = change.applyTime ?? change.createTime;
      // How it went, as the list sends it in brief, or from its steps, as GetChange has them.
      const went = change.fleetAction;
      const failed = change.steps.find((s) => s.state === StepState.FAILED);
      const failedOn = went
        ? (went.failedServers[0] ?? "")
        : failed
          ? (change.plan?.servers.find((s) => s.serverId === failed.serverId)?.serverName ?? "")
          : "";
      const total = went ? went.steps : change.steps.length;
      const done = went ? went.stepsDone : change.steps.filter((s) => s.state === StepState.DONE).length;
      let result = "";
      if (change.state === ChangeState.FAILED) result = failedOn ? t`Failed on ${failedOn}` : "";
      else if (change.state === ChangeState.APPLYING && total > 0)
        result = plural(total, { one: `${done} of # step done`, other: `${done} of # steps done` });
      return {
        id: change.id,
        change,
        did,
        icon,
        title,
        servers,
        waves: change.plan?.rollout?.waves.length ?? 0,
        by: actor?.name ?? "",
        at: when ? timestampDate(when) : undefined,
        result,
      };
    });
  }, [changes, t]);
}

/** A row's servers in words: the first few by name, then how many more. */
function useServerWords(): (row: FleetActionRow) => string {
  const { t } = useLingui();
  return (row) => {
    const named = row.servers.slice(0, NAMED).join(", ");
    const more = row.servers.length - NAMED;
    return more > 0
      ? plural(more, { one: `${named} and # more`, other: `${named} and # more` })
      : named || t`No servers`;
  };
}

/** How a row ran: in how many waves, or on how many servers in one. */
function wavesOf(row: FleetActionRow): string {
  return row.waves > 1
    ? plural(row.waves, { one: "# wave", other: "# waves" })
    : plural(row.servers.length, { one: "# server", other: "# servers" });
}

/** The servers in a row, with its waves where it had several. */
function ServersCell({ row }: { row: FleetActionRow }) {
  const serverWords = useServerWords();
  return (
    <span className="dw-cell">
      <span className="dw-cell-title fleet-history-servers">{serverWords(row)}</span>
      <span className="fleet-history-sub">{wavesOf(row)}</span>
    </span>
  );
}

/** What a row's button does, by its state: one action each. */
function useOpenWord(): (state: ChangeState) => string {
  const { t } = useLingui();
  return (state) => {
    switch (state) {
      case ChangeState.PLANNED:
        return t`Review plan`;
      case ChangeState.APPLYING:
        // Opens its progress, which the Chinese says as that (the review's L2).
        return t({ message: "Follow", context: "Opens a running fleet action's progress" });
      case ChangeState.FAILED:
        return t`See why`;
      default:
        return t`Open`;
    }
  };
}

/**
 * Fleet actions: what the fleet has run, newest first, each with what it did, on which
 * servers, who started it and when, and how it ended. Each opens its plan and result,
 * and New fleet action starts another (#1049, E2).
 */
export function FleetActionsHistory() {
  const { t, i18n } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const sheet = useChangeSheet();
  const words = useChangeWords();
  const time = useTimeWords();
  const now = useControlPlaneNow(15_000);
  const openWord = useOpenWord();
  const serverWords = useServerWords();
  // The newest page is read again as it goes: often while one there is under way, now
  // and then otherwise. One under way is among the newest, so older pages aren't.
  const newest = useQuery(
    ChangeService.method.listChanges,
    { fleetActions: true, pageSize: PAGE },
    {
      refetchInterval: (query) =>
        query.state.data?.changes.some((c) => c.state === ChangeState.APPLYING || c.state === ChangeState.PLANNED)
          ? POLL.active
          : POLL.idle,
    },
  );
  // Older pages start where the newest ended when someone first asked for them, and each
  // is read once: what ended doesn't change.
  const [olderFrom, setOlderFrom] = useState<string | undefined>(undefined);
  const older = useInfiniteQuery(
    ChangeService.method.listChanges,
    { fleetActions: true, pageSize: PAGE, pageToken: olderFrom ?? "" },
    {
      enabled: olderFrom !== undefined,
      pageParamKey: "pageToken",
      getNextPageParam: (page) => page.nextPageToken || undefined,
      staleTime: Number.POSITIVE_INFINITY,
      refetchOnWindowFocus: false,
    },
  );
  // The control plane leaves out plans discarded unapplied, before it pages. A newer
  // page read again may hold one an older page has, so each is listed once, as it's newest.
  const changes = useMemo(() => {
    const seen = new Set<string>();
    return [...(newest.data?.changes ?? []), ...(older.data?.pages.flatMap((p) => p.changes) ?? [])].filter(
      (c) => !seen.has(c.id) && seen.add(c.id),
    );
  }, [newest.data, older.data]);
  const hasOlder = olderFrom === undefined ? Boolean(newest.data?.nextPageToken) : older.hasNextPage;
  const loadOlder = () => {
    if (olderFrom === undefined) setOlderFrom(newest.data?.nextPageToken ?? "");
    else void older.fetchNextPage();
  };
  const error = newest.error ?? older.error;
  const rows = useRows(changes);
  const open = (row: FleetActionRow) => sheet.open({ kind: "change", id: row.id });
  const newAction = (size: "md" | "lg" = "md") => (
    <RouterButtonLink to="/fleet-actions" search={{ new: true }} variant="primary" icon="plus" size={size}>
      <Trans>New fleet action</Trans>
    </RouterButtonLink>
  );
  const when = (row: FleetActionRow) => (row.at ? time.ago(row.at, now) : "");
  // Who started it, then when.
  const byWhen = (row: FleetActionRow) => {
    const who = row.by;
    const ago = when(row);
    return who ? t`${who} · ${ago}` : ago;
  };
  const state = (row: FleetActionRow) => {
    // How it ended, in a word: applied too, which Activity leaves unsaid as the usual end.
    const look =
      words.state(row.change.state) ??
      (row.change.state === ChangeState.APPLIED ? { status: "healthy" as const, word: t`Applied` } : undefined);
    return look ? <StatusBadge status={look.status} label={look.word} labelIsState /> : null;
  };

  const columns: TableColumn<FleetActionRow>[] = [
    {
      key: "action",
      primary: true,
      header: t`Action`,
      width: "34%",
      skeleton: "titled",
      render: (row) => (
        <span className="fleet-history-action">
          <span className="fleet-history-mark" aria-hidden="true">
            <Icon name={row.icon} size={16} />
          </span>
          <span className="dw-cell">
            <span className="dw-cell-title">{row.title}</span>
            <span className="fleet-history-sub" title={row.at ? formatDateTime(row.at, i18n.locale) : undefined}>
              {byWhen(row)}
            </span>
          </span>
        </span>
      ),
    },
    { key: "servers", header: t`Servers`, render: (row) => <ServersCell row={row} /> },
    {
      key: "state",
      header: t`State`,
      render: (row) => (
        <span className="fleet-history-state">
          {state(row)}
          {row.result ? <span className="fleet-history-result">{row.result}</span> : null}
        </span>
      ),
    },
    {
      key: "open",
      header: <span className="dw-sr">{t`Open`}</span>,
      align: "right",
      width: 130,
      render: (row) => (
        <Button
          size="sm"
          variant={row.change.state === ChangeState.PLANNED ? "primary" : "ghost"}
          onClick={() => open(row)}
        >
          {openWord(row.change.state)}
        </Button>
      ),
    },
  ];

  const failed = error ? (
    <Callout
      tone="critical"
      title={t`Can't load the fleet actions`}
      actions={
        <Button
          size="sm"
          onClick={() => {
            void newest.refetch();
            if (olderFrom !== undefined) void older.refetch();
          }}
        >
          <Trans>Try again</Trans>
        </Button>
      }
    >
      {sentence(error)}
    </Callout>
  ) : null;
  // Older ones are a press away whenever there are any, whatever this page held.
  const more = hasOlder ? (
    <div className="fleet-history-more">
      <Button size="sm" loading={older.isFetching} onClick={loadOlder}>
        <Trans>Show older</Trans>
      </Button>
    </div>
  ) : null;

  const isEmpty = Boolean(newest.data && rows.length === 0 && !hasOlder);

  let body: React.ReactNode;
  if (!newest.data) {
    body = error ? null : phone ? (
      <Loading label={t`Loading fleet actions`}>
        <Panel>
          <SkeletonRows rows={3} lead="icon" end="pill" />
        </Panel>
      </Loading>
    ) : (
      <Table columns={columns} rows={[]} loading loadingLabel={t`Loading fleet actions`} caption={t`Fleet actions`} />
    );
  } else if (isEmpty) {
    body = (
      <Panel>
        <EmptyState icon="server" title={t`No fleet actions yet`} action={newAction("lg")}>
          <p>
            <Trans>Updates, reboots, agent upgrades and system services across your servers show up here.</Trans>
          </p>
        </EmptyState>
      </Panel>
    );
  } else if (rows.length === 0) {
    body = null;
  } else if (phone) {
    body = (
      <Panel>
        <ul className="fleet-history-list" aria-label={t`Fleet actions`}>
          {rows.map((row) => (
            <li key={row.id} className="fleet-history-item">
              <button type="button" className="fleet-history-open" onClick={() => open(row)}>
                <span className="fleet-history-mark" aria-hidden="true">
                  <Icon name={row.icon} size={16} />
                </span>
                <span className="fleet-history-text">
                  <span className="fleet-history-title">{row.title}</span>
                  <span className="fleet-history-sub fleet-history-servers-phone">{serverWords(row)}</span>
                  <span className="fleet-history-sub">
                    {wavesOf(row)} · {byWhen(row)}
                  </span>
                </span>
                <span className="fleet-history-state">
                  {state(row)}
                  {row.result ? <span className="fleet-history-result">{row.result}</span> : null}
                  {/* What the press does, as the wide table's button says it. */}
                  <span className="fleet-history-go">
                    {openWord(row.change.state)}
                    <Icon name="chevron-right" size={14} />
                  </span>
                </span>
              </button>
            </li>
          ))}
        </ul>
      </Panel>
    );
  } else {
    // The table is its own card, as every list's is.
    body = <Table columns={columns} rows={rows} onRowClick={open} caption={t`Fleet actions`} />;
  }

  return (
    <Page
      title={t`Fleet actions`}
      actions={isEmpty ? undefined : newAction()}
      phoneAction={isEmpty ? undefined : newAction()}
    >
      {failed}
      {body}
      {more}
    </Page>
  );
}
