// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type HostSshKeys, type Plan, type StepProgress } from "@dockwell/api";
import { Button, Callout } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { CopyButton } from "../servers/CopyButton";

export function SshProofs({ plan, progress, id }: { plan: Plan; progress: readonly StepProgress[]; id: string }) {
  const { t } = useLingui();
  const client = createClient(ChangeService, useTransport());
  const permission = useMay()(ChangeService.method.manageSshKeyRotation, { install: true });
  const [problem, setProblem] = useState("");
  const waiting = progress.filter((s) => s.sshKeys?.phase === "waiting");
  const total = plan.resources.filter((r) => r.sshKeys?.removed && !r.sshKeys.passwordRoute).length;
  const count = progress.filter((s) => s.sshKeys?.proof).length;
  if (!total || !progress.length) return null;
  const manage = async (action: string, serverId = "") => {
    try {
      await client.manageSshKeyRotation({ id, serverId, action });
    } catch (error) {
      setProblem(sentence(error));
    }
  };
  return (
    <div className="ssh-sheet">
      <strong aria-live="polite">{t`${count} of ${total} proven`}</strong>
      {waiting.length ? (
        <Callout
          tone="warning"
          title={
            plan.resources.some((r) => r.sshKeys?.mode === "replace" && !r.sshKeys.restore)
              ? t`Sign in with the new key`
              : t`Sign in with the kept key`
          }
        >{t`Use your key's path in place of ~/.ssh/id_ed25519.`}</Callout>
      ) : null}
      {waiting.map((s) => {
        const command = s.sshKeys?.command ?? "";
        const name = plan.servers.find((server) => server.serverId === s.serverId)?.serverName ?? s.serverId;
        return (
          <div className="ssh-sheet" key={s.serverId}>
            <strong>{name}</strong>
            <code>{command}</code>
            <div>
              <CopyButton label={t`Copy SSH command for ${name}`} text={command} />
              <Button
                {...permission.off}
                variant="ghost"
                size="sm"
                onClick={() => manage("skip", s.serverId)}
              >{t`Skip`}</Button>
            </div>
          </div>
        );
      })}
      {waiting.length ? (
        <div>
          <Button {...permission.off} size="sm" onClick={() => manage("stop")}>{t`Stop rotation`}</Button>
        </div>
      ) : null}
      {problem ? <Callout tone="critical">{problem}</Callout> : null}
    </div>
  );
}

export function SshKeyDetails({ keys, live }: { keys: HostSshKeys; live: StepProgress | undefined }) {
  const { t } = useLingui();
  const proof = live?.sshKeys?.proof;
  const peer = proof?.peer;
  const port = proof?.listener.split(":").at(-1);
  return (
    <div className="plan-install ssh-sheet">
      {keys.added ? (
        <code>
          + {keys.added.fingerprint} {keys.added.comment}
        </code>
      ) : null}
      {keys.removed ? (
        <code>
          − {keys.removed.fingerprint} {keys.removed.comment}
        </code>
      ) : null}
      {keys.passwordRoute ? (
        <span>{t`Removal requires password sign-in and another unrestricted key.`}</span>
      ) : keys.removed ? (
        <span>
          {t`Key to keep`} <code>{keys.kept?.fingerprint}</code>
        </span>
      ) : null}
      {keys.mode === "replace" && !keys.restore ? (
        <span>{t`The pending key expires after 24 hours without proof.`}</span>
      ) : null}
      {keys.cloudInit ? <span>{t`Cloud-init may restore this key when the server is rebuilt.`}</span> : null}
      {keys.sessions.map((s) => (
        <span key={s.peer}>
          {s.peer} ·{" "}
          {s.fingerprint === keys.removed?.fingerprint
            ? t`Signed in with the old key. The session stays open.`
            : s.fingerprint || t`Key unknown`}
        </span>
      ))}
      {proof ? <span>{t`Proven from ${peer} to port ${port}. Other addresses aren't checked.`}</span> : null}
    </div>
  );
}
