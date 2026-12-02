// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { type Server, ServerService } from "@dockwell/api";
import { Button, Callout, Glyph, Sheet, TextField, TONE } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { type FormEvent, type ReactNode, useEffect, useId, useMemo, useRef, useState } from "react";

import { reasonOf, sentence } from "../../lib/errors";
import { useMay } from "../auth/may";
import type { MenuAction } from "../shell/ActionMenu";
import { ServerSheetName } from "./ServerSheetName";
import { LONGEST_SERVER_NAME, type ServerNameProblem, serverNameProblem, typedServerName } from "./serverName";
import { useFleet } from "./useFleet";
import "./RenameServerSheet.css";

/**
 * Rename, for a server's menus, and its sheet while it's open, for whoever may
 * rename a server; nothing for anyone else.
 */
export function useRenameServer(server: Server | undefined): { action: MenuAction | undefined; sheet: ReactNode } {
  const { t } = useLingui();
  const may = useMay()(ServerService.method.renameServer);
  const [open, setOpen] = useState(false);
  if (!server || !may.allowed) return { action: undefined, sheet: null };
  return {
    action: { id: "rename", icon: "edit", label: t`Rename`, onSelect: () => setOpen(true) },
    sheet: open ? <RenameServerSheet server={server} onClose={() => setOpen(false)} /> : null,
  };
}

/**
 * Gives a server another name (ADR 0128): its name, selected, to type over, checked
 * against the rules and the fleet's other names as it's typed, and Rename once it's
 * one the server may have. Every screen reads the new name from the fleet's stream.
 */
export function RenameServerSheet({ server, onClose }: { server: Server; onClose: () => void }) {
  const { t } = useLingui();
  const transport = useTransport();
  const client = useMemo(() => createClient(ServerService, transport), [transport]);
  const fleet = useFleet();
  const others = fleet.status === "connecting" ? [] : fleet.servers;
  const field = useRef<HTMLInputElement>(null);
  const stateId = useId();
  const [name, setName] = useState(server.name);
  const [refused, setRefused] = useState<{ name: string; message: string }>();
  const [failure, setFailure] = useState<string>();
  const [busy, setBusy] = useState(false);
  const current = server.name;
  const wanted = name.trim();
  const problem = serverNameProblem(wanted, others, server.id);
  const same = wanted === current;
  const ready = problem === undefined && !same && !busy && refused?.name !== wanted;

  // The name is there to type over, as a rename mostly changes all of it.
  useEffect(() => {
    field.current?.select();
  }, []);

  const save = async (event?: FormEvent) => {
    event?.preventDefault();
    if (!ready) return;
    setBusy(true);
    setFailure(undefined);
    try {
      await client.renameServer({ id: server.id, name: wanted });
      onClose();
    } catch (err) {
      // What the control plane refused is said where the live check says it.
      if (reasonOf(err) === "invalid") setRefused({ name: wanted, message: sentence(err) });
      else setFailure(sentence(err));
      setBusy(false);
      field.current?.focus();
    }
  };

  const take = (next: string) => {
    setName(next);
    setRefused(undefined);
    field.current?.focus();
  };
  const error =
    refused?.name === wanted
      ? refused.message
      : problem && !(problem.kind === "empty" && name === "")
        ? problemWords(problem, wanted, take)
        : undefined;
  const free = problem === undefined && !same && refused?.name !== wanted;

  return (
    <Sheet
      open
      // One field: a small sheet in the middle, not a drawer the height of the screen.
      compact
      initialFocusRef={field}
      title={t`Rename server`}
      subtitle={<ServerSheetName name={current} />}
      onClose={onClose}
      footer={
        <>
          <span className="dw-sheet-note">
            <Trans>This goes in the activity log</Trans>
          </span>
          <Button variant="ghost" onClick={onClose}>
            <Trans>Cancel</Trans>
          </Button>
          <Button variant="primary" loading={busy} disabled={!ready} onClick={() => void save()}>
            <Trans>Rename</Trans>
          </Button>
        </>
      }
    >
      <form onSubmit={save} className="rename-server-form">
        {failure ? <Callout tone="critical">{failure}</Callout> : null}
        <TextField
          ref={field}
          label={t`Name`}
          autoCapitalize="none"
          autoCorrect="off"
          autoComplete="off"
          spellCheck={false}
          maxLength={LONGEST_SERVER_NAME + 8}
          value={name}
          error={error}
          aria-describedby={free ? stateId : undefined}
          suffix={
            free ? (
              <span id={stateId} className="rename-server-state" aria-live="polite">
                <Glyph shape={TONE.healthy.shape} size={9} />
                <span>
                  <Trans context="a server name">Free</Trans>
                </span>
              </span>
            ) : undefined
          }
          hint={t`Lowercase letters, digits and hyphens. Apps keep running.`}
          onChange={(event) => {
            setName(typedServerName(event.target.value));
            setFailure(undefined);
          }}
        />
      </form>
    </Sheet>
  );
}

/** What's wrong with a name, said as it's typed, with the way to a free one where it's taken. */
function problemWords(problem: ServerNameProblem, name: string, take: (next: string) => void) {
  switch (problem.kind) {
    case "empty":
      return <Trans>Name the server, such as web-2.</Trans>;
    case "long":
      return (
        <Trans>
          This is {problem.length} characters, and a name has at most {LONGEST_SERVER_NAME}.
        </Trans>
      );
    case "character":
      return <Trans>A name has only letters, digits and hyphens. Leave out {problem.character}.</Trans>;
    case "edge":
      return <Trans>Start and end it with a letter or a digit.</Trans>;
    case "double":
      return <Trans>Use one hyphen at a time.</Trans>;
    case "taken":
      return (
        <>
          <Trans>Another server is named {name}.</Trans>{" "}
          <button type="button" className="rename-server-take" onClick={() => take(problem.next)}>
            <Trans>Use {problem.next}</Trans>
          </button>
        </>
      );
  }
}
