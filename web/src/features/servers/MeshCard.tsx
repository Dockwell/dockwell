// SPDX-License-Identifier: AGPL-3.0-only

import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  DatabaseEngine,
  type GetServerMeshResponse,
  LinkReachProblem,
  type ServerMesh,
  type ServerMeshAction,
  type ServerMeshNetwork,
  type ServerMeshPeer,
  type ServerMeshPortPath,
  ServerService,
} from "@dockwell/api";
import {
  Advanced,
  Button,
  cx,
  Icon,
  Loading,
  Panel,
  PHONE_QUERY,
  SelectField,
  Sheet,
  SkeletonRows,
  type Status,
  StatusBadge,
  TextField,
  useMediaQuery,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type CSSProperties, type ReactNode, useId, useState } from "react";

import { environmentOf } from "../apps/app";
import { useServices } from "../apps/useServices";
import { useWorkloadControls } from "../apps/workload";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { engineName, isReplicaCache } from "../databases/useDatabases";
import { RefLink } from "../shell/RefLink";

import { UpgradeAgentTextLink } from "./AgentUpdate";

import { MeshPairs, switchToReview, usePairStates } from "./MeshPairs";
import { type MeshPair, meshPairs, needsAttention, onFallback } from "./meshPairs";
import { useMeshWords } from "./meshWords";
import { serverStateKind, useServerState, useServerStateCounts } from "./serverState";
import { useSharedFleetView } from "./useFleet";

import "./MeshCard.css";

/**
 * From this many servers the card folds to a line that counts them by state, so the server list stays in view: three
 * on a phone, where each server takes two lines, and seven where a row is one line and three rows say more than a count.
 */
export const FOLD_FROM = { phone: 3, wide: 7 } as const;

/** Where the card remembers it was unfolded: a convenience of this browser alone. */
const UNFOLDED_KEY = "dockwell.servers.meshUnfolded";

function rememberedUnfolded(): boolean {
  try {
    return localStorage.getItem(UNFOLDED_KEY) === "1";
  } catch {
    return false;
  }
}

function rememberUnfolded(unfolded: boolean): void {
  try {
    if (unfolded) localStorage.setItem(UNFOLDED_KEY, "1");
    else localStorage.removeItem(UNFOLDED_KEY);
  } catch {
    // Private windows and full disks forget, and the card works without it.
  }
}

/** What the card's head offers first, as the network's state asks for it. */
type Lead = { kind: "setup" } | { kind: "plan" } | { kind: "change"; id: string } | undefined;

