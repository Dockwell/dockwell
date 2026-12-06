// SPDX-License-Identifier: AGPL-3.0-only

import { ContainerUsageUnread, ServerService, type ServiceInfo, UpdateService } from "@dockwell/api";
import { cx, Loading, Metric, Panel, Skeleton } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";

import { formatBytes } from "../../lib/format";
import { useMay } from "../auth/may";
import { appOf } from "./app";
import {
  type AppUsageAbsence,
  type AppUsageProblem,
  type AppUsageSeries,
  useAppUsage,
  useAppUsageAbsence,
} from "./usage";

/** A share as a person reads it: whole from 10 up, to one place below, so 0.4 isn't 0. */
export function shareWords(percent: number): string {
  return percent >= 10 ? String(Math.round(percent)) : String(Math.round(percent * 10) / 10);
}

/**
 * Its CPU against what it may use: where it has a limit, the share of every
 * replica's limit together, the sum against the sum, so 3 replicas at half a CPU
 * each under a limit of 1 read 50%, not 150% (#848's review, M2); with none, of
 * one CPU.
 */
export function cpuOfLimit(service: ServiceInfo, usage: AppUsageSeries): { value: number; ofLimit: boolean } {
  const cpus = Number(appOf(service)?.resources?.cpus ?? "");
  return cpus > 0
    ? { value: usage.cpuNow / (cpus * usage.replicasNow), ofLimit: true }
    : { value: usage.cpuNow, ofLimit: false };
}

/**
 * What the app uses, as the App-Overview mock's Metrics card has it, first in the
 * aside (#797): its CPU and memory over the last 5 minutes, all replicas together,
 * each against its limit where it has one. Holds its place when no usage has been
 * reported yet, and explains when the server's agent can't read cgroups (#1073, I3).
 */
export function AppMetrics({ service }: { service: ServiceInfo }) {
  const { t, i18n } = useLingui();
  const usage = useAppUsage(service);
  const absence = useAppUsageAbsence(service);
  if (!usage) {
    return (
      <Panel title={t`Metrics`}>
        <UsageAbsent absence={absence} />
      </Panel>
    );
  }
  const cpu = cpuOfLimit(service, usage);
  const cpus = Number(appOf(service)?.resources?.cpus ?? "");
  const limit = usage.memoryLimit > 0 ? formatBytes(usage.memoryLimit, i18n.locale) : "";
  const cpuData =
    cpus > 0 ? usage.cpu.map((c, i) => (c === null ? null : c / (cpus * (usage.replicas[i] ?? 1)))) : usage.cpu;
  const missing = usage.missing;
  // With a server not reporting, its replicas aren't in the figures, so they aren't all (#852's review, L3).
  const span =
    missing > 0
      ? plural(missing, { one: "# server not reporting", other: "# servers not reporting" })
      : t`Last 5 minutes, all replicas`;
  return (
    <Panel title={t`Metrics`} actions={<span className="app-muted app-metrics-span">{span}</span>}>
      {/* While the panel can't hear the fleet, its last figures read as not current, as the overview's do (L4). */}
      <div className={cx("app-metrics", !usage.current && "is-stale")} aria-disabled={!usage.current || undefined}>
        <Metric
          label={t`CPU`}
          value={shareWords(cpu.value)}
          unit={cpu.ofLimit ? t`% of limit` : t`% of a CPU`}
          data={cpuData}
          min={0}
          {...(cpu.ofLimit ? { max: 100 } : {})}
        />
        <Metric
          label={t`Memory`}
          value={formatBytes(usage.memoryNow, i18n.locale)}
          unit={limit ? t`of ${limit}` : undefined}
          data={usage.memory}
          min={0}
          {...(usage.memoryLimit > 0 ? { max: usage.memoryLimit } : {})}
        />
      </div>
    </Panel>
  );
}

function UsageAbsent({ absence }: { absence: AppUsageAbsence }) {
  const { t } = useLingui();
  switch (absence.kind) {
    case "loading":
      return (
        <Loading label={t`Reading app usage`}>
          <div className="app-metrics">
            <MetricSkeleton label={t`CPU`} />
            <MetricSkeleton label={t`Memory`} />
          </div>
        </Loading>
      );
    case "stopped":
      return (
        <p className="app-muted app-metrics-empty">
          <Trans>No usage while it's stopped</Trans>
        </p>
      );
    case "disconnected":
      return (
        <p className="app-muted app-metrics-empty">
          {absence.serverName ? (
            t`${absence.serverName} isn't connected, so its usage isn't read`
          ) : (
            <Trans>None of its servers are connected, so its usage isn't read</Trans>
          )}
        </p>
      );
    case "problem":
      return <UsageProblem problem={absence.problem} />;
    case "empty":
      return (
        <p className="app-muted app-metrics-empty">
          <Trans>No usage reported yet</Trans>
        </p>
      );
  }
}

/** Matches a live Metric tile's structure and height so nothing below jumps when samples arrive. */
function MetricSkeleton({ label }: { label: string }) {
  return (
    <div className="dw-metric app-metric-skeleton" aria-hidden="true">
      <div className="dw-metric-label">{label}</div>
      <div className="dw-metric-row">
        <Skeleton width={76} height={32} />
      </div>
      <Skeleton width="100%" height={36} />
    </div>
  );
}

function UsageProblem({ problem }: { problem: AppUsageProblem }) {
  const may = useMay();
  // Only admins can act on host-level fixes; non-admins see the fact and consequence alone (#1073 N1).
  const showFix =
    may(UpdateService.method.getServerUpdates).allowed || may(ServerService.method.getHostToolbox).allowed;
  const { serverName, reason } = problem;
  switch (reason) {
    case ContainerUsageUnread.NO_CGROUP_V2:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>{serverName} doesn't run cgroup v2, so app CPU and memory aren't measured.</Trans>
          </p>
          {showFix ? (
            <p className="app-muted">
              <Trans>
                Add <code>systemd.unified_cgroup_hierarchy=1</code> to its kernel command line, or set{" "}
                <code>rc_cgroup_mode="unified"</code> on OpenRC, then reboot it.
              </Trans>
            </p>
          ) : null}
        </div>
      );
    case ContainerUsageUnread.CONTROLLERS_MISSING:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>{serverName}'s kernel has the memory controller off, so app CPU and memory aren't measured.</Trans>
          </p>
          {showFix ? (
            <p className="app-muted">
              <Trans>
                Add <code>cgroup_enable=memory</code> to its kernel command line, then reboot it.
              </Trans>
            </p>
          ) : null}
        </div>
      );
    case ContainerUsageUnread.PERMISSION_DENIED:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>
              The agent on {serverName} isn't allowed to read container cgroups, so app CPU and memory aren't measured.
            </Trans>
          </p>
          {showFix ? (
            <p className="app-muted">
              <Trans>
                Allow it to read <code>/sys/fs/cgroup</code> and <code>/proc</code> in AppArmor or SELinux, then restart
                the agent.
              </Trans>
            </p>
          ) : null}
        </div>
      );
    case ContainerUsageUnread.CGROUP_NOT_FOUND:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>
              The agent on {serverName} can't find its containers' cgroups, so app CPU and memory aren't measured.
            </Trans>
          </p>
          {showFix ? (
            <p className="app-muted">
              <Trans>Run Docker with its default cgroup parent, as rootful Docker does.</Trans>
            </p>
          ) : null}
        </div>
      );
    default:
      return (
        <p className="app-muted app-metrics-empty">
          <Trans>No usage reported yet</Trans>
        </p>
      );
  }
}
