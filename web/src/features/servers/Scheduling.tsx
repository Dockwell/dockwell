// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeService, Connection, type Server, ServerService } from "@dockwell/api";
import { Button, Loading, Panel, SkeletonRows, Tag } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMemo, useState } from "react";

import { useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import type { MenuAction } from "../shell/ActionMenu";
import { RefLink } from "../shell/RefLink";
import { LossPolicyControls, RebalanceButton } from "./LossPolicyControls";
import { usePlacementReason, useStaysReason } from "./placementWords";
import { useFleetView } from "./useFleet";
import "./Scheduling.css";

/**
 * Whether the scheduler places on a server (ADR 0118): Cordon, Drain and Uncordon
 * for its header menu, each a plan, and Follow the drain while one runs. With one
 * server there's nothing to place elsewhere, so there are none (PRD principle 4).
 */
export function useSchedulingActions(server: Server, fleet: boolean): MenuAction[] {
  return useSchedulingMenu(fleet)(server);
}

/**
 * The same, for any server, as a list's row menu needs them for each of its rows: a row's
 * state says it's cordoned or draining, and its menu holds the way back (ADR 0118).
 */
export function useSchedulingMenu(fleet: boolean): (server: Server) => MenuAction[] {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const may = useMay();
  const mayCordon = may(ChangeService.method.planCordonServer, { install: true }).allowed;
  const mayDrain = may(ChangeService.method.planDrainServer, { install: true }).allowed;
  const mayUncordon = may(ChangeService.method.planUncordonServer, { install: true }).allowed;
  return (server) => {
    if (!fleet) return [];
    const serverIds = [server.id];
    const out: MenuAction[] = [];
    const drain = server.drainChangeId;
    if (drain) {
      out.push({
        id: "follow-drain",
        icon: "activity",
        label: t`Follow the drain`,
        onSelect: () => sheet.open({ kind: "change", id: drain }),
      });
    }
    // Cordon and Drain change where the scheduler places, which only a connected server takes part in; one waiting
    // for its agent or gone quiet has nothing to stop taking or move off.
    const live = server.connection === Connection.CONNECTED;
    if (!server.cordoned && live && mayCordon) {
      out.push({
        id: "cordon",
        icon: "pause",
        label: t`Cordon`,
        onSelect: () => sheet.open({ kind: "plan", make: () => client.planCordonServer({ serverIds }) }),
      });
    }
    if (!drain && live && mayDrain) {
      out.push({
        id: "drain",
        icon: "upload",
        label: t`Drain`,
        onSelect: () => sheet.open({ kind: "plan", make: () => client.planDrainServer({ serverIds }) }),
      });
    }
    if (server.cordoned && !drain && mayUncordon) {
      out.push({
        id: "uncordon",
        icon: "play",
        label: t`Uncordon`,
        onSelect: () => sheet.open({ kind: "plan", make: () => client.planUncordonServer({ serverIds }) }),
      });
    }
    return out;
  };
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
          : id === "follow-drain"
            ? t`Follow the drain of ${name}`
            : undefined;
}

/**
 * A server's scheduling state, where it isn't the usual: Draining while a change moves
 * its replicas off it, and Cordoned once it takes no new replica, as a tag in words,
 * like the server's role beside it. In a list's row the way back is in the row's
 * menu; on the server's own page, withAction puts it beside the state: Follow it,
 * or Uncordon.
 */
export function SchedulingState({ server, withAction = false }: { server: Server; withAction?: boolean }) {
  const { t } = useLingui();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ChangeService, transport), [transport]);
  const may = useMay()(ChangeService.method.planUncordonServer, { install: true });
  const name = server.name;
  if (server.drainChangeId) {
    const id = server.drainChangeId;
    const tag = <Tag words>{t`Draining`}</Tag>;
    if (!withAction) return tag;
    return (
      <span className="scheduling-state">
        {tag}
        <Button variant="ghost" size="sm" onClick={() => sheet.open({ kind: "change", id })}>
          <Trans>Follow it</Trans>
        </Button>
      </span>
    );
  }
  if (!server.cordoned) return null;
  const tag = <Tag words>{t`Cordoned`}</Tag>;
  if (!withAction || !may.allowed) return tag;
  return (
    <span className="scheduling-state">
      {tag}
      <Button
        variant="ghost"
        size="sm"
        aria-label={t`Uncordon ${name}`}
        onClick={() => sheet.open({ kind: "plan", make: () => client.planUncordonServer({ serverIds: [server.id] }) })}
      >
        <Trans>Uncordon</Trans>
      </Button>
    </span>
  );
}

