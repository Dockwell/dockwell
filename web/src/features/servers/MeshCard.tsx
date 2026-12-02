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
import {
  Advanced,
  Button,
  cx,
  Icon,
  Loading,
  Panel,
  SelectField,
  Sheet,
  SkeletonRows,
  type Status,
  StatusBadge,
  TextField,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { type CSSProperties, useId, useState } from "react";

import { formatBytes, formatDateTime } from "../../lib/format";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";

import { useMeshWords } from "./meshWords";

import "./MeshCard.css";

/** From this many servers the card folds to a line that counts them by state, so the server list stays in view. */
export const FOLD_FROM = 3;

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
  const [unfolded, setUnfolded] = useState(false);
  const listId = useId();
  const mesh = read.data;
  if (!mayRead.allowed || (!showSetup && !mesh?.retirements.length)) return null;
  const again = () => void read.refetch();
  const planMesh = () =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({}),
      onDone: again,
    });
  const act = (action: ServerMeshAction) => {
    if (action.kind === "configure") {
      setEditing(true);
    } else if (action.changeId) {
      changes.open({ kind: "change", id: action.changeId, onDone: again });
    } else {
      planMesh();
    }
  };
  const rotate = (id: string) =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({ rotateServerId: id }),
      onDone: again,
    });
  const servers = mesh?.servers ?? [];
  const otherReview =
    mesh?.changeId && !servers.some((server) => server.action?.changeId === mesh.changeId) ? mesh.changeId : "";
  // A server that asks for the mesh plan asks for the one plan the whole fleet shares, so the card offers it once,
  // at its head, rather than once on each row.
  const fleetPlan = !otherReview && servers.some(isFleetPlan);
  const rowAction = (server: ServerMesh) => (server.action && !isFleetPlan(server) ? server.action : undefined);
  const folds = servers.length >= FOLD_FROM;
  const folded = folds && !unfolded;
  // Folded, the card still shows each server that has a fix of its own, with its fix.
  const longest = Math.max(4, ...servers.map((server) => server.name.length));
  const shown = folded ? servers.filter((server) => mayPlan.allowed && rowAction(server)) : servers;
  return (
    <Panel
      title={t`Private network`}
      className="mesh-card"
      actions={
        showSetup && mayPlan.allowed && mesh ? (
          <>
            {otherReview || fleetPlan ? (
              <Button
                variant="primary"
                size="sm"
                onClick={() =>
                  otherReview ? changes.open({ kind: "change", id: otherReview, onDone: again }) : planMesh()
                }
              >
                <Trans>Review mesh plan</Trans>
              </Button>
            ) : null}
            <Button variant="secondary" size="sm" onClick={() => setEditing(true)}>
              {servers.some((s) => s.address) ? <Trans>Configure mesh</Trans> : <Trans>Set up mesh</Trans>}
            </Button>
          </>
        ) : undefined
      }
    >
      {read.isError ? (
        // A line in the card, not a status of the page's: the fleet's own state stays the one the page says.
        <div className="mesh-error" aria-live="polite">
          <Icon name="alert" size={14} />
          <span>
            <Trans>Could not read the private network. Paths between your servers keep working.</Trans>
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
      {folds ? (
        <div className="mesh-fold">
          <MeshCounts servers={servers} />
          <Button
            variant="ghost"
            size="sm"
            iconAfter={unfolded ? "chevron-up" : "chevron-down"}
            aria-expanded={unfolded}
            aria-controls={listId}
            onClick={() => setUnfolded(!unfolded)}
          >
            {unfolded ? <Trans>Show fewer</Trans> : <Trans>Show each server</Trans>}
          </Button>
        </div>
      ) : null}
      {shown.length > 0 ? (
        <ul
          id={listId}
          className={cx("mesh-servers", folds && "is-under-fold")}
          // As wide as the longest name, which is mono, up to 32 characters, so every row's state starts in one line
          // just past the names.
          style={{ "--mesh-name": `minmax(0, ${Math.min(32, longest)}ch)` } as CSSProperties}
        >
          {shown.map((server) => {
            const action = rowAction(server);
            return (
              <MeshServerRow
                key={server.serverId}
                server={server}
                action={action}
                onAction={mayPlan.allowed ? act : undefined}
                onRotate={mayPlan.allowed && server.canRotateKey ? rotate : undefined}
              />
            );
          })}
        </ul>
      ) : null}
      {mesh && mesh.retirements.length > 0 ? (
        <details className="mesh-more" open>
          <summary>
            <Icon name="chevron-right" size={14} className="mesh-chevron" />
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
        <details className="mesh-more">
          <summary>
            <Icon name="chevron-right" size={14} className="mesh-chevron" />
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

/** Asks for the plan the whole fleet shares, rather than a change of its own or a fix only it needs. */
function isFleetPlan(server: ServerMesh): boolean {
  return server.action?.kind === "review_plan" && !server.action.changeId;
}

/** How a server's mesh state is drawn: running, a problem, or on its way. */
function meshStatus(server: ServerMesh): Status {
  return server.state === "running" ? "running" : server.problem ? "degraded" : "unknown";
}

/** Each state's words, for one server and for a count of them, so the row and the folded line say the same. */
function useMeshStates() {
  const { t } = useLingui();
  return {
    one: (server: ServerMesh) => {
      switch (server.state) {
        case "running":
          return t`Running`;
        case "waiting_agent":
          return t`Waiting for its agent`;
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
    },
    count: (state: string, n: number) => {
      switch (state) {
        case "running":
          return plural(n, { one: "# running", other: "# running" });
        case "waiting_agent":
          return plural(n, { one: "# waiting for an agent", other: "# waiting for an agent" });
        case "no_path":
          return plural(n, { one: "# with no path", other: "# with no path" });
        case "checking_paths":
          return plural(n, { one: "# checking paths", other: "# checking paths" });
        case "starting":
          return plural(n, { one: "# starting WireGuard", other: "# starting WireGuard" });
        case "needs_attention":
          return plural(n, { one: "# needs attention", other: "# need attention" });
        default:
          return plural(n, { one: "# not in the network yet", other: "# not in the network yet" });
      }
    },
  };
}

/** The order the folded line counts states in: what needs a look first. */
const STATE_ORDER = ["no_path", "needs_attention", "waiting_agent", "checking_paths", "starting", "running"];

/** The servers counted by their mesh state, on one line, each with its state's glyph. */
function MeshCounts({ servers }: { servers: readonly ServerMesh[] }) {
  const { t } = useLingui();
  const states = useMeshStates();
  const groups = new Map<string, ServerMesh[]>();
  for (const server of servers) {
    const key = STATE_ORDER.includes(server.state) ? server.state : "not_joined";
    groups.set(key, [...(groups.get(key) ?? []), server]);
  }
  const rank = (key: string) => {
    const i = STATE_ORDER.indexOf(key);
    return i < 0 ? STATE_ORDER.length - 1 : i;
  };
  return (
    <ul className="mesh-counts" aria-label={t`Servers by private network state`}>
      {[...groups.entries()]
        .sort(([a], [b]) => rank(a) - rank(b))
        .map(([key, members]) => (
          <li key={key}>
            <StatusBadge
              status={members[0] ? meshStatus(members[0]) : "unknown"}
              label={states.count(key, members.length)}
              labelIsState
            />
          </li>
        ))}
    </ul>
  );
}

function MeshServerRow({
  server,
  action,
  onAction,
  onRotate,
}: {
  server: ServerMesh;
  /** Its own fix, where it has one; the plan the fleet shares is at the card's head. */
  action: ServerMeshAction | undefined;
  onAction?: (action: ServerMeshAction) => void;
  onRotate?: (id: string) => void;
}) {
  const [expanded, setExpanded] = useState(false);
  const { problem } = useMeshWords();
  const states = useMeshStates();
  return (
    <li className="mesh-server-row">
      <details className="mesh-server" onToggle={(event) => setExpanded(event.currentTarget.open)}>
        <summary>
          <Icon name="chevron-right" size={14} className="mesh-chevron" />
          <code className="mesh-server-name" title={server.name}>
            {server.name}
          </code>
          <StatusBadge status={meshStatus(server)} label={states.one(server)} labelIsState />
          {server.address ? <code className="mesh-server-address">{server.address}</code> : null}
        </summary>
        {expanded ? (
          <div className="mesh-details">
            {server.problem ? <div>{problem(server.reason, server.problem)}</div> : null}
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
    </li>
  );
}

function MeshPeer({ peer }: { peer: ServerMeshPeer }) {
  const { t, i18n } = useLingui();
  const { path, outcome, problem } = useMeshWords();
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
      {peer.problem ? <span>{problem(peer.reason, peer.problem)}</span> : null}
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
                {test.observedSource ? (
                  <span>
                    <Trans>Source</Trans> <code>{test.observedSource}</code>
                  </span>
                ) : null}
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
