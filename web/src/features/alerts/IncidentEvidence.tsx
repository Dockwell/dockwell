// SPDX-License-Identifier: AGPL-3.0-only

import { type Timestamp, timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  AlertState,
  EventKind,
  type GetAlertIncidentResponse,
  type IncidentChange,
  IncidentLogState,
  IncidentMetricKind,
  IncidentSuspectReason,
  LogLevel,
  ServiceService,
} from "@dockwell/api";
import { Button, Icon, Panel, plainText, TimeSeriesChart } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useState } from "react";

import { formatBytes, formatClock, formatClockSeconds, formatPercent } from "../../lib/format";
import { type ActivitySearch, EventTimeline } from "../activity/ActivityPage";
import { useActorWords } from "../activity/actor";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";

const MINUTE = 60_000;
const stamp = (time: Timestamp | undefined) => (time ? timestampDate(time).getTime() : 0);

export function incidentActivity(incident: GetAlertIncidentResponse): ActivitySearch {
  if (incident.serviceId) return { resource: incident.serviceId };
  if (incident.alert?.serverId) return { server: incident.alert.serverId };
  return {};
}

export function IncidentEvidence({
  incident,
  now,
  summaries,
  retry,
  retrying,
}: {
  incident: GetAlertIncidentResponse;
  now: number;
  summaries: ReadonlyMap<string, string>;
  retry: () => void;
  retrying: boolean;
}) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const suspect = incident.suspect;
  const reason = useSuspectReason(suspect?.reason);
  const logMessage = useIncidentLogMessage(incident.logState);
  const previous = suspect?.rollbackRevision ?? 0n;
  const target = `r${previous}`;
  const fired = stamp(incident.alert?.openTime);
  const serviceId = incident.serviceId;
  const from = fired - 5 * MINUTE;
  const to = fired + 5 * MINUTE;
  const health = incident.events.filter((event) => event.kind === EventKind.HEALTH);
  const serverId = incident.alert?.serverId;
  const firing = incident.alert?.state === AlertState.FIRING;
  const mayRollback = may(ServiceService.method.rollBackService, { environment: incident.serviceEnvironmentId });

  return (
    <Panel
      title={t`Incident evidence`}
      actions={
        <Link to="/activity" search={incidentActivity(incident)} className="alerts-history">
          <Trans>Activity</Trans>
        </Link>
      }
    >
      <div className="incident-evidence">
        <section className="incident-section">
          <h3>
            <Trans>What changed before it fired</Trans>
          </h3>
          {incident.changes.length > 0 ? (
            <ChangeList changes={incident.changes} />
          ) : incident.changesApplicable ? (
            <p className="alerts-muted">
              <Trans>Nothing changed in the 30 minutes before</Trans>
            </p>
          ) : (
            <Link to="/activity" search={{ kind: "changes" }}>
              <Trans>Open Activity</Trans>
            </Link>
          )}
          {suspect?.change ? (
            <div className="incident-suspect">
              <div>
                <strong>
                  <Trans>Possible trigger</Trans>
                </strong>
                <p>{reason}</p>
              </div>
              {firing && previous > 0n && serviceId ? (
                <Button
                  icon="undo"
                  {...mayRollback.off}
                  onClick={() =>
                    sheet.open({
                      kind: "plan",
                      make: () =>
                        createClient(ServiceService, transport).rollBackService({
                          id: serviceId,
                          revision: previous,
                        }),
                    })
                  }
                >
                  <Trans>Roll back to {target}</Trans>
                </Button>
              ) : null}
            </div>
          ) : null}
        </section>
        {incident.changesApplicable ? (
          <section className="incident-section">
            <h3>
              {firing ? <Trans>What has changed since it fired</Trans> : <Trans>What changed while it was open</Trans>}
            </h3>
            {incident.changesWhileOpen.length > 0 ? (
              <ChangeList changes={incident.changesWhileOpen} />
            ) : (
              <p className="alerts-muted">
                <Trans>No changes while the alert was open</Trans>
              </p>
            )}
          </section>
        ) : null}
        <section className="incident-section">
          <h3>
            <Trans>Metrics around firing</Trans>
          </h3>
          {incident.metrics.length > 0 ? (
            <IncidentCharts incident={incident} />
          ) : !incident.metricsUnavailable ? (
            <p className="alerts-muted">
              <Trans>No metrics were recorded in this window</Trans>
            </p>
          ) : null}
          {incident.metricsUnavailable ? (
            <div className="incident-links">
              <span className="alerts-muted">
                <Trans>Some metrics couldn't be loaded</Trans>
              </span>
              <Button size="sm" disabled={retrying} onClick={retry}>
                <Trans>Retry</Trans>
              </Button>
            </div>
          ) : null}
          {health.length > 0 ? <EventTimeline events={health} now={now} summaries={summaries} framed={false} /> : null}
        </section>

        {serviceId ? (
          <section className="incident-section">
            <h3>
              <Trans>App logs near firing</Trans>
            </h3>
            {incident.logs.length > 0 ? (
              <ol className="incident-logs">
                {incident.logs.map(({ container, line }, index) => (
                  // biome-ignore lint/suspicious/noArrayIndexKey: a bounded read can hold identical log lines
                  <li key={index} className={line?.level === LogLevel.ERROR ? "incident-log-error" : undefined}>
                    <time dateTime={new Date(stamp(line?.time)).toISOString()}>
                      {formatClockSeconds(new Date(stamp(line?.time)), i18n.locale)}
                    </time>
                    <code title={container}>
                      {plainText(line?.text ?? "")}
                      {line?.cutBytes ? " …" : ""}
                    </code>
                  </li>
                ))}
              </ol>
            ) : null}
            {incident.logState !== IncidentLogState.AVAILABLE ? <p className="alerts-muted">{logMessage}</p> : null}
            <div className="incident-links">
              {incident.logState === IncidentLogState.SERVER_AWAY && serverId ? (
                <Link to="/servers/$serverId" params={{ serverId }}>
                  <Icon name="server" size={14} />
                  <Trans>Check server</Trans>
                </Link>
              ) : null}
              {incident.logState === IncidentLogState.TIMED_OUT ? (
                <Button size="sm" disabled={retrying} onClick={retry}>
                  <Trans>Retry</Trans>
                </Button>
              ) : null}
              {suspect?.change &&
              (suspect.change.revision > 0n || suspect.change.changeId === incident.alert?.subjectId) ? (
                <Link to="/apps/$serviceId/logs" params={{ serviceId }} search={{ change: suspect.change.changeId }}>
                  <Icon name="terminal" size={14} />
                  <Trans>Full deploy log</Trans>
                </Link>
              ) : null}
              <Link to="/apps/$serviceId/logs" params={{ serviceId }} search={{ from, to }}>
                <Icon name="terminal" size={14} />
                <Trans>Logs at firing time</Trans>
              </Link>
            </div>
          </section>
        ) : null}
      </div>
    </Panel>
  );
}

