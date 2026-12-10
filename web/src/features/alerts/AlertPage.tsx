// SPDX-License-Identifier: AGPL-3.0-only

import { type Timestamp, timestampDate } from "@bufbuild/protobuf/wkt";
import { Code, ConnectError } from "@connectrpc/connect";
import { useQuery } from "@connectrpc/connect-query";
import {
  type Alert,
  AlertService,
  AlertState,
  AlertRule_Condition as Condition,
  AlertDeliveryOutcome_Code as DeliveryCode,
  AlertDeliveryOutcome_Reason as DeliveryReason,
  EventKind,
  type GetAlertIncidentResponse,
  AlertRule_Severity as Severity,
} from "@dockwell/api";
import {
  Callout,
  Icon,
  Loading,
  Panel,
  PHONE_QUERY,
  SkeletonCard,
  SkeletonRows,
  StatusBadge,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import type { ReactNode } from "react";

import { formatDateTime, formatPercent } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { EventTimeline } from "../activity/ActivityPage";
import { useActorWords } from "../activity/actor";
import { alertTitle, fleetAlertDetail } from "../activity/describe";
import { summaryMessageText } from "../activity/summaryMessage";
import { useControlPlaneNow } from "../servers/useFleet";
import { EmptyState } from "../shell/EmptyState";
import { Page } from "../shell/Page";
import { ReadFailed } from "../shell/ReadFailed";
import { RefLink } from "../shell/RefLink";
import { When } from "../shell/When";
import { AlertActions } from "./AlertActions";
import { AlertAcknowledge, Sending } from "./AlertCards";
import { useAlertKind } from "./alertKind";
import { firedRuleName, useCheckReason } from "./alertWords";
import { DeliveryWords } from "./DeliveryWords";
import { deliveryOutcome } from "./deliveryOutcome";
import { IncidentEvidence, incidentActivity } from "./IncidentEvidence";
import { useRules } from "./useAlerts";
import "./Alerts.css";

const ms = (t: Timestamp | undefined) => (t ? timestampDate(t).getTime() : undefined);

export function AlertPage({ alertId }: { alertId: string }) {
  const { t, i18n } = useLingui();
  const incident = useQuery(
    AlertService.method.getAlertIncident,
    { id: alertId },
    {
      retry: false,
      refetchInterval: (q) => {
        const alert = q.state.data?.alert;
        if (!alert || alert.state !== AlertState.FIRING) return false;
        return Date.now() < (ms(q.state.data?.windowEnd) ?? 0) ? 15_000 : 60_000;
      },
    },
  );
  const alert = incident.data?.alert;
  const title = alert ? alertTitle(alert, i18n) : t`Alert`;
  const back = (
    <Link to="/alerts" className="alerts-back">
      <Icon name="arrow-left" size={16} />
      <Trans>Alerts</Trans>
    </Link>
  );
  return (
    <Page
      title={title}
      breadcrumb={back}
      // A phone's header has the arrow alone, as every page's has.
      backLink={
        <Link to="/alerts" className="mobile-header-button" aria-label={t`Back to alerts`}>
          <Icon name="arrow-left" size={20} />
        </Link>
      }
      badge={alert ? <State alert={alert} /> : undefined}
      // Taking it, from its page as from its card, so "Nobody yet" comes with the way to change it.
      actions={alert ? <AlertAcknowledge alert={alert} /> : undefined}
      lead={alert ? fleetAlertDetail(alert, i18n) || <Lead alert={alert} /> : undefined}
      phoneSub={alert?.condition === Condition.DATABASE_UNREACHABLE ? <Lead alert={alert} /> : undefined}
      className="alerts alert-page"
    >
      {incident.data && alert ? (
        <Body
          alert={alert}
          incident={incident.data}
          retry={() => void incident.refetch()}
          retrying={incident.isFetching}
        />
      ) : incident.error && ConnectError.from(incident.error).code !== Code.NotFound ? (
        <ReadFailed
          error={incident.error}
          title={t`Can't load the incident`}
          onRetry={() => void incident.refetch()}
          retrying={incident.isFetching}
        />
      ) : incident.isPending ? (
        <Loading label={t`Loading the alert`} className="alerts-loading">
          <SkeletonCard lines={3} />
          <SkeletonCard flush>
            <SkeletonRows rows={2} lead="icon" />
          </SkeletonCard>
        </Loading>
      ) : (
        <EmptyState
          icon="alert"
          title={t`This alert is no longer available`}
          action={
            <RouterButtonLink to="/activity" search={{ kind: "alerts" }}>
              <Trans>Open Activity</Trans>
            </RouterButtonLink>
          }
        />
      )}
    </Page>
  );
}

function State({ alert }: { alert: Alert }) {
  const { t } = useLingui();
  if (alert.state !== AlertState.FIRING) return <StatusBadge status="healthy" label={t`Resolved`} labelIsState />;
  return alert.severity === Severity.CRITICAL ? (
    <StatusBadge status="down" label={t`Critical`} variant="pill" labelIsState />
  ) : (
    <StatusBadge status="degraded" label={t`Warning`} variant="pill" labelIsState />
  );
}

/** Where it is and what it's about, each a link to its own page. */
function Lead({ alert }: { alert: Alert }) {
  const kind = useAlertKind()(alert.condition);
  const parts: ReactNode[] = [];
  const databaseUnreachable = alert.condition === Condition.DATABASE_UNREACHABLE;
  if ((alert.condition === Condition.SERVICE_DOWN || databaseUnreachable) && alert.subjectId) {
    parts.push(
      <RefLink key="app" kind="app" id={alert.subjectId} look="plain">
        {alert.subjectName || alert.subjectId}
      </RefLink>,
    );
  } else if (databaseUnreachable && alert.subjectName) {
    parts.push(alert.subjectName);
  }
  if (alert.serverId) {
    parts.push(
      <Link key="server" to="/servers/$serverId" params={{ serverId: alert.serverId }}>
        {alert.serverName || alert.serverId}
      </Link>,
    );
  }
  parts.push(kind);
  if (databaseUnreachable && alert.where) parts.push(alert.where);
  return (
    <span className={databaseUnreachable ? "alert-database-lead" : undefined}>
      {parts.map((part, i) => (
        // biome-ignore lint/suspicious/noArrayIndexKey: a fixed, short list
        <span key={i}>
          {i > 0 ? " · " : null}
          {part}
        </span>
      ))}
    </span>
  );
}

function Body({
  alert,
  incident,
  retry,
  retrying,
}: {
  alert: Alert;
  incident: GetAlertIncidentResponse;
  retry: () => void;
  retrying: boolean;
}) {
  const { t, i18n } = useLingui();
  // A phone's head has no room for actions, so taking it sits under who has it, as M-Incident has it.
  const phone = useMediaQuery(PHONE_QUERY);
  const words = useTimeWords();
  const actorWords = useActorWords();
  const now = useControlPlaneNow(30_000);
  const rule = useRules().data?.rules.find((r) => r.id === alert.ruleId);
  const checkReason = useCheckReason();
  // Its own messages, as the control plane keeps them for it, each with how it went (#794).
  const deliveries = useQuery(
    AlertService.method.listAlertDeliveries,
    { alertId: alert.id },
    {
      refetchInterval: (query) =>
        query.state.data?.deliveries.some((delivery) => deliveryOutcome(delivery).code === DeliveryCode.PENDING)
          ? 5_000
          : false,
    },
  );

  const opened = ms(alert.openTime) ?? 0;
  const resolved = ms(alert.resolveTime);
  const open = alert.state === AlertState.FIRING;
  const lasted = words.span(Math.max(0, (resolved ?? now) - opened));
  const when = (time: Timestamp | undefined) => (time ? formatDateTime(timestampDate(time), i18n.locale) : "");
  // A time a person reads at a glance: how long ago, under a day, with the exact time on hover.
  const ago = (time: Timestamp | undefined, key: string) => (time ? <When key={key} at={timestampDate(time)} /> : "");

  const summaries = new Map(
    [...incident.changes, ...incident.changesWhileOpen].map((change) => [
      change.changeId,
      change.summaryMessage ? summaryMessageText(change.summaryMessage, change.summary, i18n) : change.summary,
    ]),
  );
  const own = incident.events.filter((e) => e.kind === EventKind.ALERT);
  const further = incidentActivity(incident);
  const firingEvent = own.find((e) => e.action === "alert.firing");

  const sent = deliveries.data?.deliveries ?? [];
  const by = alert.acknowledgeTime ? actorWords(alert.acknowledgedBy) : undefined;

  const facts: [string, ReactNode][] = [
    [t`Fired`, ago(alert.openTime, "fired")],
    [open ? t`Open for` : t`Lasted`, lasted],
  ];
  if (!open) facts.push([t`Resolved`, ago(alert.resolveTime, "resolved")]);
  if (alert.checkTimeout) {
    facts.push([t({ message: "Last run", context: "uptime check" }), checkReason(alert.checkTimeout)]);
    if (alert.checkFailures) facts.push([t`Failed runs in a row`, alert.checkFailures]);
  }
  if (alert.condition === Condition.DISK_FULL && alert.where) {
    facts.push([t`Mount point`, <code key="mount">{alert.where}</code>]);
  }
  if (alert.condition === Condition.DISK_FULL || alert.condition === Condition.MEMORY_HIGH) {
    facts.push([t`In use when it fired`, formatPercent(alert.value, i18n.locale)]);
  }
  const kind = useAlertKind()(alert.condition);
  facts.push([
    t`Rule`,
    <span key="rule">
      {firedRuleName(alert, i18n, rule) || kind}
      {rule?.expression ? (
        <>
          {" "}
          · <code>{rule.expression}</code>
        </>
      ) : null}
    </span>,
  ]);
  facts.push([
    t`Acknowledged`,
    by ? (
      <span key="by" title={by.full === by.name ? undefined : by.full}>
        {by.name} · {ago(alert.acknowledgeTime, "acknowledged")}
      </span>
    ) : open ? (
      t`Nobody yet`
    ) : (
      t`Nobody did`
    ),
  ]);
  facts.push([t`Sending`, <Sending key="sending" alert={alert} sent={when(alert.sentTime)} />]);

  return (
    <div className="alerts-columns">
      <div className="alerts-main alert-main">
        {/* How it ended comes first once it has: nothing here needs doing any more. */}
        {!open ? <Callout tone="info">{t`It resolved ${when(alert.resolveTime)}, after ${lasted}.`}</Callout> : null}
        <Panel title={t`What the rule saw`}>
          {open ? <AlertActions alert={alert} size="md" /> : null}
          <dl className="alert-facts">
            {facts.map(([term, value]) => (
              <div key={term}>
                <dt>{term}</dt>
                <dd>{value}</dd>
              </div>
            ))}
          </dl>
          {phone ? (
            <div className="alert-phone-acknowledge">
              <AlertAcknowledge alert={alert} />
            </div>
          ) : null}
        </Panel>

        <IncidentEvidence incident={incident} now={now} summaries={summaries} retry={retry} retrying={retrying} />
      </div>

      <aside className="alerts-side">
        <Panel
          title={t`This alert`}
          actions={
            <Link
              to="/activity"
              search={firingEvent ? { ...further, event: firingEvent.id } : further}
              className="alerts-history"
            >
              <Trans>Activity</Trans>
            </Link>
          }
        >
          {own.length > 0 ? (
            <EventTimeline events={own} now={now} summaries={summaries} framed={false} />
          ) : (
            <p className="alerts-muted alerts-note">
              <Trans>Nothing more has happened to it.</Trans>
            </p>
          )}
        </Panel>

        <Panel
          title={t`Messages about it`}
          actions={
            <span className="alerts-muted">
              {sent.length > 0 ? plural(sent.length, { one: "# message", other: "# messages" }) : null}
            </span>
          }
        >
          {sent.length === 0 ? (
            <p className="alerts-muted alerts-note">
              {alert.muted ? <Trans>A mute holds what it would send.</Trans> : <Trans>Nothing was sent for it.</Trans>}
            </p>
          ) : (
            <ul className="alert-sent">
              {sent.map((d) => {
                const { code, lastAttempt, reason } = deliveryOutcome(d);
                const limited =
                  code === DeliveryCode.RATE_LIMITED ||
                  (code === DeliveryCode.PENDING &&
                    (reason === DeliveryReason.WAIT_RATE_LIMIT || lastAttempt?.code === DeliveryCode.RATE_LIMITED));
                const pending = code === DeliveryCode.PENDING;
                const skipped = code === DeliveryCode.RESOLVED_BEFORE_SEND || code === DeliveryCode.CHANNEL_REMOVED;
                return (
                  <li key={`${d.channel}-${String(d.time?.seconds)}-${d.about}`}>
                    <span className="alert-sent-to">
                      <StatusBadge
                        status={d.ok ? "healthy" : pending || skipped || limited ? "unknown" : "down"}
                        label={d.channel || t`Alert channel`}
                        meta={
                          d.ok
                            ? t`Delivered`
                            : limited
                              ? t`Rate limited`
                              : pending && lastAttempt
                                ? t`Retrying`
                                : pending
                                  ? t`Pending`
                                  : skipped
                                    ? t`Skipped`
                                    : t`Failed`
                        }
                      />
                    </span>
                    <span className="alerts-muted">{when(d.time)}</span>
                    <DeliveryWords delivery={d} actions />
                  </li>
                );
              })}
            </ul>
          )}
        </Panel>
      </aside>
    </div>
  );
}
