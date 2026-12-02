// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  type GetServerMeshResponse,
  type ServerMesh,
  type ServerMeshAction,
  type ServerMeshNetwork,
  type ServerMeshPeer,
  ServerService,
} from "@dockwell/api";
import { Advanced, Button, Panel, SelectField, Sheet, StatusBadge, TextField } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { useState } from "react";

import { formatBytes, formatDateTime } from "../../lib/format";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";

import "./MeshCard.css";

export function MeshCard({ showSetup }: { showSetup: boolean }) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const mayRead = may(ServerService.method.getServerMesh, { install: true });
  const mayPlan = may(ChangeService.method.planServerMesh, { install: true });
  const read = useQuery(
    ServerService.method.getServerMesh,
    {},
    {
      enabled: mayRead.allowed,
      refetchInterval: (query) => (showSetup || query.state.data?.retirements.length ? 10_000 : false),
    },
  );
  const changes = useChangeSheet();
  const transport = useTransport();
  const [editing, setEditing] = useState(false);
  const mesh = read.data;
  if (!mayRead.allowed || (!showSetup && !mesh?.retirements.length)) return null;
  const again = () => void read.refetch();
  const act = (action: ServerMeshAction) => {
    if (action.kind === "configure") {
      setEditing(true);
    } else if (action.changeId) {
      changes.open({ kind: "change", id: action.changeId, onDone: again });
    } else {
      changes.open({
        kind: "plan",
        make: () => createClient(ChangeService, transport).planServerMesh({}),
        onDone: again,
      });
    }
  };
  const rotate = (id: string) =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({ rotateServerId: id }),
      onDone: again,
    });
  const otherReview =
    mesh?.changeId && !mesh.servers.some((server) => server.action?.changeId === mesh.changeId) ? mesh.changeId : "";
  return (
    <Panel
      title={t`Private network`}
      actions={
        showSetup && mayPlan.allowed && mesh ? (
          <>
            {otherReview ? (
              <Button
                variant="primary"
                size="sm"
                onClick={() => changes.open({ kind: "change", id: otherReview, onDone: again })}
              >
                <Trans>Review mesh plan</Trans>
              </Button>
            ) : null}
            <Button variant="secondary" size="sm" onClick={() => setEditing(true)}>
              {mesh.servers.some((s) => s.address) ? <Trans>Configure mesh</Trans> : <Trans>Set up mesh</Trans>}
            </Button>
          </>
        ) : undefined
      }
    >
      {read.isError ? (
        <div aria-live="polite">
          <Trans>Could not read mesh status</Trans>{" "}
          <Button variant="ghost" size="sm" onClick={again}>
            <Trans>Try again</Trans>
          </Button>
        </div>
      ) : null}
      {mesh?.servers.map((server) => (
        <MeshServerRow
          key={server.serverId}
          server={server}
          onAction={mayPlan.allowed ? act : undefined}
          onRotate={mayPlan.allowed && server.canRotateKey ? rotate : undefined}
        />
      ))}
      {mesh && mesh.retirements.length > 0 ? (
        <details className="mesh-server" open>
          <summary>
            <Trans>Addresses held after removal</Trans>
          </summary>
          <ul>
            {mesh.retirements.map((removal) => {
              const waiting = new Intl.ListFormat(i18n.locale).format(removal.waitingServers);
              const away = new Intl.ListFormat(i18n.locale).format(removal.awayServers);
              return (
                <li key={removal.server}>
                  <Trans>
                    Before reusing the addresses for {removal.server}, waiting for {waiting} to confirm removal.
                  </Trans>
                  {away ? (
                    <>
                      {" "}
                      <Trans>Offline agents: {away}.</Trans>
                    </>
                  ) : null}
                </li>
              );
            })}
          </ul>
        </details>
      ) : null}
      {mesh && mesh.links.length > 0 ? (
        <details className="mesh-server">
          <summary>
            <Trans>Explicit links</Trans>
          </summary>
          <ul>
            {mesh.links.map((link) => (
              <li key={link.fromSubnet + link.toSubnet}>
                {networkLabel(link.from, link.fromSubnet)} ↔ {networkLabel(link.to, link.toSubnet)}
              </li>
            ))}
          </ul>
        </details>
      ) : null}
      {editing && mesh ? <MeshSettings mesh={mesh} onClose={() => setEditing(false)} onDone={again} /> : null}
    </Panel>
  );
}