function ChangeList({ changes }: { changes: IncidentChange[] }) {
  const { i18n } = useLingui();
  const actor = useActorWords();
  return (
    <ol className="incident-changes">
      {changes.map((change) => (
        <li key={change.changeId}>
          <time dateTime={new Date(stamp(change.time)).toISOString()}>
            {formatClock(new Date(stamp(change.time)), i18n.locale)}
          </time>
          <div>
            <Link to="/changes/$changeId" params={{ changeId: change.changeId }}>
              {change.summary || change.changeId}
            </Link>
            <span className="incident-meta">
              {change.revision > 0n ? (
                <code>
                  {change.resourceName ? `${change.resourceName} ` : ""}r{String(change.revision)}
                </code>
              ) : null}
              {change.actor ? <span>{actor(change.actor).name}</span> : null}
            </span>
          </div>
        </li>
      ))}
    </ol>
  );
}

function useSuspectReason(reason: IncidentSuspectReason | undefined) {
  const { t } = useLingui();
  switch (reason) {
    case IncidentSuspectReason.FAILED_CHANGE:
      return t`This is the change the alert reported as failed.`;
    case IncidentSuspectReason.LATEST_APP_CHANGE:
      return t`This was the latest change to the affected app before the alert fired.`;
    case IncidentSuspectReason.LATEST_SERVER_CHANGE:
      return t`This was the latest change to the affected server before the alert fired.`;
    default:
      return undefined;
  }
}

