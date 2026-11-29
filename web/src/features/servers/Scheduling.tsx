// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useTransport } from "@connectrpc/connect-query";
import { ChangeService, type Server } from "@dockwell/api";
import { Button, Tag } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMemo } from "react";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import type { MenuAction } from "../shell/ActionMenu";
import "./Scheduling.css";

/**
 * Whether the scheduler places on a server (ADR 0118): Cordon, Drain and Uncordon
 * for its header menu, each a plan. With one server there's nothing to place
 * elsewhere, so there are none (PRD principle 4).
 */
export function useSchedulingActions(server: Server, fleet: boolean): MenuAction[] {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const may = useMay();
  const mayCordon = may(ChangeService.method.planCordonServer, { install: true });
  const mayDrain = may(ChangeService.method.planDrainServer, { install: true });
  const mayUncordon = may(ChangeService.method.planUncordonServer, { install: true });
  if (!fleet) return [];
  const serverIds = [server.id];
  const out: MenuAction[] = [];
  if (!server.cordoned && mayCordon.allowed) {
    out.push({
      id: "cordon",
      icon: "pause",
      label: t`Cordon`,
      onSelect: () => sheet.open({ kind: "plan", make: () => client.planCordonServer({ serverIds }) }),
    });
  }
  if (!server.drainChangeId && mayDrain.allowed) {
    out.push({
      id: "drain",
      icon: "upload",
      label: t`Drain`,
      onSelect: () => sheet.open({ kind: "plan", make: () => client.planDrainServer({ serverIds }) }),
    });
  }
  if (server.cordoned && !server.drainChangeId && mayUncordon.allowed) {
    out.push({
      id: "uncordon",
      icon: "play",
      label: t`Uncordon`,
      onSelect: () => sheet.open({ kind: "plan", make: () => client.planUncordonServer({ serverIds }) }),
    });
  }
  return out;
}

/** What a menu step says in the command bar, with the server's name. */
export function useSchedulingWords(): (id: string, name: string) => string | undefined {
  const { t } = useLingui();
  return (id, name) =>
    id === "cordon"
      ? t`Cordon ${name}`
      : id === "drain"
        ? t`Drain ${name}`
        : id === "uncordon"
          ? t`Uncordon ${name}`
          : undefined;
}

/**
 * A server's scheduling state, where it isn't the usual: Draining while a change
 * moves its replicas off it, with the change one step away, and Cordoned once it
 * takes no new replica, with Uncordon beside it for whoever may.
 */
export function SchedulingState({ server, compact }: { server: Server; compact?: boolean }) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const may = useMay()(ChangeService.method.planUncordonServer, { install: true });
  const name = server.name;
  if (server.drainChangeId) {
    const id = server.drainChangeId;
    return (
      <span className="scheduling-state">
        <Tag label={t`Draining`} />
        {compact ? null : (
          <Button variant="ghost" size="sm" onClick={() => sheet.open({ kind: "change", id })}>
            <Trans>Follow it</Trans>
          </Button>
        )}
      </span>
    );
  }
  if (!server.cordoned) return null;
  return (
    <span className="scheduling-state">
      <Tag label={t`Cordoned`} />
      {may.allowed && !compact ? (
        <Button
          variant="ghost"
          size="sm"
          aria-label={t`Uncordon ${name}`}
          onClick={() =>
            sheet.open({ kind: "plan", make: () => client.planUncordonServer({ serverIds: [server.id] }) })
          }
        >
          <Trans>Uncordon</Trans>
        </Button>
      ) : null}
    </span>
  );
}