function MeshServerRow({
  server,
  onAction,
  onRotate,
}: {
  server: ServerMesh;
  onAction?: (action: ServerMeshAction) => void;
  onRotate?: (id: string) => void;
}) {
  const { t } = useLingui();
  const [expanded, setExpanded] = useState(false);
  const state = () => {
    switch (server.state) {
      case "running":
        return t`Running`;
      case "waiting_agent":
        return t`Waiting for agent`;
      case "no_path":
        return t`No path to ${server.blockedPeer}`;
      case "checking_paths":
        return t`Checking paths`;
      case "starting":
        return t`Starting WireGuard`;
      case "needs_attention":
        return t`Needs attention`;
      default:
        return t`Not in the network yet`;
    }
  };
  const action = server.action;
  return (
    <div className="mesh-server-row">
      <details className="mesh-server" onToggle={(event) => setExpanded(event.currentTarget.open)}>
        <summary>
          <strong>{server.name}</strong>
          <StatusBadge
            status={server.state === "running" ? "running" : server.problem ? "degraded" : "unknown"}
            label={state()}
          />
          {server.address ? <code>{server.address}</code> : null}
        </summary>
        {expanded ? (
          <div className="mesh-details">
            {server.problem ? <div>{server.problem}</div> : null}
            {server.endpoint ? (
              <div>
                <Trans>Endpoint</Trans> <code>{server.endpoint}</code>
              </div>
            ) : null}
            {server.containerBlock ? (
              <div>
                <Trans>Container subnet</Trans> <code>{server.containerBlock}</code>
              </div>
            ) : null}
            {onRotate ? (
              <div>
                <Button variant="secondary" size="sm" onClick={() => onRotate(server.serverId)}>
                  <Trans>Rotate WireGuard key</Trans>
                </Button>
              </div>
            ) : null}
            {server.peers.length ? (
              <ul className="mesh-peers">
                {server.peers.map((peer) => (
                  <MeshPeer key={peer.serverId} peer={peer} />
                ))}
              </ul>
            ) : null}
          </div>
        ) : null}
      </details>
      {action && onAction ? (
        <Button
          variant={action.kind === "configure" ? "secondary" : "primary"}
          size="sm"
          onClick={() => onAction(action)}
        >
          {action.kind === "use_tailscale" ? (
            <Trans>Review Tailscale plan</Trans>
          ) : action.kind === "configure" ? (
            <Trans>Review options</Trans>
          ) : (
            <Trans>Review mesh plan</Trans>
          )}
        </Button>
      ) : null}
    </div>
  );
}

function MeshPeer({ peer }: { peer: ServerMeshPeer }) {
  const { t, i18n } = useLingui();
  const path = (kind: string) => {
    switch (kind) {
      case "public_ipv4":
        return t`Public IPv4`;
      case "public_ipv6":
        return t`Public IPv6`;
      case "tailscale":
        return t`Tailscale`;
      case "relay":
        return t`Dockwell relay`;
      default:
        return t`Previously reviewed`;
    }
  };
  const outcome = (status: string) => {
    switch (status) {
      case "passed":
        return t`Answered`;
      case "no_answer":
        return t`No answer`;
      case "no_address":
        return t`No address`;
      case "no_route":
        return t`No route`;
      case "refused":
        return t`Refused`;
      default:
        return t`Not checked yet`;
    }
  };
  const received = formatBytes(peer.receivedBytes, i18n.locale);
  const sent = formatBytes(peer.sentBytes, i18n.locale);
  const milliseconds = new Intl.NumberFormat(i18n.locale, { maximumFractionDigits: 1 });
  const planned = path(peer.plannedPath);
  return (
    <li>
      <div className="mesh-peer-heading">
        <strong>{peer.name}</strong>
        {peer.path ? <span>{path(peer.path)}</span> : null}
        {peer.relayServer ? (
          <span>
            <Trans>via {peer.relayServer}</Trans>
          </span>
        ) : null}
        {peer.plannedPath ? (
          <span>
            <Trans>Proposed path {planned}</Trans>
          </span>
        ) : null}
        {peer.running ? <StatusBadge status="running" label={t`Running`} /> : null}
      </div>
      {peer.lastHandshake ? <span>{formatDateTime(timestampDate(peer.lastHandshake), i18n.locale)}</span> : null}
      {peer.observedEndpoint ? (
        <span>
          <Trans>Observed endpoint</Trans> <code>{peer.observedEndpoint}</code>
        </span>
      ) : null}
      {peer.lastHandshake || peer.receivedBytes || peer.sentBytes ? (
        <span>
          <Trans>
            {received} received · {sent} sent
          </Trans>
        </span>
      ) : null}
      {peer.problem ? <span>{peer.problem}</span> : null}
      {peer.tests.length ? (
        <ul className="mesh-tests">
          {peer.tests.map((test) => {
            const rtt = milliseconds.format(test.rttMicros / 1000);
            return (
              <li key={JSON.stringify([test.fromServer, test.toServer, test.kind, test.endpoint])}>
                <span>
                  {test.fromServer} → {test.toServer}
                </span>
                <span>{path(test.kind)}</span>
                {test.endpoint ? <code>{test.endpoint}</code> : null}
                <span>{outcome(test.outcome)}</span>
                {test.rttMicros ? (
                  <span>
                    <Trans>{rtt} ms</Trans>
                  </span>
                ) : null}
              </li>
            );
          })}
        </ul>
      ) : null}
    </li>
  );
}

function networkLabel(network: ServerMeshNetwork | undefined, subnet: string) {
  return network?.project && network.environment ? `${network.project} / ${network.environment} (${subnet})` : subnet;
}