function useIncidentLogMessage(state: IncidentLogState) {
  const { t } = useLingui();
  switch (state) {
    case IncidentLogState.PERMISSION_REQUIRED:
      return t`Reading app logs requires the logs grant`;
    case IncidentLogState.SERVER_AWAY:
      return t`The server is away`;
    case IncidentLogState.NOT_KEPT:
      return t`No app logs were kept for this window`;
    case IncidentLogState.TIMED_OUT:
      return t`Reading app logs timed out`;
    default:
      return t`App logs aren't available for this window`;
  }
}

function IncidentCharts({ incident }: { incident: GetAlertIncidentResponse }) {
  const { t, i18n } = useLingui();
  const [activeIndex, setActiveIndex] = useState<number | null>(null);
  const from = stamp(incident.windowStart);
  const to = stamp(incident.windowEnd);
  const fired = stamp(incident.alert?.openTime);
  const suspectTime = incident.suspect?.change?.time;
  const timestamps = Array.from({ length: Math.round((to - from) / MINUTE) + 1 }, (_, i) => from + i * MINUTE);
  const clock = (at: number) => formatClock(new Date(at), i18n.locale);
  const firedAt = clock(fired);
  const changedAt = suspectTime ? clock(stamp(suspectTime)) : "";
  const markers = [
    { index: (fired - from) / MINUTE, label: t`Alert fired at ${firedAt}`, style: "dashed" as const },
    ...(suspectTime && stamp(suspectTime) >= from && stamp(suspectTime) <= to
      ? [{ index: (stamp(suspectTime) - from) / MINUTE, label: t`Change at ${changedAt}` }]
      : []),
  ];
  const percent = (n: number) => formatPercent(n, i18n.locale);
  const bytes = (n: number) => formatBytes(n, i18n.locale);
  const kinds = {
    [IncidentMetricKind.UNSPECIFIED]: { title: t`Measurement`, format: percent },
    [IncidentMetricKind.CPU_PERCENT]: { title: t`CPU`, format: percent },
    [IncidentMetricKind.MEMORY_BYTES]: { title: t`Memory`, format: bytes },
    [IncidentMetricKind.MEMORY_PERCENT]: { title: t`Memory in use`, format: percent, max: 100 },
    [IncidentMetricKind.DISK_PERCENT]: { title: t`Fullest disk`, format: percent, max: 100 },
    [IncidentMetricKind.SERVER_REPORTING]: {
      title: t`Server reporting`,
      format: (n: number) => (n >= 1 ? t`Reporting` : t`No report`),
      max: 1,
    },
    [IncidentMetricKind.UPTIME_CHECK]: {
      title: t`Uptime check`,
      format: (n: number) => (n >= 1 ? t`Passed` : t`Failed`),
      max: 1,
    },
  };
  const legend = markers.map(({ label }) => label).join(" · ");
  return (
    <>
      <p className="alerts-muted incident-markers">{legend}</p>
      <div className="incident-charts">
        {Array.from(new Set(incident.metrics.map((m) => m.kind)), (kind) => {
          const { title, format, max } = { max: undefined, ...kinds[kind] };
          const metrics = incident.metrics.filter((m) => m.kind === kind);
          const series = metrics.map(({ source, points }, i) => {
            const values: (number | null)[] = timestamps.map(() => null);
            for (const p of points) {
              const index = Math.round((stamp(p.time) - from) / MINUTE);
              if (index >= 0 && index < values.length) values[index] = p.value;
            }
            return { id: `${source}-${i}`, label: source || title, values, formatValue: format, dashed: i % 2 === 1 };
          });
          return (
            <TimeSeriesChart
              key={kind}
              title={title}
              timestamps={timestamps}
              series={series}
              markers={markers}
              max={max}
              height={112}
              formatAxis={format}
              formatTick={clock}
              formatHoverTime={clock}
              activeIndex={activeIndex}
              onActiveIndexChange={setActiveIndex}
              keyboardHint={t`Use the left and right arrows to read values over time.`}
            />
          );
        })}
      </div>
    </>
  );
}