export function MeshCard({ showSetup, fleetSize = 0 }: { showSetup: boolean; fleetSize?: number }) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const mayRead = may(ServerService.method.getServerMesh, { install: true });
  const mayPlan = may(ChangeService.method.planServerMesh, { install: true });
  const phone = useMediaQuery(PHONE_QUERY);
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
  const [unfolded, setUnfoldedHere] = useState(rememberedUnfolded);
  const listId = useId();
  const states = useMeshStates();
  const fleetServers = useSharedFleetView()?.servers;
  const mesh = read.data;
  if (!mayRead.allowed || (!showSetup && !mesh?.retirements.length)) return null;
  const setUnfolded = (next: boolean) => {
    setUnfoldedHere(next);
    rememberUnfolded(next);
  };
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
  const rotate = (id: string) =>
    changes.open({
      kind: "plan",
      make: () => createClient(ChangeService, transport).planServerMesh({ rotateServerId: id }),
      onDone: again,
    });
  const servers = mesh?.servers ?? [];
  // A pair is seen from the end whose agent reports, as a server that's down last said what it no longer knows.
  const live = (id: string) => {
    const known = fleetServers?.find((s) => s.id === id);
    return !known || serverStateKind(known.connection) === "live";
  };
  const pairs = meshPairs(servers, live);
  const pending = mesh?.changeId ?? "";
  // A row that asks for the plan the whole fleet shares asks for the one the card's head offers, so it has no button.
  const fleetPlan = (server: ServerMesh) =>
    server.action?.kind === "review_plan" && (!server.action.changeId || server.action.changeId === pending);
  const rowAction = (server: ServerMesh) => (server.action && !fleetPlan(server) ? server.action : undefined);
  // A row whose own fix is that same plan, as Tailscale for a pair with no path, names it; the head then offers none.
  const rowOwnsPlan = servers.some(
    (s) => s.action?.kind === "use_tailscale" && (!s.action.changeId || s.action.changeId === pending),
  );
  const carried = pending !== "" && servers.some((s) => s.action?.changeId === pending && !fleetPlan(s));
  const assigned = servers.some((s) => s.address);
  const lead: Lead = rowOwnsPlan
    ? undefined
    : pending && !carried
      ? { kind: "change", id: pending }
      : !assigned
        ? { kind: "setup" }
        : servers.some(fleetPlan)
          ? { kind: "plan" }
          : undefined;
  const runLead = () => {
    if (lead?.kind === "change") openChange(lead.id);
    else planMesh();
  };
  const fold = phone ? FOLD_FROM.phone : FOLD_FROM.wide;
  const folds = servers.length >= fold;
  const folded = folds && !unfolded;
  // Folded, the card still shows each server that needs a look, whatever anyone may do about it, and each that has
  // a fix of its own, for whoever may apply it.
  const shown = folded
    ? servers.filter((s) => NEEDS_LOOK.has(states.key(s)) || (mayPlan.allowed && rowAction(s) !== undefined))
    : servers;
  const longest = Math.max(4, ...servers.map((server) => server.name.length));
  // While it reads, the shape it will take: one line where it will fold, a row for each server, up to two, where not.
  const expected = Math.max(1, fleetSize);
  const skeletonRows = expected >= fold ? 1 : Math.min(2, expected);
  return (
    <Panel
      title={t`Private network`}
      className="mesh-card"
      actions={
        showSetup && mayPlan.allowed && mesh ? (
          <>
            {lead ? (
              <Button variant="primary" size="sm" onClick={runLead}>
                {lead.kind === "setup" ? <Trans>Set up private network</Trans> : <Trans>Review network plan</Trans>}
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
        // A line in the card, not a status of the page's: the fleet's own state stays the one the page says.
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
          <SkeletonRows rows={skeletonRows} lead="icon" end="value" dense />
        </Loading>
      ) : null}
      {mesh && servers.length > 0 ? (
        <div className="mesh-fold">
          <MeshCounts servers={servers} pairs={pairs} />
          {folds ? (
            <button
              type="button"
              className="mesh-fold-toggle"
              aria-expanded={unfolded}
              aria-controls={listId}
              onClick={() => setUnfolded(!unfolded)}
            >
              <Icon name="chevron-right" size={14} className="mesh-chevron" />
              {unfolded ? <Trans>Show fewer</Trans> : <Trans>Show each server</Trans>}
            </button>
          ) : null}
        </div>
      ) : null}
      {mesh ? (
        <ul
          id={listId}
          className={cx("mesh-servers", folds && "is-under-fold")}
          aria-label={folded ? t`Servers that need attention` : t`Each server`}
          // As wide as the longest name, which is mono, up to 20 characters, so every row's state starts in one line
          // just past the names. A longer name keeps its start, with the whole on hover.
          style={{ "--mesh-name": `minmax(0, ${Math.min(20, longest)}ch)` } as CSSProperties}
        >
          {shown.map((server) => (
            <MeshServerRow
              key={server.serverId}
              server={server}
              action={rowAction(server)}
              onAction={mayPlan.allowed ? act : undefined}
              onRotate={mayPlan.allowed && server.canRotateKey ? rotate : undefined}
            />
          ))}
        </ul>
      ) : null}
      {mesh ? <MeshPairs pairs={pairs} onSwitchPath={mayPlan.allowed ? switchPath : undefined} /> : null}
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
                      <Trans>Down: {away}.</Trans>
                    </>
                  ) : null}
                </li>
              );
            })}
          </ul>
        </details>
      ) : null}
      {mesh ? <PortPaths servers={servers} /> : null}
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

