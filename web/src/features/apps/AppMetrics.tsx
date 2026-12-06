// SPDX-License-Identifier: AGPL-3.0-only

import { ContainerUsageUnread, type ServiceInfo } from "@dockwell/api";
import { cx, Metric, Panel } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";

import { formatBytes } from "../../lib/format";
import { appOf } from "./app";
import { type AppUsageProblem, type AppUsageSeries, useAppUsage, useAppUsageProblem } from "./usage";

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
  const problem = useAppUsageProblem(service);
  if (!usage) {
    return (
      <Panel title={t`Metrics`}>
        {problem ? (
          <UsageProblem problem={problem} />
        ) : (
          <p className="app-muted app-metrics-empty">
            <Trans>No usage reported yet</Trans>
          </p>
        )}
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

function UsageProblem({ problem }: { problem: AppUsageProblem }) {
  const { serverName, reason } = problem;
  switch (reason) {
    case ContainerUsageUnread.NO_CGROUP_V2:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>The agent on {serverName} can't read cgroup v2, so app CPU and memory aren't measured.</Trans>
          </p>
          <p className="app-muted">
            <Trans>
              Enable cgroup v2 (<code>systemd.unified_cgroup_hierarchy=1</code>) on {serverName} and reboot.
            </Trans>
          </p>
        </div>
      );
    case ContainerUsageUnread.PERMISSION_DENIED:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>The agent on {serverName} can't read container cgroups because permission was denied.</Trans>
          </p>
          <p className="app-muted">
            <Trans>
              Give the agent read access to <code>/sys/fs/cgroup</code> and <code>/proc</code>, then restart it.
            </Trans>
          </p>
        </div>
      );
    case ContainerUsageUnread.CONTROLLERS_MISSING:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>The cgroup v2 memory controller isn't enabled on {serverName}, so app usage isn't measured.</Trans>
          </p>
          <p className="app-muted">
            <Trans>
              Enable the memory controller (<code>cgroup_enable=memory</code>) on {serverName} and reboot.
            </Trans>
          </p>
        </div>
      );
    case ContainerUsageUnread.CGROUP_NOT_FOUND:
      return (
        <div className="app-metrics-problem">
          <p className="app-metrics-problem-fact">
            <Trans>
              The agent on {serverName} can't find this container's cgroup under <code>/sys/fs/cgroup</code>.
            </Trans>
          </p>
          <p className="app-muted">
            <Trans>
              Run the agent in the host's cgroup namespace with <code>/sys/fs/cgroup</code> mounted.
            </Trans>
          </p>
        </div>
      );
  }
}
