// SPDX-License-Identifier: AGPL-3.0-only

import { timestampMs } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  MemberService,
  Role,
  StepUpAction,
  type Terminal,
  TerminalControlAction,
  type TerminalInvitation,
  TerminalService,
  type TerminalShare,
  TerminalShareMode,
} from "@dockwell/api";
import { Button, Callout, SelectField, Sheet } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link, useNavigate } from "@tanstack/react-router";
import { useMemo, useState } from "react";

import { sentence } from "../../lib/errors";
import { useTimeWords } from "../../lib/time";
import { withStepUpIfAsked } from "../auth/stepUp";

export function TerminalInvitations({
  invitations,
  onOpen,
}: {
  invitations: TerminalInvitation[];
  onOpen: (terminalId: string, invitationId: string) => void;
}) {
  const { t } = useLingui();
  const words = useTimeWords();
  const navigate = useNavigate();
  const transport = useTransport();
  const client = useMemo(() => createClient(TerminalService, transport), [transport]);
  const [busy, setBusy] = useState<string>();
  const [error, setError] = useState<string>();

  const answer = async (invitation: TerminalInvitation, open: boolean) => {
    setError(undefined);
    setBusy(invitation.invitationId);
    const { terminalId, invitationId, serverId } = invitation;
    try {
      if (!open) {
        await client.revokeTerminalShare({ terminalId, invitationId });
        return;
      }
      const { terminal } = await withStepUpIfAsked(
        transport,
        StepUpAction.ACCEPT_TERMINAL_JOIN,
        `${terminalId}:${invitationId}`,
        (proof) => client.acceptTerminal({ terminalId, invitationId, proof }),
      );
      if (terminal) {
        onOpen(terminalId, invitationId);
        await navigate({
          to: "/servers/$serverId/terminal",
          params: { serverId },
          search: { terminalId },
        });
      }
    } catch (err) {
      setError(sentence(err));
    } finally {
      setBusy(undefined);
    }
  };

  return (
    <div className="terminal-invite-notices">
      {error ? (
        <Callout tone="critical" title={t`Couldn't answer the invitation`}>
          {error}
        </Callout>
      ) : null}
      {invitations.map((invitation) => {
        const owner = invitation.ownerName;
        const expires = invitation.expireTime
          ? words.span(Math.max(0, timestampMs(invitation.expireTime) - Date.now()))
          : "";
        return (
          <Callout
            key={invitation.invitationId}
            tone="info"
            title={
              invitation.mode === TerminalShareMode.JOIN
                ? t`${owner} invited you to join a terminal`
                : t`${owner} invited you to view a terminal`
            }
            actions={
              <>
                <Button
                  size="sm"
                  loading={busy === invitation.invitationId}
                  onClick={() => void answer(invitation, true)}
                >
                  <Trans>Open shared terminal</Trans>
                </Button>
                <Button
                  size="sm"
                  variant="ghost"
                  disabled={Boolean(busy)}
                  onClick={() => void answer(invitation, false)}
                >
                  <Trans>Decline invitation</Trans>
                </Button>
              </>
            }
          >
            <code>{invitation.title}</code>
            {expires ? <Trans> · Expires in {expires}</Trans> : null}
          </Callout>
        );
      })}
    </div>
  );
}

function ShareRow({ share, busy, revoke }: { share: TerminalShare; busy: boolean; revoke: () => void }) {
  const { t } = useLingui();
  const { name } = share;
  const access = share.mode === TerminalShareMode.JOIN ? t`Can request control` : t`Can view`;
  return (
    <li className="terminal-share-row">
      <div>
        <strong>{name}</strong>
        <span>
          {share.expireTime ? (
            <Trans>Invitation pending · {access}</Trans>
          ) : share.connected ? (
            share.hasControl ? (
              <Trans>Has control · {access}</Trans>
            ) : (
              <Trans>Watching · {access}</Trans>
            )
          ) : (
            <Trans>Away · {access}</Trans>
          )}
        </span>
      </div>
      <div className="terminal-share-actions">
        <Button size="sm" variant="ghost" disabled={busy} aria-label={t`Revoke access for ${name}`} onClick={revoke}>
          <Trans>Revoke access</Trans>
        </Button>
      </div>
    </li>
  );
}