/**
 * A server's private network state, as the card words and counts it. The control plane's waiting_agent says one of
 * two things: this server's agent hasn't reported its network yet, or it waits for another server's agent to. A
 * state from a newer control plane is "other".
 */
export type MeshKey =
  | "down"
  | "waiting"
  | "no_path"
  | "needs_attention"
  | "on_fallback"
  | "other"
  | "no_report"
  | "waiting_peer"
  | "checking_paths"
  | "starting"
  | "not_joined"
  | "running";

/** The order the folded line counts states in: what needs a look first, running last. */
const KEY_ORDER: readonly MeshKey[] = [
  "down",
  "no_path",
  "needs_attention",
  "on_fallback",
  "other",
  "no_report",
  "waiting_peer",
  "checking_paths",
  "starting",
  "waiting",
  "not_joined",
  "running",
];

/** The states folding never hides. */
// A server that's down or waiting is the server list's to show: folded, the counts line says it, so the fold stays a line.
const NEEDS_LOOK: ReadonlySet<MeshKey> = new Set(["no_path", "needs_attention", "on_fallback", "other"]);

/** How many of a server's pairs run on a fallback, as its own report says. */
function fallbackPairs(server: ServerMesh): number {
  return server.peers.filter(onFallback).length;
}

function meshKey(server: ServerMesh): MeshKey {
  switch (server.state) {
    case "waiting_agent":
      return server.reason?.code === "waiting_peer" ? "waiting_peer" : "no_report";
    case "running":
      // Running, with a pair whose problem needs a person (#1049's re-check, N4) or a pair on a slower path than it had
      // (#1049, C1): degraded, so it never reads as all well.
      if (server.peers.some(needsAttention)) return "needs_attention";
      return fallbackPairs(server) > 0 ? "on_fallback" : "running";
    case "no_path":
    case "needs_attention":
    case "checking_paths":
    case "starting":
      return server.state;
    case "":
    case "not_joined":
      return "not_joined";
    default:
      return "other";
  }
}

/**
 * How a state is drawn, by the state alone, so a row and its count agree: running; a problem that needs a person;
 * or on its way, which nothing has failed yet.
 */
export function keyStatus(key: MeshKey): Status {
  if (key === "running") return "running";
  // A server that's down, or waiting for its agent, has the glyph the server list draws it with (#1049).
  if (key === "down") return "down";
  if (key === "waiting") return "stopped";
  return NEEDS_LOOK.has(key) ? "degraded" : "unknown";
}

/**
 * Each state's words, for one server and for a count of them, so the row and the folded line say the same. They name
 * the network's facts, apart from the server's connection, which its row in the list says; their own context lets a
 * translation differ from the fleet's words.
 */