/**
 * What a confirmed loss of this server would move, in one line with its state: how many replicas move, and Preview,
 * which shows where each would go. A server that runs nothing placed has nothing to say, so it isn't shown (#1049, G3).
 */
export function ServerLossPreview({ server }: { server: Server }) {
  const { t } = useLingui();
  const { fleet } = useFleetView();
  const reasonWords = usePlacementReason();
  const staysWords = useStaysReason();
  const may = useMay()(ServerService.method.previewServerLoss, { install: true });
  const [show, setShow] = useState(false);
  // Whether anything runs here, from the apps the page has read already: a server running none has no Server loss,
  // so the panel never shows and then goes, and one that runs some holds its place while the count reads (#1049's
  // review, M2).
  const services = useServices();
  const runsHere = services.data?.some((s) => s.deployments.some((d) => d.serverId === server.id));
  const read = useQuery(
    ServerService.method.previewServerLoss,
    { serverId: server.id },
    {
      enabled: fleet && may.allowed && runsHere === true,
    },
  );
  if (!fleet || !may.allowed || !runsHere) return null;
  const candidates = read.data?.candidates ?? [];
  // No replica here after all: nothing to say.
  if (read.data && candidates.length === 0) return null;
  const name = server.name;
  const moving = candidates.filter((c) => !c.pinned && !c.staysReason && c.targets.length > 0).length;
  const line = read.isError
    ? t`Couldn't read what would move if ${name} goes down. Nothing moves until it's read.`
    : moving === 0
      ? t`If ${name} goes down, its replicas stay`
      : plural(moving, {
          one: `If ${name} goes down, # replica moves`,
          other: `If ${name} goes down, # replicas move`,
        });
  if (!read.data && !read.isError) {
    return (
      <Panel title={t`Server loss`} className="loss-preview">
        <Loading label={t`Reading what would move if ${name} goes down`}>
          <SkeletonRows rows={1} end="value" dense />
        </Loading>
      </Panel>
    );
  }
  return (
    <Panel title={t`Server loss`} className="loss-preview">
      <div className="loss-preview-line">
        <span>{line}</span>
        {read.isError ? (
          <Button size="sm" onClick={() => void read.refetch()}>
            <Trans>Retry</Trans>
          </Button>
        ) : (
          <Button size="sm" aria-expanded={show} onClick={() => setShow(!show)}>
            {show ? t`Hide` : t`Preview`}
          </Button>
        )}
      </div>
      {show ? (
        <>
          <p className="loss-preview-detail">
            <Trans>Opted-in stateless replicas move after the wait.</Trans>
          </p>
          <RebalanceButton
            servers={read.data?.rebalanceServers ?? []}
            target={{ serverId: server.id }}
            onApplied={() => void read.refetch()}
          />
          {read.data?.pool ? (
            <LossPolicyControls
              key={read.data.pool}
              target={{ pool: read.data.pool }}
              enabled={read.data.poolEnabled}
              boundSeconds={read.data.poolBoundSeconds}
              onApplied={() => void read.refetch()}
            />
          ) : null}
          {read.data && read.data.candidates.length > 0 ? (
            <dl className="loss-preview-list">
              {read.data.candidates.map((candidate) => (
                <div key={candidate.serviceId}>
                  <dt>
                    <RefLink kind="app" id={candidate.serviceId}>
                      {candidate.serviceName}
                    </RefLink>
                  </dt>
                  <dd>
                    {candidate.pinned
                      ? t`Pinned to this server`
                      : (candidate.staysReason && staysWords(candidate)) ||
                        candidate.targets.map((target) => (
                          <div key={target.serverId}>
                            <RefLink kind="server" id={target.serverId}>
                              {target.serverName}
                            </RefLink>{" "}
                            · {reasonWords(target)}
                          </div>
                        ))}
                  </dd>
                </div>
              ))}
            </dl>
          ) : null}
        </>
      ) : null}
    </Panel>
  );
}