export function TerminalSharingSheet({
  terminal,
  shares,
  canWrite,
  onClose,
  refresh,
}: {
  terminal: Terminal;
  shares: TerminalShare[];
  canWrite: boolean;
  onClose: () => void;
  refresh: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const client = useMemo(() => createClient(TerminalService, transport), [transport]);
  const members = useQuery(MemberService.method.listMembers, {});
  const [member, setMember] = useState("");
  const [mode, setMode] = useState(TerminalShareMode.VIEW);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const terminalId = terminal.id;
  const options = (members.data?.members ?? []).flatMap(({ user, you }) =>
    user &&
    !you &&
    (user.role === Role.ADMIN || user.role === Role.OWNER) &&
    !shares.some((share) => share.userId === user.id)
      ? [{ value: user.id, label: user.name || user.email }]
      : [],
  );

  const run = async (action: () => Promise<unknown>) => {
    setError(undefined);
    setBusy(true);
    try {
      await action();
    } catch (err) {
      setError(sentence(err));
    } finally {
      setBusy(false);
      refresh();
    }
  };

  const invite = () => {
    if (!member) return;
    void run(async () => {
      await withStepUpIfAsked(transport, StepUpAction.INVITE_TERMINAL_JOIN, `${terminalId}:${member}`, (proof) =>
        client.inviteTerminal({ terminalId, userId: member, mode, proof }),
      );
      setMember("");
    });
  };
  const control = (action: TerminalControlAction, userId?: string) =>
    void run(() => client.updateTerminalControl({ terminalId, action, userId }));

  return (
    <Sheet open onClose={onClose} title={t`Share session`} subtitle={terminal.title}>
      <div className="terminal-share-sheet">
        {error ? (
          <Callout tone="critical" title={<Trans>Couldn't update sharing</Trans>}>
            {error}
          </Callout>
        ) : null}
        {members.isSuccess && !options.length ? (
          <Callout
            tone="info"
            title={t`No eligible members to invite`}
            actions={
              <Link to="/settings/members">
                <Trans>Invite someone</Trans>
              </Link>
            }
          />
        ) : (
          <form
            onSubmit={(e) => {
              e.preventDefault();
              invite();
            }}
          >
            <SelectField
              label={t`Member`}
              options={[{ value: "", label: t`Choose an admin or the install owner` }, ...options]}
              value={member}
              onChange={(e) => setMember(e.target.value)}
              disabled={busy || !options.length}
              error={members.isError ? sentence(members.error) : undefined}
            />
            <SelectField
              label={t`Access`}
              options={[
                { value: String(TerminalShareMode.VIEW), label: t`View only` },
                { value: String(TerminalShareMode.JOIN), label: t`Join and request control` },
              ]}
              value={String(mode)}
              onChange={(e) =>
                setMode(
                  e.target.value === String(TerminalShareMode.JOIN) ? TerminalShareMode.JOIN : TerminalShareMode.VIEW,
                )
              }
              disabled={busy}
            />
            <Button type="submit" variant="primary" icon="users" loading={busy} disabled={!member || !options.length}>
              <Trans>Send invitation</Trans>
            </Button>
          </form>
        )}
        {shares.length || !canWrite ? (
          <section aria-label={t`Shared now`}>
            <div className="terminal-share-heading">
              <h3>
                <Trans>Shared now</Trans>
              </h3>
              {!canWrite ? (
                <Button size="sm" disabled={busy} onClick={() => control(TerminalControlAction.TAKE_BACK)}>
                  <Trans>Take back control</Trans>
                </Button>
              ) : null}
            </div>
            <ul className="terminal-share-list">
              {shares.map((share) => (
                <ShareRow
                  key={share.userId}
                  share={share}
                  busy={busy}
                  revoke={() => void run(() => client.revokeTerminalShare({ terminalId, userId: share.userId }))}
                />
              ))}
            </ul>
          </section>
        ) : null}
      </div>
    </Sheet>
  );
}

/** A control request is actionable from the terminal, even with the sharing sheet closed. */
export function TerminalControlRequests({ terminalId, shares }: { terminalId: string; shares: TerminalShare[] }) {
  const { t } = useLingui();
  const transport = useTransport();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string>();
  const request = shares.find((member) => member.requestingControl && member.connected);
  if (!request) return null;
  const { name, userId } = request;
  const decide = async (action: TerminalControlAction) => {
    setError(undefined);
    setBusy(true);
    try {
      await createClient(TerminalService, transport).updateTerminalControl({ terminalId, userId, action });
    } catch (err) {
      setError(sentence(err));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="terminal-shared-control">
      <span role="status">{t`${name} asked for control`}</span>
      <div className="terminal-share-actions">
        <Button size="sm" loading={busy} onClick={() => void decide(TerminalControlAction.HAND_OFF)}>
          <Trans>Hand over control</Trans>
        </Button>
        <Button
          size="sm"
          variant="ghost"
          disabled={busy}
          onClick={() => void decide(TerminalControlAction.DECLINE_REQUEST)}
        >
          <Trans>Decline control request</Trans>
        </Button>
      </div>
      {error ? <span role="alert">{error}</span> : null}
    </div>
  );
}

export function SharedTerminalControl({
  terminal,
  canWrite,
  connected,
  requested,
  changePending,
  focus,
  leave,
}: {
  terminal: Terminal;
  canWrite: boolean;
  connected: boolean;
  requested: boolean;
  changePending: boolean;
  focus: () => void;
  leave: () => Promise<void>;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const client = useMemo(() => createClient(TerminalService, transport), [transport]);
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string>();
  const viewOnly = terminal.shareMode === TerminalShareMode.VIEW;
  const run = async (action: () => Promise<unknown>) => {
    setSending(true);
    setError(undefined);
    try {
      await action();
    } catch (err) {
      setError(sentence(err));
    } finally {
      setSending(false);
    }
  };
  const ask = () =>
    void run(() =>
      client.updateTerminalControl({
        terminalId: terminal.id,
        action: requested ? TerminalControlAction.CANCEL_REQUEST : TerminalControlAction.REQUEST,
      }),
    );

  return (
    <div className="terminal-shared-control">
      <span role="status">
        {canWrite ? t`You have control` : viewOnly ? t`View only` : requested ? t`Control requested` : t`Watching live`}
      </span>
      <div className="terminal-share-actions">
        {canWrite ? (
          <Button variant="secondary" size="sm" onClick={focus}>
            <Trans>Focus terminal</Trans>
          </Button>
        ) : !viewOnly ? (
          <Button size="sm" loading={sending} disabled={!connected || changePending} onClick={ask}>
            {requested ? <Trans>Cancel control request</Trans> : <Trans>Request control</Trans>}
          </Button>
        ) : null}
        <Button variant="ghost" size="sm" disabled={sending} onClick={() => void run(leave)}>
          <Trans>Leave session</Trans>
        </Button>
      </div>
      {error ? <span role="alert">{error}</span> : null}
    </div>
  );
}