export function useMeshStates() {
  const { t } = useLingui();
  const servers = useSharedFleetView()?.servers;
  const stateOf = useServerState();
  const fleetCounts = useServerStateCounts();
  // A server that's down, or waiting for its agent, is that first, whatever the network last said of it: the server's
  // word, as no network report comes from a server that isn't connected (#1049, A1 and A3).
  const fleetOf = (server: ServerMesh) => {
    const known = servers?.find((s) => s.id === server.serverId);
    return known && serverStateKind(known.connection) !== "live" ? known : undefined;
  };
  const key = (server: ServerMesh): MeshKey => {
    const known = fleetOf(server);
    return known ? (serverStateKind(known.connection) === "down" ? "down" : "waiting") : meshKey(server);
  };
  return {
    key,
    one: (server: ServerMesh) => {
      const peer = server.reason?.server || server.blockedPeer;
      const known = fleetOf(server);
      if (known) return stateOf(known).word;
      switch (meshKey(server)) {
        case "running":
          return t({ context: "private network state", message: "Running" });
        case "no_report":
          return t({ context: "private network state", message: "No network report yet" });
        case "waiting_peer":
          return t({ context: "private network state", message: `Waiting for ${peer}` });
        case "no_path":
          return t({ context: "private network state", message: `No path to ${server.blockedPeer}` });
        case "checking_paths":
          return t({ context: "private network state", message: "Checking paths" });
        case "starting":
          return t({ context: "private network state", message: "Starting WireGuard" });
        case "needs_attention":
          return t({ context: "private network state", message: "Needs attention" });
        case "on_fallback": {
          const n = fallbackPairs(server);
          return t({
            context: "private network state",
            message: plural(n, { one: "# pair on a fallback", other: "# pairs on a fallback" }),
          });
        }
        case "other":
          return t({ context: "private network state", message: "In an unknown state" });
        default:
          return t({ context: "private network state", message: "Not in the network yet" });
      }
    },
    count: (key: MeshKey, n: number) => {
      switch (key) {
        case "down":
          return fleetCounts.down(n);
        case "waiting":
          return fleetCounts.waiting(n);
        case "running":
          return t({ context: "private network state", message: plural(n, { one: "# running", other: "# running" }) });
        case "no_report":
          return t({
            context: "private network state",
            message: plural(n, { one: "# with no network report yet", other: "# with no network report yet" }),
          });
        case "waiting_peer":
          return t({
            context: "private network state",
            message: plural(n, { one: "# waiting for another server", other: "# waiting for another server" }),
          });
        case "no_path":
          return t({
            context: "private network state",
            message: plural(n, { one: "# with no path", other: "# with no path" }),
          });
        case "checking_paths":
          return t({
            context: "private network state",
            message: plural(n, { one: "# checking paths", other: "# checking paths" }),
          });
        case "starting":
          return t({
            context: "private network state",
            message: plural(n, { one: "# starting WireGuard", other: "# starting WireGuard" }),
          });
        case "needs_attention":
          return t({
            context: "private network state",
            message: plural(n, { one: "# needs attention", other: "# need attention" }),
          });
        case "on_fallback":
          return t({
            context: "private network state",
            message: plural(n, { one: "# with a pair on a fallback", other: "# with pairs on a fallback" }),
          });
        case "other":
          return t({
            context: "private network state",
            message: plural(n, { one: "# in an unknown state", other: "# in an unknown state" }),
          });
        default:
          return t({
            context: "private network state",
            message: plural(n, { one: "# not in the network yet", other: "# not in the network yet" }),
          });
      }
    },
  };
}

/**
 * The servers counted by their private network state, then what the pairs are doing that a person may want to know
 * of, on one line, each with its state's glyph. It shows at every width, so a fallback never hides (#1049, C1).
 */
function MeshCounts({ servers, pairs }: { servers: readonly ServerMesh[]; pairs: readonly MeshPair[] }) {
  const { t } = useLingui();
  const states = useMeshStates();
  const pairStates = usePairStates();
  const counts = new Map<MeshKey, number>();
  for (const server of servers) counts.set(states.key(server), (counts.get(states.key(server)) ?? 0) + 1);
  let proving = 0;
  let confirming = 0;
  let review = 0;
  for (const pair of pairs) {
    const state = pairStates(pair);
    if (state.key === "proving") proving++;
    else if (state.key === "confirming") confirming++;
    if (switchToReview(pair, state)) review++;
  }
  return (
    <ul className="mesh-counts" aria-label={t`Servers by private network state`}>
      {KEY_ORDER.filter((key) => counts.has(key)).map((key) => (
        <li key={key}>
          <StatusBadge status={keyStatus(key)} label={states.count(key, counts.get(key) ?? 0)} labelIsState />
        </li>
      ))}
      {proving > 0 ? (
        <li>
          <StatusBadge
            status="deploying"
            label={t({
              context: "private network pair state",
              message: plural(proving, { one: "# pair proving a faster path", other: "# pairs proving a faster path" }),
            })}
            labelIsState
          />
        </li>
      ) : null}
      {confirming > 0 ? (
        <li>
          <StatusBadge
            status="deploying"
            label={t({
              context: "private network pair state",
              message: plural(confirming, {
                one: "# pair confirming its return",
                other: "# pairs confirming their return",
              }),
            })}
            labelIsState
          />
        </li>
      ) : null}
      {review > 0 ? (
        <li className="mesh-count-review">
          <Icon name="arrow-right" size={12} />
          {t({
            context: "private network pair state",
            message: plural(review, { one: "# switch to review", other: "# switches to review" }),
          })}
        </li>
      ) : null}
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
  onAction?: ((action: ServerMeshAction) => void) | undefined;
  onRotate?: ((id: string) => void) | undefined;
}) {
  const { t } = useLingui();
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
          <StatusBadge status={keyStatus(states.key(server))} label={states.one(server)} labelIsState />
          {server.address ? <code className="mesh-server-address">{server.address}</code> : null}
        </summary>
        {expanded ? (
          <div className="mesh-details">
            {server.problem ? <p className="mesh-server-problem">{problem(server.reason, server.problem)}</p> : null}
            {server.endpoint || server.containerBlock ? (
              <dl className="facts">
                {server.endpoint ? (
                  <>
                    <dt>{t`Endpoint`}</dt>
                    <dd>
                      <code>{server.endpoint}</code>
                    </dd>
                  </>
                ) : null}
                {server.containerBlock ? (
                  <>
                    <dt>{t`Container subnet`}</dt>
                    <dd>
                      <code>{server.containerBlock}</code>
                    </dd>
                  </>
                ) : null}
              </dl>
            ) : null}
            {onRotate ? (
              <div>
                <Button variant="secondary" size="sm" onClick={() => onRotate(server.serverId)}>
                  <Trans>Rotate WireGuard key</Trans>
                </Button>
              </div>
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
            <Trans>Review network plan</Trans>
          )}
        </Button>
      ) : null}
    </li>
  );
}

