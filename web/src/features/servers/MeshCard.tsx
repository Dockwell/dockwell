// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeService, type GetServerMeshResponse, type ServerMeshNetwork, ServerService } from "@dockwell/api";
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
  const applyReview = () => {
    if (mesh?.changeId) changes.open({ kind: "change", id: mesh.changeId, onDone: again });
  };
  return (
    <Panel
      title={t`Private network`}
      actions={
        showSetup && mayPlan.allowed && mesh ? (
          <>
            {mesh.changeId ? (
              <Button variant="primary" size="sm" onClick={applyReview}>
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
        <details key={server.serverId} className="mesh-server">
          <summary>
            <strong>{server.name}</strong>
            <StatusBadge
              status={server.problem ? "degraded" : server.state === "running" ? "running" : "unknown"}
              label={server.problem ? t`Needs attention` : server.state === "running" ? t`Running` : t`Waiting`}
            />
            {server.address ? <code>{server.address}</code> : null}
          </summary>
          {server.problem ? <p>{server.problem}</p> : null}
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
          {mayPlan.allowed && server.canRotateKey ? (
            <Button
              variant="secondary"
              size="sm"
              onClick={() =>
                changes.open({
                  kind: "plan",
                  make: () =>
                    createClient(ChangeService, transport).planServerMesh({ rotateServerId: server.serverId }),
                  onDone: again,
                })
              }
            >
              <Trans>Rotate WireGuard key</Trans>
            </Button>
          ) : null}
          <ul className="mesh-peers">
            {server.peers.map((peer) => {
              const received = formatBytes(peer.receivedBytes, i18n.locale);
              const sent = formatBytes(peer.sentBytes, i18n.locale);
              const handshake = peer.lastHandshake
                ? formatDateTime(timestampDate(peer.lastHandshake), i18n.locale)
                : t`Awaiting handshake`;
              return (
                <li key={peer.serverId}>
                  <strong>{peer.name}</strong>
                  {peer.running ? <StatusBadge status="running" label={t`Running`} /> : null}
                  <span>{handshake}</span>
                  {peer.relayServer ? (
                    <span>
                      <Trans>via {peer.relayServer}</Trans>
                    </span>
                  ) : null}
                  {peer.observedEndpoint ? (
                    <span>
                      <Trans>Observed endpoint</Trans> <code>{peer.observedEndpoint}</code>
                    </span>
                  ) : null}
                  <span>
                    <Trans>
                      {received} received · {sent} sent
                    </Trans>
                  </span>
                  {peer.problem ? <span>{peer.problem}</span> : null}
                </li>
              );
            })}
          </ul>
        </details>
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
