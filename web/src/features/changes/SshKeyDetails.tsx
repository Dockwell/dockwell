// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type HostSshKeys, type Plan, type StepProgress } from "@dockwell/api";
import { Button, Callout, TextField } from "@dockwell/ui";
import { useLingui } from "@lingui/react/macro";
import { useState } from "react";
import { sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import { useCopy } from "../servers/CopyButton";
import "../servers/SshTools.css";

function Command({ text, label }: { text: string; label: string }) {
  const { t } = useLingui();
  const { copy, copied } = useCopy(text);
  return (
    <div className="ssh-command">
      <code>{text}</code>
      <Button
        variant="secondary"
        size="sm"
        icon={copied ? "check" : "copy"}
        aria-label={copied ? t`Copied` : label}
        onClick={copy}
      >
        {copied ? t`Copied` : t`Copy`}
      </Button>
    </div>
  );
}

function KeyChoices({ keys }: { keys: HostSshKeys }) {
  return (
    <div>
      {[keys.kept, ...keys.alternativeKeys].map((key) =>
        key ? (
          <div key={key.fingerprint}>
            {key.comment || key.type} <code>{key.fingerprint}</code>
          </div>
        ) : null,
      )}
    </div>
  );
}

function RawCommand({ name, command }: { name: string; command: string }) {
  const { t } = useLingui();
  const [path, setPath] = useState("");
  const home = path.startsWith("~/");
  const quoted = `${home ? '"$HOME"/' : ""}'${(home ? path.slice(2) : path).replaceAll("'", "'\\''")}'`;
  const text = path ? command.replace("~/.ssh/id_ed25519", () => quoted) : command;
  return (
    <details className="ssh-raw">
      <summary>{t`Use SSH directly on ${name}`}</summary>
      <div className="ssh-sheet">
        <TextField
          label={t`Local key path`}
          mono
          placeholder="~/.ssh/id_ed25519"
          value={path}
          onChange={(e) => setPath(e.target.value)}
        />
        <Command label={t`Copy SSH command for ${name}`} text={text} />
      </div>
    </details>
  );
}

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
      setProblem("");
      await client.manageSshKeyRotation({ id, serverId, action });
    } catch (error) {
      setProblem(sentence(error));
    }
  };
  return (
    <div className="ssh-sheet">
      <strong aria-live="polite">{t`${count} of ${total} proven`}</strong>
      {waiting.length ? (
        <>
          <strong>
            {plan.resources.some((r) => r.sshKeys?.mode === "replace" && !r.sshKeys.restore)
              ? t`Sign in with the new key`
              : t`Sign in with the kept key`}
          </strong>
          <span>{t`Run this on your computer. Dockwell uses your SSH agent to prove each login.`}</span>
          <Command label={t`Copy Dockwell command`} text={`dockwell servers rotate-ssh-key --change ${id} --prove`} />
        </>
      ) : null}
      {waiting.map((s) => {
        const server = plan.servers.find((server) => server.serverId === s.serverId);
        const name = server?.serverName ?? s.serverId;
        const keys = server?.steps.find((step) => step.sshKeys)?.sshKeys;
        return (
          <div className="ssh-sheet ssh-proof" key={s.serverId}>
            <div className="ssh-proof-actions">
              <strong>{name}</strong>
              <Button
                {...permission.off}
                variant="ghost"
                size="sm"
                aria-label={t`Skip ${name}`}
                onClick={() => manage("skip", s.serverId)}
              >{t`Skip`}</Button>
            </div>
            {keys?.restore ? (
              <div>
                {keys.alternativeKeys.length
                  ? t`To undo, sign in with any of these keys.`
                  : t`To undo, sign in with this key.`}
                <KeyChoices keys={keys} />
              </div>
            ) : null}
            <RawCommand name={name} command={s.sshKeys?.command ?? ""} />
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
  const released = live?.sshKeys?.phase === "released" ? live.sshKeys.recoveryPhase : "";
  const peer = proof?.peer.replace(/:\d+$/, "").replace(/^\[|\]$/g, "");
  const port = proof?.listener.split(":").at(-1);
  return (
    <div className="plan-install ssh-sheet">
      {keys.newAccess ? <strong>{t`New access. The old key was absent on this server.`}</strong> : null}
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
        <div>
          {keys.alternativeKeys.length ? t`Sign in with any of these keys` : t`Key to keep`} <KeyChoices keys={keys} />
        </div>
      ) : null}
      {keys.mode === "replace" && released === "committed" ? (
        <span>{t`The temporary key remains in authorized_keys with its original expiry.`}</span>
      ) : keys.mode === "replace" && released === "permanent" ? (
        <span>{t`The new key is permanent and the old key remains.`}</span>
      ) : keys.mode === "replace" && !keys.restore ? (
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