function networkLabel(network: ServerMeshNetwork | undefined, subnet: string) {
  return network?.project && network.environment ? `${network.project} / ${network.environment} (${subnet})` : subnet;
}

export function MeshSettings({
  mesh,
  defaultServerId = "",
  onClose,
  onDone,
}: {
  mesh: GetServerMeshResponse;
  defaultServerId?: string;
  onClose: () => void;
  onDone: () => void;
}) {
  const { t } = useLingui();
  const transport = useTransport();
  const changes = useChangeSheet();
  const [overlay, setOverlay] = useState(mesh.overlay);
  const [pool, setPool] = useState(mesh.containerPool);
  const [server, setServer] = useState(defaultServerId);
  const [endpoint, setEndpoint] = useState(
    defaultServerId ? (mesh.servers.find((s) => s.serverId === defaultServerId)?.endpointOverride ?? "") : "",
  );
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
      title={t`Private network options`}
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

/**
 * The port paths the private network opens for links whose database runs on another server (ADR 0134): which app,
 * in which project and environment, on which server, reaches which database on which port, with its readers' state,
 * and a problem's action from the ADR's table beside it (the review's L6). Each path shows once, from its app's server.
 */
function PortPaths({ servers }: { servers: readonly ServerMesh[] }) {
  const { t, i18n } = useLingui();
  const may = useMay();
  const services = useServices().data;
  const { changeRun, restart } = useWorkloadControls();
  const paths = new Map<string, ServerMeshPortPath>();
  for (const server of servers) {
    for (const p of server.portPaths) {
      paths.set(`${p.appProject}/${p.appEnvironment}/${p.app}/${p.link}/${p.appServerId}/${p.port}`, p);
    }
  }
  if (paths.size === 0) return null;
  const ms = new Intl.NumberFormat(i18n.locale, { maximumFractionDigits: 1 });
  const problem = (p: ServerMeshPortPath) => {
    switch (p.problem) {
      case LinkReachProblem.NOT_ANSWERED:
        return t`${p.database} isn't running`;
      case LinkReachProblem.NO_PATH:
        return t`No working path`;
      case LinkReachProblem.REFUSED:
        return t`Refused on port ${p.port}`;
      case LinkReachProblem.TIMED_OUT:
        return t`No answer within 5 s`;
      case LinkReachProblem.ADDRESS_TAKEN:
        return t`${p.database} came back at another address`;
      case LinkReachProblem.AGENT_OUTDATED:
        return t`An agent can't keep it`;
      case LinkReachProblem.UNREADABLE:
        return t`Dockwell can't read its link`;
      default:
        return p.rttMicros
          ? t`${ms.format(p.rttMicros / 1000)} ms`
          : p.readers === 0
            ? t`No reader runs yet`
            : t`Not checked yet`;
    }
  };
  // What fixes a path's problem, one step away. A path with no working way between its servers is this card's own
  // pairs above, so it has none of its own.
  const action = (p: ServerMeshPortPath): ReactNode => {
    const { app, database } = p;
    const db = services?.find((s) => s.id === p.databaseId);
    const where = db ? { environment: environmentOf(db) } : undefined;
    switch (p.problem) {
      case LinkReachProblem.NOT_ANSWERED: {
        const resource = db?.resource;
        if (!db || !resource) return null;
        return (
          <Button
            variant="ghost"
            size="sm"
            onClick={() => changeRun(resource, db.revision, true)}
            {...may(ChangeService.method.proposeChange, where).off}
          >
            <Trans>Start {database}</Trans>
          </Button>
        );
      }
      case LinkReachProblem.REFUSED:
        return p.databaseId ? (
          <Link to="/apps/$serviceId/logs" params={{ serviceId: p.databaseId }}>
            <Trans>Open {database}'s logs</Trans>
          </Link>
        ) : null;
      case LinkReachProblem.ADDRESS_TAKEN:
        return p.databaseId ? (
          <Button
            variant="ghost"
            size="sm"
            onClick={() => restart(p.databaseId, undefined, t`Redeploy ${database}`)}
            {...may(ChangeService.method.restartService, where).off}
          >
            <Trans>Redeploy {database}</Trans>
          </Button>
        ) : null;
      case LinkReachProblem.AGENT_OUTDATED:
        return <UpgradeAgentTextLink serverId={`${p.appServerId},${p.databaseServerId}`} />;
      case LinkReachProblem.UNREADABLE:
        return p.appId ? (
          <Link to="/apps/$serviceId" params={{ serviceId: p.appId }}>
            <Trans>Open {app}</Trans>
          </Link>
        ) : null;
      default:
        return null;
    }
  };
  return (
    <details className="mesh-more" open>
      <summary>
        <Icon name="chevron-right" size={14} className="mesh-chevron" />
        <Trans>Database paths</Trans>
      </summary>
      <ul>
        {[...paths].map(([key, p]) => {
          const { app, appProject, appEnvironment, database, databaseProject, databaseEnvironment, port } = p;
          const fix = action(p);
          const cacheRoundTrip = isReplicaCache(p.engine) && !p.problem && p.rttMicros > 0;
          const delay = cacheRoundTrip ? t`${ms.format(p.rttMicros / 1000)} ms` : "";
          const appServer = (
            <RefLink kind="server" id={p.appServerId} look="plain">
              {p.appServer}
            </RefLink>
          );
          const databaseServer = (
            <RefLink kind="server" id={p.databaseServerId} look="plain">
              {p.databaseServer}
            </RefLink>
          );
          return (
            <li key={key}>
              {/* A sentence, so its server links stay in its line on a phone. */}
              <p className="mesh-port-path">
                {cacheRoundTrip ? (
                  <>
                    <strong className="mesh-port-latency">
                      <Trans>
                        Round trip <code>{delay}</code>
                      </Trans>
                    </strong>{" "}
                  </>
                ) : null}
                <Trans>
                  {app} in {appProject} / {appEnvironment} on {appServer} reaches {database} in {databaseProject} /{" "}
                  {databaseEnvironment} on {databaseServer}, port {port}
                </Trans>{" "}
                {p.engine !== DatabaseEngine.UNSPECIFIED ? <>· {engineName(p.engine)} </> : null}
                {!cacheRoundTrip ? (
                  <>
                    · <span className={cx(p.problem ? "fact-warning" : "fact-muted")}>{problem(p)}</span>
                  </>
                ) : null}
                {/* On a line of its own on a phone, so a long name can't push it past the card. */}
                {fix ? <span className="mesh-port-action">{fix}</span> : null}
              </p>
            </li>
          );
        })}
      </ul>
    </details>
  );
}
