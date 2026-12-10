// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import {
  type AlertChannelInfo,
  type AlertDelivery,
  AlertService,
  ChangeService,
  AlertRule_Severity as Severity,
} from "@dockwell/api";
import {
  BrandMark,
  Button,
  Callout,
  Icon,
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
import { Link } from "@tanstack/react-router";
import { type ReactNode, useEffect, useState } from "react";

import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { ActionMenu, type MenuAction } from "../shell/ActionMenu";
import { EmptyState } from "../shell/EmptyState";
import {
  ListNoMatch,
  ListPager,
  type ListRouteProps,
  ListToolbar,
  sortableColumns,
  useListPlace,
  useRowMenu,
} from "../shell/ListTools";
import { type ListSearch, pagedRows, sortedRows } from "../shell/list";
import { ReadFailed } from "../shell/ReadFailed";
import { useWhenWords } from "../shell/When";
import { AlertsPage } from "./AlertsPage";
import { ChannelSheet } from "./ChannelSheet";
import { DeliverySummary, DeliveryWords, useDeliverySubject } from "./DeliveryWords";
import { type DeliveryState, deliveryCallout, deliveryState, deliveryStatus } from "./deliveryState";
import { channelConnection } from "./mail";
import {
  CHANNEL_KIND,
  channelStatus,
  isChannelType,
  routing,
  ruleCounts,
  useChannels,
  useDeliveries,
  useRules,
  useSendTest,
} from "./useAlerts";

/** When something was sent, as every time a person reads is said: how long ago under a day, then the date. */
function useWhen() {
  const words = useWhenWords();
  return (at: Date | undefined) => (at ? words(at) : "");
}

/** A channel's mark and name, with where it sends under them. */
function ChannelName({ channel, linkConnection = true }: { channel: AlertChannelInfo; linkConnection?: boolean }) {
  const { i18n } = useLingui();
  const kind = isChannelType(channel.type) ? CHANNEL_KIND[channel.type] : CHANNEL_KIND.webhook;
  const conn = channelConnection(channel);
  const suffix = channel.target.lastIndexOf(".");
  return (
    <div className="alerts-channel">
      <BrandMark brand={kind.brand} icon={kind.icon} />
      <div className="dw-cell">
        <span className="dw-cell-title">{channel.name}</span>
        <span className="alerts-channel-sub">
          {i18n._(kind.label)}
          {conn && linkConnection ? (
            <>
              {" · "}
              <Link
                to="/connections/$name"
                params={{ name: conn }}
                className="alerts-channel-link"
                onClick={(event) => event.stopPropagation()}
              >
                <code>{conn}</code>
              </Link>
            </>
          ) : null}
          {channel.target ? (
            <>
              {" · "}
              <code>
                {suffix > 0 ? (
                  <>
                    {channel.target.slice(0, suffix)}
                    <wbr />
                    {channel.target.slice(suffix)}
                  </>
                ) : (
                  channel.target
                )}
              </code>
            </>
          ) : null}
        </span>
      </div>
    </div>
  );
}

/**
 * The Channels tab: where alerts go, how each last went, what was sent lately,
 * and which channels each severity reaches, with a test for each.
 */
export interface ChannelsSearch extends ListSearch {
  edit?: string;
}

const SORT_KEYS = ["name", "state", "used", "last"] as const;

export function ChannelsTab({ search, onSearch }: ListRouteProps<ChannelsSearch>) {
  const { t, i18n } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const channels = useChannels();
  const deliveries = useDeliveries();
  const when = useWhen();
  const test = useSendTest();
  const [editing, setEditing] = useState<AlertChannelInfo | "new">();
  const list = channels.data?.channels ?? [];
  // A link that names a channel, as Alerts' "Edit channel" is, opens it once the list is read (#794).
  const { edit } = search;
  const named = edit ? list.find((c) => c.name === edit) : undefined;
  useEffect(() => {
    if (!named) return;
    setEditing(named);
    onSearch({ ...search, edit: undefined });
  }, [named, onSearch, search]);
  // The rules on, which send to every channel once there is one.
  const waiting = ruleCounts(useRules().data?.rules ?? []).on;

  const place = useListPlace(search, onSearch, SORT_KEYS);
  const context = useRowMenu<AlertChannelInfo>();
  const sheet = useChangeSheet();
  const may = useMay();
  const mayPlan = may(ChangeService.method.proposeChange, { install: true });
  const mayTest = may(AlertService.method.testAlertChannel, { install: true });
  const page = pagedRows(
    sortedRows(
      list.filter((channel) =>
        `${channel.name} ${channel.type} ${channelConnection(channel) ?? ""}`.toLowerCase().includes(place.query),
      ),
      place.sort,
      (channel, key) => {
        if (key === "state") return channelStatus(channel).status;
        if (key === "used") return channel.rules;
        if (key === "last") return channel.last?.time ? timestampDate(channel.last.time).getTime() : undefined;
        return channel.name;
      },
    ),
    place.page,
  );
  const actionsFor = (channel: AlertChannelInfo): MenuAction[] => [
    { id: "open", label: t`Open`, onSelect: () => setEditing(channel) },
    {
      id: "remove",
      label: t`Remove`,
      icon: "trash" as const,
      danger: true,
      ...mayPlan.off,
      onSelect: () =>
        sheet.open({
          kind: "propose",
          summary: t`Remove the alert channel ${channel.name}`,
          edits: [{ resource: { kind: "alert.channel", name: channel.name }, delete: true }],
        }),
    },
  ];
  const add = (
    <Button variant="primary" icon="plus" onClick={() => setEditing("new")} {...mayPlan.off}>
      <Trans>Add channel</Trans>
    </Button>
  );

  const sendButton = (c: AlertChannelInfo) => (
    <Button
      size="sm"
      disabled={test.sending !== undefined}
      aria-label={t`Send a test to ${c.name}`}
      onClick={() => void test.send(c.name)}
      {...mayTest.off}
    >
      {test.sending === c.name ? <Trans>Sending…</Trans> : <Trans>Send test</Trans>}
    </Button>
  );

  const columns: TableColumn<AlertChannelInfo>[] = [
    { key: "name", primary: true, header: t`Channel`, render: (c) => <ChannelName channel={c} /> },
    {
      key: "state",
      header: t`Status`,
      width: 156,
      render: (c) => {
        const s = channelStatus(c);
        return <StatusBadge status={s.status} label={i18n._(s.word)} labelIsState />;
      },
    },
    {
      key: "used",
      header: t`Used by`,
      width: 84,
      render: (c) =>
        c.rules > 0 ? (
          plural(c.rules, { one: "# rule", other: "# rules" })
        ) : (
          <span className="alerts-muted">{t`No rules`}</span>
        ),
    },
    {
      key: "last",
      header: t`Last sent`,
      width: 220,
      render: (c) =>
        c.last ? (
          <div className="dw-cell">
            <span>{when(c.last.time ? timestampDate(c.last.time) : undefined)}</span>
            <span className="alerts-channel-sub alerts-channel-last">
              <DeliverySummary delivery={c.last} />
            </span>
          </div>
        ) : (
          <span className="alerts-muted">{t`Nothing yet`}</span>
        ),
    },
    {
      key: "test",
      header: <span className="dw-sr">{t`Actions`}</span>,
      width: 140,
      align: "right",
      render: (channel) => (
        <span className="list-row-actions">
          {sendButton(channel)}
          <ActionMenu label={t`Actions for ${channel.name}`} actions={actionsFor(channel)} />
        </span>
      ),
    },
  ];

  const failing = list.filter((c) => c.last && deliveryState(c.last) === "failed").length;
  const newest = list
    .map((c) => (c.last?.time ? timestampDate(c.last.time) : undefined))
    .filter((d): d is Date => d !== undefined)
    .sort((a, b) => b.getTime() - a.getTime())[0];
  const summary = [
    plural(list.length, { one: "# channel", other: "# channels" }),
    failing > 0 ? plural(failing, { one: "# failing", other: "# failing" }) : t`none failing`,
    ...(newest ? [t`last sent ${when(newest)}`] : []),
  ].join(" · ");

  let body: ReactNode;
  if (channels.error) {
    body = (
      <ReadFailed
        error={channels.error}
        title={t`Can't load the channels`}
        onRetry={() => void channels.refetch()}
        retrying={channels.isFetching}
      />
    );
  } else if (!channels.data) {
    body = (
      <Table columns={columns} rows={[]} caption={t`Alert channels`} loading loadingLabel={t`Loading the channels`} />
    );
  } else if (list.length === 0) {
    body = (
      <EmptyState icon="bell" title={t`Nowhere to send alerts yet`} action={add}>
        {waiting > 0
          ? plural(waiting, {
              one: "# rule sends to it once there's one.",
              other: "# rules send to it once there's one.",
            })
          : null}
      </EmptyState>
    );
  } else {
    body = (
      <div className="alerts-columns alerts-channels">
        <section className="alerts-main">
          <div className="alerts-heading">
            <h2 className="dw-text-heading">
              <Trans>Channels</Trans>
            </h2>
            <span className="alerts-muted">{summary}</span>
          </div>
          {test.last ? <TestResult result={test.last} onClose={test.clear} /> : null}
          <ListToolbar place={place} label={t`Filter alert channels`} />
          {page.total === 0 ? (
            <ListNoMatch clear={place.clearQuery} />
          ) : phone ? (
            <ul className="alerts-phone-list">
              {page.rows.map((c) => {
                const s = channelStatus(c);
                const conn = channelConnection(c);
                return (
                  <li key={c.id} className="alerts-phone-row">
                    <div className="alerts-phone-main">
                      <button type="button" className="alerts-phone-open" onClick={() => setEditing(c)}>
                        <ChannelName channel={c} linkConnection={false} />
                        <StatusBadge status={s.status} label={i18n._(s.word)} labelIsState />
                      </button>
                      {conn ? (
                        <Link
                          to="/connections/$name"
                          params={{ name: conn }}
                          className="alerts-channel-link alerts-phone-conn"
                        >
                          <span>
                            <Trans>
                              Via <code>{conn}</code>
                            </Trans>
                          </span>
                        </Link>
                      ) : null}
                      {c.last ? (
                        <span className="alerts-channel-sub">
                          <DeliverySummary delivery={c.last} />
                        </span>
                      ) : null}
                    </div>
                    {sendButton(c)}
                    <ActionMenu label={t`Actions for ${c.name}`} actions={actionsFor(c)} />
                  </li>
                );
              })}
            </ul>
          ) : (
            <Table
              className="alerts-channels-table"
              columns={sortableColumns(columns, place, SORT_KEYS)}
              rows={page.rows}
              caption={t`Alert channels`}
              onRowClick={setEditing}
              onRowContextMenu={(channel, at, row) =>
                context.open(channel, at, row, {
                  label: t`Actions for ${channel.name}`,
                  actions: actionsFor(channel),
                })
              }
            />
          )}
          <ListPager page={page} onPage={place.setPage} />
          {context.element}
          <Deliveries query={deliveries} />
        </section>
        <aside className="alerts-side">
          <Routing />
        </aside>
      </div>
    );
  }

  return (
    <AlertsPage
      actions={list.length > 0 ? add : undefined}
      phoneAction={
        list.length > 0 && mayPlan.allowed ? (
          <button
            type="button"
            className="mobile-header-button"
            aria-label={t`Add channel`}
            onClick={() => setEditing("new")}
          >
            <Icon name="plus" size={20} />
          </button>
        ) : undefined
      }
    >
      {body}
      {editing ? (
        <ChannelSheet channel={editing === "new" ? undefined : editing} onClose={() => setEditing(undefined)} />
      ) : null}
    </AlertsPage>
  );
}

/** How a test from the list went, until it's closed or another is sent. */
function TestResult({
  result,
  onClose,
}: {
  result: { name: string; delivery?: AlertDelivery; error?: unknown };
  onClose: () => void;
}) {
  const { t, i18n } = useLingui();
  const { name } = result;
  const close = (
    <Button
      size="sm"
      variant="ghost"
      icon="x"
      aria-label={t`Close`}
      onClick={onClose}
      className="alerts-result-close"
    />
  );
  if (!result.delivery && !result.error) return null;
  const state = result.delivery ? deliveryState(result.delivery) : "failed";
  const word = i18n._(deliveryStatus[state].word);
  return (
    <Callout
      {...deliveryCallout(state)}
      title={
        result.error
          ? t`Dockwell didn't send a test to ${name}`
          : state === "delivered"
            ? t`The test reached ${name}`
            : state === "failed"
              ? t`The test didn't reach ${name}`
              : t`${name}: ${word}`
      }
    >
      {result.delivery ? <DeliveryWords delivery={result.delivery} actions /> : sentence(result.error)}
      {close}
    </Callout>
  );
}

/** A message, and every channel it went to at once. */
interface Sent {
  id: string;
  at: Date | undefined;
  about: string;
  results: Map<DeliveryState, string[]>;
}

/** Deliveries of one message to several channels, which go within a second of each other, as one row. */
function group(deliveries: readonly AlertDelivery[]): Sent[] {
  const out: Sent[] = [];
  for (const d of deliveries) {
    const at = d.time ? timestampDate(d.time) : undefined;
    const prev = out.at(-1);
    const state = deliveryState(d);
    if (prev && prev.about === d.about && prev.at && at && Math.abs(prev.at.getTime() - at.getTime()) < 1000) {
      const channels = prev.results.get(state);
      if (channels) channels.push(d.channel);
      else prev.results.set(state, [d.channel]);
      continue;
    }
    out.push({
      id: `${at?.getTime() ?? 0}-${out.length}`,
      at,
      about: d.about,
      results: new Map([[state, [d.channel]]]),
    });
  }
  return out;
}

/** What was sent lately, newest first, and whether each arrived. */
function Deliveries({ query }: { query: ReturnType<typeof useDeliveries> }) {
  const { t, i18n } = useLingui();
  const phone = useMediaQuery(PHONE_QUERY);
  const when = useWhen();
  const subject = useDeliverySubject();
  const rows = group(query.data?.deliveries ?? []).slice(0, 20);
  const list = new Intl.ListFormat(i18n.locale, { style: "short", type: "conjunction" });
  const failed = rows.filter((r) => r.results.has("failed")).length;
  const results = (row: Sent) => (
    <div className="alerts-delivery-results">
      {[...row.results].map(([state, channels]) => {
        const { status, word } = deliveryStatus[state];
        return (
          <div key={state} className="alerts-delivery-result">
            <StatusBadge status={status} label={i18n._(word)} labelIsState />
            <span>{list.format(channels)}</span>
          </div>
        );
      })}
    </div>
  );
  const columns: TableColumn<Sent>[] = [
    { key: "at", header: t`Time`, width: 96, muted: true, render: (r) => when(r.at) },
    // What a delivery is about names its row, as Backups' What does (#1206 audit's re-check, N5).
    {
      key: "about",
      primary: true,
      header: t`Alert`,
      className: "alerts-delivery-about",
      render: (r) => subject(r.about),
    },
    { key: "result", header: t`Result`, width: 280, skeleton: "pill", render: results },
  ];
  return (
    <>
      <div className="alerts-heading alerts-heading-gap">
        <h2 className="dw-text-heading">
          <Trans>Recent deliveries</Trans>
        </h2>
        {query.data ? (
          <span className="alerts-muted">
            {rows.length === 0
              ? t`Nothing sent yet`
              : failed === 0
                ? t`None failed`
                : plural(failed, { one: "# failed", other: "# failed" })}
          </span>
        ) : null}
      </div>
      {query.isPending ? (
        phone ? (
          <Loading label={t`Loading alert deliveries`}>
            <SkeletonRows end="pill" />
          </Loading>
        ) : (
          <Table
            columns={columns}
            rows={[]}
            caption={t`Messages sent lately`}
            loading
            loadingLabel={t`Loading alert deliveries`}
          />
        )
      ) : !query.data && query.isError ? (
        <ReadFailed
          error={query.error}
          title={t`Can't load alert deliveries`}
          onRetry={() => void query.refetch()}
          retrying={query.isFetching}
        />
      ) : rows.length === 0 ? (
        <p className="alerts-muted alerts-note">
          <Trans>What Dockwell sends shows here, tests too, with what each channel answered.</Trans>
        </p>
      ) : phone ? (
        <ul className="alerts-phone-list">
          {rows.map((r) => (
            <li key={r.id} className="alerts-phone-delivery">
              <span className="alerts-delivery-about">{subject(r.about)}</span>
              {r.at ? <span className="alerts-muted">{when(r.at)}</span> : null}
              {results(r)}
            </li>
          ))}
        </ul>
      ) : (
        <Table columns={columns} rows={rows} density="compact" caption={t`Messages sent lately`} />
      )}
    </>
  );
}

/** Which channels what's critical reaches, and which a warning does, from the rules. */
function Routing() {
  const { t } = useLingui();
  const rules = useRules().data?.rules ?? [];
  const channels = useChannels().data?.channels ?? [];
  const routes = routing(rules, channels);
  return (
    <Panel title={t`Routing`}>
      <div className="alerts-routes">
        {routes.map((r) => (
          <div key={r.severity} className="alerts-route">
            <div className="alerts-route-head">
              {r.severity === Severity.CRITICAL ? (
                <StatusBadge status="down" label={t`Critical`} labelIsState />
              ) : (
                <StatusBadge status="degraded" label={t`Warning`} labelIsState />
              )}
              <span className="alerts-muted">{plural(r.rules, { one: "# rule", other: "# rules" })}</span>
            </div>
            {r.channels.length > 0 ? (
              <ul className="alerts-chips">
                {r.channels.map((name) => {
                  const c = channels.find((x) => x.name === name);
                  const kind = c && isChannelType(c.type) ? CHANNEL_KIND[c.type] : CHANNEL_KIND.webhook;
                  return (
                    <li key={name} className="alerts-chip">
                      <Icon name={kind.icon} size={14} />
                      {name}
                    </li>
                  );
                })}
              </ul>
            ) : (
              <p className="alerts-muted alerts-note">{t`Reaches no channel.`}</p>
            )}
          </div>
        ))}
        <p className="alerts-muted alerts-note">
          <Trans>A rule that names no channel sends to every one.</Trans>
        </p>
      </div>
    </Panel>
  );
}
