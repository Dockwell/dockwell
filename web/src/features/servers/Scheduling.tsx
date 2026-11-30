// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeService, type Server, ServerService } from "@dockwell/api";
import { Button, Callout, Loading, Panel, SkeletonRows, Tag } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useMemo, useState } from "react";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import type { MenuAction } from "../shell/ActionMenu";
import { RefLink } from "../shell/RefLink";
import { LossPolicyControls, RebalanceButton } from "./LossPolicyControls";
import { useFleetView } from "./useFleet";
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

/** Show where the scheduler could place replacements after a confirmed loss. */
export function ServerLossPreview({ server }: { server: Server }) {
  const { t } = useLingui();
  const { fleet } = useFleetView();
  const may = useMay()(ServerService.method.previewServerLoss, { install: true });
  const [show, setShow] = useState(false);
  const read = useQuery(
    ServerService.method.previewServerLoss,
    { serverId: server.id },
    {
      enabled: fleet && may.allowed && show,
    },
  );
  if (!fleet || !may.allowed) return null;
  return (
    <Panel
      title={t`Server loss`}
      actions={
        <Button size="sm" aria-expanded={show} onClick={() => setShow(!show)}>
          {show ? t`Hide placements` : t`Preview placements`}
        </Button>
      }
    >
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
          {read.isError ? (
            <Callout
              tone="warning"
              title={t`Could not check replacements`}
              actions={
                <Button size="sm" onClick={() => void read.refetch()}>
                  <Trans>Retry</Trans>
                </Button>
              }
            >
              <Trans>The current placements stay in use.</Trans>
            </Callout>
          ) : read.data ? (
            read.data.candidates.length > 0 ? (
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
                        : candidate.staysReason ||
                          candidate.targets.map((target) => (
                            <div key={target.serverId}>
                              <RefLink kind="server" id={target.serverId}>
                                {target.serverName}
                              </RefLink>{" "}
                              · {target.reason}
                            </div>
                          ))}
                    </dd>
                  </div>
                ))}
              </dl>
            ) : (
              <p className="loss-preview-detail">
                <Trans>No services are placed here.</Trans>
              </p>
            )
          ) : (
            <Loading label={t`Checking replacement placements`}>
              <SkeletonRows rows={2} lead="icon" end="value" dense />
            </Loading>
          )}
        </>
      ) : null}
    </Panel>
  );
}