function MeshSettings({
  mesh,
  onClose,
  onDone,
}: {
  mesh: GetServerMeshResponse;
  onClose: () => void;
  onDone: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const changes = useChangeSheet();
  const [overlay, setOverlay] = useState(mesh.overlay);
  const [pool, setPool] = useState(mesh.containerPool);
  const [server, setServer] = useState("");
  const [endpoint, setEndpoint] = useState("");
  const selectedRelay = mesh.relayAutomatic || !mesh.relayServerId ? "auto" : mesh.relayServerId;
  const [relay, setRelay] = useState(selectedRelay);
  const relays = mesh.servers.filter((s) => s.canRelay || s.serverId === mesh.relayServerId);
  const [linkMode, setLinkMode] = useState("");
  const [linkFrom, setLinkFrom] = useState("");
  const [linkTo, setLinkTo] = useState("");
  const subnets = mesh.servers.flatMap((s) =>
    s.networks.map((n) => ({ value: n.subnet, label: `${s.name} · ${networkLabel(n, n.subnet)}` })),
  );
  const assigned = mesh.servers.some((s) => s.address);
  const review = () => {
    const client = createClient(ChangeService, transport);
    onClose();
    changes.open({
      kind: "plan",
      make: () =>
        client.planServerMesh({
          overlay: overlay.trim(),
          containerPool: pool.trim(),
          serverId: server,
          endpointOverride: endpoint.trim(),
          relayServerId: relay === selectedRelay ? "" : relay,
          linkFrom: linkMode ? linkFrom : "",
          linkTo: linkMode ? linkTo : "",
          removeLink: linkMode === "remove",
        }),
      onDone,
    });
  };
  return (
    <Sheet
      open
      title={t`Configure mesh`}
      onClose={onClose}
      footer={
        <Button
          variant="primary"
          onClick={review}
          disabled={!!linkMode && (!linkFrom || !linkTo || linkFrom === linkTo)}
        >
          <Trans>Review plan</Trans>
        </Button>
      }
    >
      <div className="mesh-form">
        <Advanced>
          {!assigned ? (
            <>
              <TextField label={t`Server address range`} value={overlay} onChange={(e) => setOverlay(e.target.value)} />
              <TextField label={t`Container address range`} value={pool} onChange={(e) => setPool(e.target.value)} />
            </>
          ) : null}
          <SelectField
            label={t`Server to override`}
            value={server}
            options={[
              { value: "", label: t`Use detected endpoints` },
              ...mesh.servers.map((s) => ({ value: s.serverId, label: s.name })),
            ]}
            onChange={(e) => {
              const id = e.target.value;
              setServer(id);
              setEndpoint(mesh.servers.find((s) => s.serverId === id)?.endpointOverride ?? "");
            }}
          />
          {server ? (
            <TextField
              label={t`Endpoint override`}
              placeholder="192.0.2.10:51820"
              value={endpoint}
              onChange={(e) => setEndpoint(e.target.value)}
            />
          ) : null}
          {relays.length > 0 ? (
            <SelectField
              label={t`Relay server`}
              value={relay}
              options={[
                { value: "auto", label: t`Choose automatically` },
                ...relays.map((s) => ({ value: s.serverId, label: s.name })),
              ]}
              onChange={(e) => setRelay(e.target.value)}
            />
          ) : null}
          {subnets.length >= 2 || mesh.links.length > 0 ? (
            <SelectField
              label={t`Explicit links`}
              value={linkMode}
              options={[
                { value: "", label: t`Keep existing links` },
                ...(subnets.length >= 2 ? [{ value: "add", label: t`Link two subnets` }] : []),
                ...(mesh.links.length > 0 ? [{ value: "remove", label: t`Remove a link` }] : []),
              ]}
              onChange={(e) => {
                setLinkMode(e.target.value);
                setLinkFrom("");
                setLinkTo("");
              }}
            />
          ) : null}
          {linkMode === "add" ? (
            <>
              <SelectField
                label={t`First subnet`}
                value={linkFrom}
                options={[{ value: "", label: t`Choose a subnet` }, ...subnets]}
                onChange={(e) => setLinkFrom(e.target.value)}
              />
              <SelectField
                label={t`Second subnet`}
                value={linkTo}
                options={[{ value: "", label: t`Choose a subnet` }, ...subnets.filter((n) => n.value !== linkFrom)]}
                onChange={(e) => setLinkTo(e.target.value)}
              />
            </>
          ) : null}
          {linkMode === "remove" ? (
            <SelectField
              label={t`Link to remove`}
              value={linkFrom && linkTo ? `${linkFrom} ${linkTo}` : ""}
              options={[
                { value: "", label: t`Choose a link` },
                ...mesh.links.map((l) => ({
                  value: `${l.fromSubnet} ${l.toSubnet}`,
                  label: `${networkLabel(l.from, l.fromSubnet)} ↔ ${networkLabel(l.to, l.toSubnet)}`,
                })),
              ]}
              onChange={(e) => {
                const [a = "", b = ""] = e.target.value.split(" ");
                setLinkFrom(a);
                setLinkTo(b);
              }}
            />
          ) : null}
        </Advanced>
      </div>
    </Sheet>
  );
}
