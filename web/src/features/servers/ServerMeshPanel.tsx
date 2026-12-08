// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeService, type Server, type ServerMeshAction, type ServerMeshPeer, ServerService } from "@dockwell/api";
import { Button, Icon, Loading, Panel, SkeletonRows, StatusBadge, Tag } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { CopyButton } from "./CopyButton";
import { keyStatus, MeshSettings, useMeshStates } from "./MeshCard";
import { MeshPairs } from "./MeshPairs";
import { meshPairs } from "./meshPairs";
import { useMeshWords } from "./meshWords";
import { serverStateKind, useServerState } from "./serverState";
import { useFleetView } from "./useFleet";
import "./ServerMeshPanel.css";

/**
 * How one server joins the fleet's private network, on its own page (#1049, E3):
 * its state, overlay address, container subnet, relay role, and each peer it talks to,
 * reusing the shared server state and pair rows from Servers' Private network card.
 * Hidden on a single-server install and for readers who may not view the private network.
 */
export function ServerMeshPanel({ server }: { server: Server }) {
  const { t } = useLingui();
  const { fleet, servers: fleetServers } = useFleetView();
  const may = useMay();
  const mayRead = may(ServerService.method.getServerMesh, { install: true });
  const mayPlan = may(ChangeService.method.planServerMesh, { install: true });
  const read = useQuery(
    ServerService.method.getServerMesh,
    {},
    {
      enabled: mayRead.allowed && fleet,
      refetchInterval: 10_000,
    },
  );
  const changes = useChangeSheet();
  const transport = useTransport();
  const [editing, setEditing] = useState(false);
  const states = useMeshStates();
  const serverState = useServerState()(server);
  const { problem } = useMeshWords();

  if (!fleet || !mayRead.allowed) return null;

  const mesh = read.data;
  const again = () => void read.refetch();
  const planMesh = () =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({}),
      onDone: again,
    });
  const openChange = (id: string) => changes.open({ kind: "change", id, onDone: again });
  const switchPath = (pathSwitch: NonNullable<ServerMeshPeer["pathSwitch"]>) =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({ pathSwitch }),
      onDone: again,
    });
  const act = (action: ServerMeshAction) => {
    if (action.kind === "configure") setEditing(true);
    else if (action.changeId) openChange(action.changeId);
    else planMesh();
  };
  const rotate = () =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({ rotateServerId: server.id }),
      onDone: again,
    });

  const allServers = mesh?.servers ?? [];
  const me = allServers.find((s) => s.serverId === server.id);
  const assigned = allServers.some((s) => s.address);
  const pending = mesh?.changeId ?? "";
  const live = (id: string) => {
    const known = fleetServers?.find((s) => s.id === id);
    return !known || serverStateKind(known.connection) === "live";
  };
  const myPairs = mesh
    ? meshPairs(allServers, live).filter((pair) => pair.from.id === server.id || pair.to.id === server.id)
    : [];

  const isRelay = Boolean(mesh && mesh.relayServerId === server.id);
  const away = serverState.kind !== "live";
  const meshKey = me ? states.key(me) : away ? (serverState.kind === "down" ? "down" : "waiting") : "not_joined";
  const stateLabel = me
    ? states.one(me)
    : away
      ? serverState.word
      : t({ context: "private network state", message: "Not in the network yet" });

  // One primary action in the header when this server or the fleet network asks for a plan.
  const leadAction = (() => {
    if (!mayPlan.allowed || !mesh || away) return null;
    if (me?.action) {
      return (
        <Button
          variant={me.action.kind === "configure" ? "secondary" : "primary"}
          size="sm"
          onClick={() => act(me.action as ServerMeshAction)}
        >
          {me.action.kind === "use_tailscale" ? (
            <Trans>Review Tailscale plan</Trans>
          ) : me.action.kind === "configure" ? (
            <Trans>Review options</Trans>
          ) : (
            <Trans>Review network plan</Trans>
          )}
        </Button>
      );
    }
    if (pending) {
      return (
        <Button variant="primary" size="sm" onClick={() => openChange(pending)}>
          <Trans>Review network plan</Trans>
        </Button>
      );
    }
    if (!assigned) {
      return (
        <Button variant="primary" size="sm" onClick={planMesh}>
          <Trans>Set up private network</Trans>
        </Button>
      );
    }
    if (!me?.address) {
      return (
        <Button variant="primary" size="sm" onClick={planMesh}>
          <Trans>Review network plan</Trans>
        </Button>
      );
    }
    return null;
  })();

  const hasFacts = Boolean(me?.address || me?.containerBlock || me?.endpoint || me?.endpointOverride || isRelay);

  return (
    <Panel
      title={t`Private network`}
      className="mesh-card server-mesh"
      actions={
        mayPlan.allowed && mesh ? (
          <>
            {leadAction}
            {me?.canRotateKey ? (
              <Button variant="secondary" size="sm" onClick={rotate}>
                <Trans>Rotate WireGuard key</Trans>
              </Button>
            ) : null}
            <Button variant={assigned ? "secondary" : "ghost"} size="sm" onClick={() => setEditing(true)}>
              {assigned ? <Trans>Configure</Trans> : <Trans>Options</Trans>}
            </Button>
          </>
        ) : undefined
      }
    >
      {read.isError ? (
        <div className="mesh-error" aria-live="polite">
          <Icon name="alert" size={14} />
          <span>
            {mesh ? (
              <Trans>Could not refresh the private network. These states may be out of date.</Trans>
            ) : (
              <Trans>Could not read the private network.</Trans>
            )}
          </span>
          <Button variant="ghost" size="sm" onClick={again}>
            <Trans>Try again</Trans>
          </Button>
        </div>
      ) : null}
      {!mesh && !read.isError ? (
        <Loading label={t`Reading the private network`}>
          <SkeletonRows rows={2} lead="icon" end="value" dense />
        </Loading>
      ) : null}
      {mesh ? (
        <>
          <div className="server-mesh-summary">
            <StatusBadge status={keyStatus(meshKey)} label={stateLabel} labelIsState />
            {isRelay ? <Tag words>{t`Relay`}</Tag> : null}
            {serverState.kind === "waiting" ? (
              <span className="server-mesh-note">
                <Trans>Nothing reported yet. It joins once its agent connects.</Trans>
              </span>
            ) : away && serverState.heard ? (
              <span className="server-mesh-note">{serverState.heard}</span>
            ) : !away && !assigned ? (
              <span className="server-mesh-note">
                <Trans>
                  Containers on different servers can't reach each other until the private network is set up.
                </Trans>
              </span>
            ) : !away && !me?.address ? (
              <span className="server-mesh-note">
                <Trans>This server hasn't joined the private network yet.</Trans>
              </span>
            ) : null}
          </div>
          {!away && me?.problem ? (
            <p className="mesh-server-problem server-mesh-problem">{problem(me.reason, me.problem)}</p>
          ) : null}
          {hasFacts ? (
            <dl className="server-mesh-facts">
              {me?.address ? (
                <div className="server-mesh-fact">
                  <dt>
                    <Trans>Overlay address</Trans>
                  </dt>
                  <dd>
                    <span className="fact-copy">
                      <code>{me.address}</code>
                      <CopyButton text={me.address} label={t`Copy ${me.address}`} />
                    </span>
                  </dd>
                </div>
              ) : null}
              {me?.containerBlock ? (
                <div className="server-mesh-fact">
                  <dt>
                    <Trans>Container subnet</Trans>
                  </dt>
                  <dd>
                    <code>{me.containerBlock}</code>
                  </dd>
                </div>
              ) : null}
              {me?.endpoint ? (
                <div className="server-mesh-fact">
                  <dt>
                    <Trans>Endpoint</Trans>
                  </dt>
                  <dd>
                    <code>{me.endpoint}</code>
                  </dd>
                </div>
              ) : null}
              {me?.endpointOverride ? (
                <div className="server-mesh-fact">
                  <dt>
                    <Trans>Endpoint override</Trans>
                  </dt>
                  <dd>
                    <code>{me.endpointOverride}</code>
                  </dd>
                </div>
              ) : null}
            </dl>
          ) : null}
          {serverState.kind === "waiting" ? null : (
            <MeshPairs
              pairs={myPairs}
              forServerId={server.id}
              onSwitchPath={mayPlan.allowed ? switchPath : undefined}
            />
          )}
        </>
      ) : null}
      {editing && mesh ? (
        <MeshSettings mesh={mesh} defaultServerId={server.id} onClose={() => setEditing(false)} onDone={again} />
      ) : null}
    </Panel>
  );
}
