// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DatabaseService,
  type HostDockerUpgrade,
  type Plan,
  type PlanNote,
  type StepProgress,
  StepState,
} from "@dockwell/api";
import { Button } from "@dockwell/ui";
import type { I18n } from "@lingui/core";
import { msg, plural } from "@lingui/core/macro";
import { useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "./ChangeSheet";

/** Keep the server's text for a newer reason this panel does not know yet. */
export function dockerNoteText(note: PlanNote, i18n: I18n) {
  const [name = "", peer = "", service = ""] = note.names;
  switch (note.reason) {
    case "docker_pool_wait":
      return i18n._(msg`${name} waits because pool:${peer} has reached its limit of ${service} per wave`);
    case "docker_wait":
      return i18n._(msg`${name} waits for ${peer} because both serve ${service}`);
    case "docker_stop":
      return i18n._(msg`${name} stops during the restart`);
    case "docker_serving":
      return i18n._(msg`${name} keeps serving from ${peer}`);
    case "docker_writes":
      return i18n._(msg`${name} pauses writes during the restart`);
    case "docker_standby":
      return i18n._(msg`${name} waits for its standby before writing`);
    case "docker_ingress_wait":
      return i18n._(msg`Accept downtime for ${name} or add an ingress, then plan again`);
    case "docker_ingress_accepted":
      return i18n._(msg`${name} goes down during the restart. Downtime accepted`);
    case "docker_ingress_unhealthy":
      return i18n._(msg`${name} has no other verified ingress. This step will wait`);
    case "docker_replica_wait":
      return i18n._(msg`${name} has no other healthy replica. This step will wait`);
    case "docker_down":
      return i18n._(msg`${name} goes down during the restart`);
    case "docker_skip_app":
      return i18n._(msg`${name} has no recent healthy report. Its health will not be checked after the upgrade`);
    case "docker_skip_upstream":
      return i18n._(msg`${name} is missing from an ingress. Its upstreams will not be checked after the upgrade`);
    case "docker_skip_route":
      return i18n._(msg`${name} did not pass its HTTPS check. It will not be checked after the upgrade`);
    case "docker_skip_http":
      return i18n._(msg`${name} uses HTTP. Routes without HTTPS aren't checked`);
    case "docker_skip_tunnel":
      return i18n._(msg`${name} has no direct HTTPS check. Tunnel-only routes are skipped`);
    case "docker_replica_gate":
      return i18n._(msg`${name} has no other healthy replica`);
    case "docker_ingress_gate":
      return i18n._(msg`${name} has no other verified ingress`);
    case "fleet_serving_copy":
      // A restart waits for a copy a fleet route sends to to come off (ADR 0147).
      return i18n._(msg`Waiting for ${name} to come off ${peer}, once another server is shown serving it`);
    case "docker_placement":
      return i18n._(msg`Pool membership or service, database or ingress placement changed. Stop and review a new plan`);
    default:
      return note.message;
  }
}

function DockerGateLink({ gate }: { gate: PlanNote }) {
  const { t } = useLingui();
  const services = useServices().data;
  const domain = gate.names[0];
  if (gate.reason === "docker_ingress_gate" && domain)
    return <Link to="/domains" search={{ q: domain }}>{t`Open ${domain}`}</Link>;
  const ref = gate.resource;
  const service = ref && services?.find((s) => s.resource?.scope === ref.scope && s.resource?.name === ref.name);
  if (!service || !ref) return null;
  const name = ref.name;
  return (
    <Link to="/apps/$serviceId" params={{ serviceId: service.id }} hash="replicas">{t`Open replicas for ${name}`}</Link>
  );
}

/** The checked services and routes on a failed host, using the same
 * resource scope and service name as the availability check. */
export function DockerFailureLinks({ plan, failure }: { plan: Plan; failure: StepProgress }) {
  const { serverId } = failure;
  const failed = failure.dockerUpgrade?.failedService;
  const services = useServices().data;
  const { t } = useLingui();
  const rules = plan.waveConstraints.filter((r) => r.servers.includes(serverId));
  const apps = services?.filter((s) =>
    failed
      ? failed.scope === s.resource?.scope && failed.name === s.resource?.name
      : rules.some(
          (r) =>
            (r.kind === "service" || r.kind === "primary") &&
            r.scope === s.resource?.scope &&
            r.name === s.resource?.name,
        ),
  );
  const domains = new Set(rules.filter((r) => r.kind === "route" || r.kind === "fleet").map((r) => r.name));
  return (
    <div className="plan-lead plan-links">
      <Link to="/servers/$serverId" params={{ serverId }}>
        {t`Open server`}
      </Link>
      {apps?.map((s) => (
        <Link key={s.id} to="/apps/$serviceId" params={{ serviceId: s.id }}>
          {s.resource?.name}
        </Link>
      ))}
      {[...domains].map((q) => (
        <Link key={q} to="/domains" search={{ q }}>
          {q}
        </Link>
      ))}
    </div>
  );
}

export function DockerPromotions({ plan }: { plan: Plan }) {
  const { t } = useLingui();
  const transport = useTransport();
  const sheet = useChangeSheet();
  return plan.waveConstraints
    .filter((r) => r.kind === "pair" && r.databaseId && plan.servers.some((s) => s.serverId === r.primary))
    .map((r) => {
      const server = r.servers.find((s) => s !== r.primary);
      if (!server) return null;
      return (
        <div key={r.databaseId + server} className="plan-rollout">
          {r.name}{" "}
          <Button
            size="sm"
            variant="secondary"
            onClick={() =>
              sheet.open({
                kind: "plan",
                make: () =>
                  createClient(DatabaseService, transport).promoteDatabaseReplica({ id: r.databaseId, server }),
              })
            }
          >{t`Promote replica`}</Button>
        </div>
      );
    });
}

export function DockerUpgradeDetails({
  upgrade: u,
  live,
  serverId,
  changeId,
}: {
  upgrade: HostDockerUpgrade;
  live: StepProgress | undefined;
  serverId: string;
  changeId: string;
}) {
  const { t, i18n } = useLingui();
  const d = live?.dockerUpgrade;
  const keeps = u.transaction?.keepsRunning;
  const duration = u.restartSeconds;
  const count = u.containers.length;
  const active = u.containers.filter((c) => c.state !== "stopped");
  const managed = active.filter((c) => c.managed && c.environment).length;
  const external = active.length - managed;
  const services = plural(managed, { one: "# Dockwell service", other: "# Dockwell services" });
  const others = plural(external, { one: "# other container", other: "# other containers" });
  const dispatched = live?.startTime !== undefined && d !== undefined;
  const notes = dispatched
    ? [...u.downtimeNotes.filter((n) => !n.reason.startsWith("docker_skip_")), ...d.skippedChecks]
    : u.downtimeNotes;
  const lines = u.downtimeNotes.length || notes.length ? notes.map((n) => dockerNoteText(n, i18n)) : u.downtime;
  return (
    <div className="plan-install plan-engine">
      <AvailabilityActions live={live} serverId={serverId} changeId={changeId} />
      <span>
        {u.install?.kind} · {u.install?.repository}
      </span>
      {keeps ? (
        <span>{t`Live-restore keeps containers running across this patch. Neither containerd nor runc changes.`}</span>
      ) : (
        <>
          <strong>
            {t`${services} and ${others} stop`}
            {duration ? t` for about ${duration} s` : null}
          </strong>
          <span>{t`Connections through this ingress drop, including WebSockets and uploads.`}</span>
        </>
      )}
      {lines.map((line) => (
        <span key={line}>{line}</span>
      ))}
      {u.controlAccess ? (
        <>
          <span>{t`The panel domain goes offline. Connect through localhost:7600 with a code, recovery code or dockwell recover.`}</span>
          <code>{u.controlAccess}</code>
        </>
      ) : null}
      <details>
        <summary>{count === 1 ? t`Inventory · 1 container` : t`Inventory · ${count} containers`}</summary>
        <ul className="plan-install-packages">
          {u.containers
            .toSorted((a, b) => a.project.localeCompare(b.project) || a.name.localeCompare(b.name))
            .map((c) => {
              const fate =
                c.state === "stopped"
                  ? t`Stays stopped`
                  : keeps
                    ? t`Keeps running`
                    : c.protectedPrimary
                      ? t`Waits for its database lease`
                      : c.managed
                        ? c.state === "paused"
                          ? t`Starts and pauses again`
                          : t`Starts again by ID`
                        : c.effective === "on-failure"
                          ? t`Restarts only after an error`
                          : c.restarts
                            ? t`Docker restarts it`
                            : t`Stays down`;
              return (
                <li key={c.id}>
                  <strong>{c.managed ? c.service || c.name : c.name}</strong>
                  <code title={c.id}>{c.id.slice(0, 12)}</code>
                  <span>
                    {c.environmentName || (c.environment ? t`Dockwell` : c.project || "Docker")} · {c.state} ·{" "}
                    {c.effective}
                    {c.configured !== c.effective ? ` (${c.configured})` : ""}
                  </span>
                  <span>{fate}</span>
                </li>
              );
            })}
        </ul>
        {u.volumes.length ? <p>{u.volumes.join(", ")}</p> : null}
        <span>{t`Volumes use local storage. The build cache stays and builds wait.`}</span>
      </details>
      <details>
        <summary>{t`Package versions`}</summary>
        <ul className="plan-install-packages">
          {u.transaction?.packages.map((p) => (
            <li key={p.name}>
              <strong>{p.name}</strong>
              <span className="plan-install-versions">
                {p.installed || t`New`} → {p.available}
              </span>
            </li>
          ))}
        </ul>
      </details>
    </div>
  );
}

export function AvailabilityActions({
  live,
  serverId,
  changeId,
}: {
  live: StepProgress | undefined;
  serverId: string;
  changeId: string;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [released, setReleased] = useState(false);
  const canManage = useMay()(ChangeService.method.manageDockerUpgrade, { install: true }).allowed;
  const d = live?.dockerUpgrade;
  const manage = async (action: string) => {
    setBusy(true);
    setError("");
    try {
      await createClient(ChangeService, transport).manageDockerUpgrade({ id: changeId, serverId, action });
      setReleased(action === "release");
    } catch (err) {
      setError(ConnectError.from(err).rawMessage);
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      {live?.state === StepState.FAILED && d?.problem && !released ? (
        <span className="plan-step-warn">{d.problem}</span>
      ) : null}
      {d?.notes.map((n) => (
        <span key={n}>{n}</span>
      ))}
      {canManage && live?.state === StepState.WAITING && d?.phase === "gate" ? (
        <div className="plan-links plan-engine-gate">
          {d.gate ? <DockerGateLink gate={d.gate} /> : null}{" "}
          <span>
            <Button size="sm" loading={busy} onClick={() => manage("check")}>{t`Check again`}</Button>{" "}
            <Button size="sm" disabled={busy} onClick={() => manage("stop")}>{t`Stop`}</Button>
          </span>
        </div>
      ) : null}
      {live?.state === StepState.FAILED && d?.held && !released ? (
        <>
          {d.recovery ? (
            <>
              <span>{t`Manual recovery only. Downgrading may damage Docker data.`}</span>
              <code>{d.recovery}</code>
            </>
          ) : null}
          {canManage ? (
            <Button size="sm" loading={busy} onClick={() => manage("release")}>{t`Release hold`}</Button>
          ) : null}
        </>
      ) : null}
      {released ? <span>{t`Hold released`}</span> : null}
      {error ? <span role="alert">{error}</span> : null}
    </>
  );
}
