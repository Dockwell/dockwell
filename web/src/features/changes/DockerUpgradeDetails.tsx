// SPDX-License-Identifier: AGPL-3.0-only

import { ConnectError, createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DatabaseService,
  type HostDockerUpgrade,
  type Plan,
  type StepProgress,
  StepState,
} from "@dockwell/api";
import { Button } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { useChangeSheet } from "./ChangeSheet";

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
  const { t } = useLingui();
  const transport = useTransport();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [released, setReleased] = useState(false);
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
  const keeps = u.transaction?.keepsRunning;
  const duration = u.restartSeconds;
  const count = u.containers.length;
  const managed = u.containers.filter((c) => c.managed && c.state !== "stopped").length;
  const external = u.containers.filter((c) => !c.managed && c.state !== "stopped").length;
  return (
    <div className="plan-install plan-engine">
      <span>
        {u.install?.kind} · {u.install?.repository}
      </span>
      {keeps ? (
        <span>{t`Live-restore keeps containers running across this patch. Neither containerd nor runc changes.`}</span>
      ) : (
        <>
          <strong>
            {t`${managed} managed and ${external} other containers stop`}
            {duration ? t` for about ${duration} s` : null}
          </strong>
          <span>{t`Connections through this ingress drop, including WebSockets and uploads.`}</span>
        </>
      )}
      {u.downtime.map((line) => (
        <span key={line}>{line}</span>
      ))}
      {u.controlAccess ? (
        <>
          <span>{t`The panel domain goes offline. Connect through localhost:7600 with a code, recovery code or dockwell recover.`}</span>
          <code>{u.controlAccess}</code>
        </>
      ) : null}
      <details>
        <summary>{t`Inventory · ${count} containers`}</summary>
        <ul className="plan-install-packages">
          {u.containers.map((c) => {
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
                      : c.restarts
                        ? t`Docker restarts it`
                        : t`Stays down`;
            return (
              <li key={c.id}>
                <strong>{c.managed ? c.service || c.name : c.name}</strong>
                <code title={c.id}>{c.id.slice(0, 12)}</code>
                <span>
                  {c.project || "Docker"} · {c.state} · {c.effective}
                  {c.configured !== c.effective ? ` (${c.configured})` : ""}
                </span>
                <span>{fate}</span>
              </li>
            );
          })}
        </ul>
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
      {d?.notes.map((n) => (
        <span key={n}>{n}</span>
      ))}
      {d?.phase === "gate" ? (
        <div>
          <p>{live?.message}</p>
          <Button size="sm" loading={busy} onClick={() => manage("check")}>{t`Check again`}</Button>{" "}
          <Button size="sm" disabled={busy} onClick={() => manage("stop")}>{t`Stop`}</Button>
        </div>
      ) : null}
      {live?.state === StepState.FAILED && d?.held && !released ? (
        <>
          <span>{d.problem}</span>
          {d.recovery ? (
            <>
              <span>{t`Manual recovery only. Downgrading may damage Docker data.`}</span>
              <code>{d.recovery}</code>
            </>
          ) : null}
          <Button size="sm" loading={busy} onClick={() => manage("release")}>{t`Release hold`}</Button>
        </>
      ) : null}
      {released ? <span>{t`Hold released`}</span> : null}
      {error ? <span role="alert">{error}</span> : null}
    </div>
  );
}
