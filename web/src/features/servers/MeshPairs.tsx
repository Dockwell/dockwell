// SPDX-License-Identifier: AGPL-3.0-only

import { type Timestamp, timestampDate } from "@bufbuild/protobuf/wkt";
import type { ServerMeshPeer } from "@dockwell/api";
import { Button, Icon, type Status, StatusBadge } from "@dockwell/ui";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import { type CSSProperties, type ReactNode, useId, useState } from "react";

import { formatBytes, formatDateTime } from "../../lib/format";
import { useTimeWords } from "../../lib/time";

import { UpgradeAgentLink, useAgentBehind } from "./AgentUpdate";
import { type MeshPair, needsAttention, onFallback } from "./meshPairs";
import { useMeshWords } from "./meshWords";
import { type ServerState, ServerStateFixButton, serverStateKind, useServerState } from "./serverState";
import { useControlPlaneNow, useSharedFleetView } from "./useFleet";

import "./ServerPanels.css";

/** A pair's state on the private network, one word each. */
export type PairKey =
  | "needs_attention"
  | "down"
  | "fallback"
  | "proving"
  | "confirming"
  | "waiting"
  | "checking"
  | "starting"
  | "not_connected"
  | "running";

/** The order pairs are listed in: what needs a look first, running last. */
const PAIR_ORDER: readonly PairKey[] = [
  "needs_attention",
  "down",
  "fallback",
  "proving",
  "confirming",
  "waiting",
  "checking",
  "starting",
  "not_connected",
  "running",
];

/** Up to this many pairs the list shows them all; past it, those that need a look, and the way to the rest. */
export const PAIRS_SHOWN = 4;

export interface PairState {
  key: PairKey;
  status: Status;
  word: string;
  /** The end whose server is down or waiting for its agent, in the server list's words. */
  end?: { id: string; name: string; state: ServerState } | undefined;
  /** Set on a server's own page when this server itself is down or waiting while the peer is live. */
  selfAway?: "down" | "waiting" | undefined;
  /** The relay whose agent a person has to update or reconnect, for a pair the relay keeps (relay_exit_blocked). */
  relay?: { id: string; state: ServerState | undefined } | undefined;
}

/** Codes for a switch Dockwell makes on its own, now or later, so none is a switch for a person to review. */
const AUTOMATIC: ReadonlySet<string> = new Set([
  "recovery_scheduled",
  "recovery_holding",
  "recovery_rejected",
  "recovery_overlap",
]);

/** Codes a held-back path waits on for a person, once its rejection lifts: it is offered for review then. */
const REVIEW_AFTER_HOLD: ReadonlySet<string> = new Set([
  "recovery_endpoints",
  "recovery_exclusive",
  "recovery_agent_update",
]);

/** What a measured switch would move a pair to. */
function useMeasured() {
  const { t } = useLingui();
  const { path } = useMeshWords();
  return (peer: ServerMeshPeer) =>
    peer.pathSwitch?.kind === "relay" && peer.path === "relay"
      ? t`New relay address`
      : path(peer.pathSwitch?.kind ?? "");
}

/**
 * Each pair's state. A pair with a server that's down, or waiting for its agent, is that first, in the server list's
 * word and glyph (#1049, C3); then what the network says of it.
 */
export function usePairStates(forServerId?: string): (pair: MeshPair) => PairState {
  const { t } = useLingui();
  const fleet = useSharedFleetView()?.servers;
  const stateOf = useServerState();
  const away = (id: string) => {
    const known = fleet?.find((s) => s.id === id);
    if (!known || serverStateKind(known.connection) === "live") return undefined;
    return stateOf(known);
  };
  const relayOf = (name: string) => {
    const known = fleet?.find((s) => s.name === name);
    return known ? { id: known.id, state: away(known.id) } : undefined;
  };
  return (pair) => {
    const peer = pair.peer;
    // On one server's own page, only a peer that is itself away carries a Down/Waiting state on its row;
    // when this server itself is down or waiting (already shown in the panel header), live peers render
    // muted with their last reported path instead of borrowing this server's Down state (#1049).
    if (forServerId !== undefined) {
      const other = pair.from.id === forServerId ? pair.to : pair.from;
      const peerAway = away(other.id);
      if (peerAway) {
        return {
          key: peerAway.kind === "down" ? "down" : "waiting",
          status: peerAway.status,
          word: peerAway.word,
          end: { id: other.id, name: other.name, state: peerAway },
        };
      }
      const selfState = away(forServerId);
      if (selfState) {
        return {
          key: "not_connected",
          status: "unknown",
          word: "",
          selfAway: selfState.kind === "down" ? "down" : "waiting",
        };
      }
    } else {
      for (const end of [pair.to, pair.from]) {
        const state = away(end.id);
        if (state) {
          return {
            key: state.kind === "down" ? "down" : "waiting",
            status: state.status,
            word: state.word,
            end: { id: end.id, name: end.name, state },
          };
        }
      }
    }
    const code = peer.reason?.code ?? "";
    if (needsAttention(peer)) {
      return {
        key: "needs_attention",
        status: "degraded",
        word: t({ context: "private network state", message: "Needs attention" }),
        relay: code === "relay_exit_blocked" && peer.reason?.server ? relayOf(peer.reason.server) : undefined,
      };
    }
    if (pair.proving) {
      return {
        key: "proving",
        status: "deploying",
        word: t({ context: "private network pair state", message: "Proving a faster path" }),
      };
    }
    if (peer.running && peer.switchState === "returned") {
      // Already on the faster path, which is checked at full packet size before it counts as confirmed.
      return {
        key: "confirming",
        status: "deploying",
        word: t({ context: "private network pair state", message: "Confirming the return" }),
      };
    }
    if (onFallback(peer)) {
      return {
        key: "fallback",
        status: "degraded",
        word: t({ context: "private network pair state", message: "On a fallback" }),
      };
    }
    if (peer.running) {
      return { key: "running", status: "running", word: t({ context: "private network state", message: "Running" }) };
    }
    if (peer.problem) {
      return {
        key: "needs_attention",
        status: "degraded",
        word: t({ context: "private network state", message: "Needs attention" }),
      };
    }
    if (peer.path) {
      return {
        key: "starting",
        status: "unknown",
        word: t({ context: "private network state", message: "Starting WireGuard" }),
      };
    }
    if (peer.tests.some((test) => test.outcome === "not_checked")) {
      return {
        key: "checking",
        status: "unknown",
        word: t({ context: "private network state", message: "Checking paths" }),
      };
    }
    return {
      key: "not_connected",
      status: "unknown",
      word: t({ context: "private network pair state", message: "Not connected yet" }),
    };
  };
}

/** Whether a pair says nothing a person needs to see: it runs, with no problem and no switch to offer. */
export function calmPair(pair: MeshPair, state: PairState): boolean {
  return state.key === "running" && !pair.peer.pathSwitch && !pair.peer.problem && !pair.peer.switchReviewReason;
}

/** Whether a pair has a measured switch that waits for a person: one Dockwell never makes on its own. */
export function switchToReview(pair: MeshPair, state: PairState): boolean {
  return (
    pair.peer.pathSwitch !== undefined &&
    !state.selfAway &&
    state.key !== "proving" &&
    state.key !== "down" &&
    state.key !== "waiting" &&
    !AUTOMATIC.has(pair.peer.switchReviewReason?.code ?? "")
  );
}

/** A time that was, as "14 min ago", with the date and time on hover. */
function When({ at, now }: { at: Timestamp; now: number }) {
  const { i18n } = useLingui();
  const words = useTimeWords();
  const date = timestampDate(at);
  return (
    <time dateTime={date.toISOString()} title={formatDateTime(date, i18n.locale)}>
      {words.ago(date, now)}
    </time>
  );
}

/** A time to come, as "8 min", with the date and time on hover. */
function Until({ at, now }: { at: Timestamp; now: number }) {
  const { i18n } = useLingui();
  const words = useTimeWords();
  const date = timestampDate(at);
  return (
    <time dateTime={date.toISOString()} title={formatDateTime(date, i18n.locale)}>
      {words.span(date.getTime() - now)}
    </time>
  );
}

/** How the pair came to its path, and when: "Public IPv4 stopped answering 14 min ago". */
function useHistory() {
  const { path } = useMeshWords();
  return (peer: ServerMeshPeer, now: number): ReactNode => {
    if (!peer.switchedAt) return null;
    const at = peer.switchedAt;
    const active = path(peer.path);
    const previous = path(peer.previousPath);
    const automatic =
      peer.switchReason === "preferred_path_returned" || peer.switchReason === "relay_endpoint_returned";
    if (peer.switchReason === "active_path_failed") {
      return (
        <Trans>
          {previous} stopped answering <When at={at} now={now} />
        </Trans>
      );
    }
    if (peer.switchState === "restored") {
      return (
        <Trans>
          Back on {active} <When at={at} now={now} />, after the new path failed
        </Trans>
      );
    }
    if (peer.switchReason === "relay_endpoint_returned" && peer.switchState === "returned") {
      return (
        <Trans>
          Moved to a faster relay address on its own <When at={at} now={now} />, checking at full packet size
        </Trans>
      );
    }
    if (peer.switchState === "returned") {
      return (
        <Trans>
          Back on {active} on its own <When at={at} now={now} />, checking at full packet size
        </Trans>
      );
    }
    if (peer.switchState === "confirmed" && automatic) {
      return (
        <Trans>
          Back on {active} on its own <When at={at} now={now} />, checked at full packet size
        </Trans>
      );
    }
    if (peer.switchReason === "relay_endpoint_changed") {
      return peer.switchState === "confirmed" ? (
        <Trans>
          On the reviewed relay address since <When at={at} now={now} />, checked at full packet size
        </Trans>
      ) : (
        <Trans>
          On the reviewed relay address since <When at={at} now={now} />
        </Trans>
      );
    }
    if (peer.switchState === "confirmed") {
      return (
        <Trans>
          On {active} since your review <When at={at} now={now} />, checked at full packet size
        </Trans>
      );
    }
    if (peer.switchState === "reviewed" || peer.switchReason === "preferred_path_recovered") {
      return (
        <Trans>
          On {active} since your review <When at={at} now={now} />
        </Trans>
      );
    }
    return <When at={at} now={now} />;
  };
}

/** The pairs of the network, each once, sorted by what needs a look, with each pair's one action. */
export function MeshPairs({
  pairs,
  forServerId,
  onSwitchPath,
}: {
  pairs: readonly MeshPair[];
  /** When shown on one server's page, lists each peer by its name rather than repeating this server's. */
  forServerId?: string | undefined;
  onSwitchPath?: ((path: NonNullable<ServerMeshPeer["pathSwitch"]>) => void) | undefined;
}) {
  const { t } = useLingui();
  const states = usePairStates(forServerId);
  const now = useControlPlaneNow(15_000);
  const [all, setAll] = useState(false);
  const headingId = useId();
  const listId = useId();
  if (pairs.length === 0) return null;
  const peerEnd = (pair: MeshPair) => (pair.from.id === forServerId ? pair.to : pair.from);
  const rows = pairs
    .map((pair) => ({ pair, state: states(pair) }))
    .sort((a, b) => {
      const order =
        PAIR_ORDER.indexOf(a.state.key) - PAIR_ORDER.indexOf(b.state.key) ||
        Number(b.pair.peer.pathSwitch !== undefined) - Number(a.pair.peer.pathSwitch !== undefined);
      if (order !== 0) return order;
      if (forServerId) return peerEnd(a.pair).name.localeCompare(peerEnd(b.pair).name);
      return a.pair.from.name.localeCompare(b.pair.from.name) || a.pair.to.name.localeCompare(b.pair.to.name);
    });
  const calm = rows.filter((row) => calmPair(row.pair, row.state)).length;
  const folds = rows.length > PAIRS_SHOWN && calm > 0;
  const shown = folds && !all ? rows.filter((row) => !calmPair(row.pair, row.state)) : rows;
  const total = rows.length;
  // The names' column is as wide as the longest pair or peer, in mono, so every state starts in one line.
  const names = forServerId
    ? Math.min(24, Math.max(4, ...rows.map((row) => peerEnd(row.pair).name.length)))
    : Math.min(36, Math.max(...rows.map((row) => row.pair.from.name.length + row.pair.to.name.length + 4)));
  const selfAwayKind = rows.find((row) => row.state.selfAway !== undefined)?.state.selfAway;
  return (
    <section className="mesh-pairs" aria-labelledby={headingId}>
      <div className="mesh-pairs-head">
        <h3 id={headingId}>{forServerId ? <Trans>Peers</Trans> : <Trans>Pairs</Trans>}</h3>
        {folds ? (
          <button
            type="button"
            className="mesh-fold-toggle"
            aria-expanded={all}
            aria-controls={listId}
            onClick={() => setAll(!all)}
          >
            <Icon name="chevron-right" size={14} className="mesh-chevron" />
            {forServerId ? (
              all ? (
                <Trans>Show fewer peers</Trans>
              ) : (
                <Trans>Show all {total} peers</Trans>
              )
            ) : all ? (
              <Trans>Show fewer pairs</Trans>
            ) : (
              <Trans>Show all {total} pairs</Trans>
            )}
          </button>
        ) : null}
      </div>
      {selfAwayKind ? (
        <p className="mesh-pairs-note">
          {selfAwayKind === "down" ? (
            <Trans>As last reported before this server went down.</Trans>
          ) : (
            <Trans>As last reported.</Trans>
          )}
        </p>
      ) : null}
      <ul
        id={listId}
        className="mesh-pair-list"
        aria-label={
          forServerId
            ? folds && !all
              ? t`Peers that need a look`
              : t`Each peer`
            : folds && !all
              ? t`Pairs that need a look`
              : t`Each pair`
        }
        style={{ "--mesh-pair-names": `${names}ch` } as CSSProperties}
      >
        {shown.map(({ pair, state }) => (
          <MeshPairRow
            key={pair.key}
            pair={pair}
            state={state}
            now={now}
            forServerId={forServerId}
            onSwitchPath={onSwitchPath}
          />
        ))}
      </ul>
      {shown.length === 0 ? (
        <p className="mesh-pairs-calm">
          {forServerId ? <Trans>Every peer is running.</Trans> : <Trans>Every pair is running.</Trans>}
        </p>
      ) : null}
    </section>
  );
}

/** States whose note is how the pair came to its path, so its facts leave Since out rather than say it twice. */
const NOTE_HISTORY: ReadonlySet<PairKey> = new Set(["fallback", "proving", "confirming"]);

function MeshPairRow({
  pair,
  state,
  now,
  forServerId,
  onSwitchPath,
}: {
  pair: MeshPair;
  state: PairState;
  now: number;
  forServerId?: string | undefined;
  onSwitchPath?: ((path: NonNullable<ServerMeshPeer["pathSwitch"]>) => void) | undefined;
}) {
  const { t } = useLingui();
  const [open, setOpen] = useState(false);
  const factsId = useId();
  const { path } = useMeshWords();
  const history = useHistory();
  const why = useWhy();
  const peer = pair.peer;
  const relay = peer.relayServer;
  const first = pair.from.name;
  const second = pair.to.name;
  const other = forServerId ? (pair.from.id === forServerId ? pair.to : pair.from) : undefined;
  const selfAway = state.selfAway !== undefined;
  const planned = path(peer.plannedPath);
  const note = selfAway ? null : state.end !== undefined ? (
    other ? (
      (state.end.state.heard ?? null)
    ) : (
      <>
        {state.end.name}
        {state.end.state.heard ? ` · ${state.end.state.heard}` : null}
      </>
    )
  ) : NOTE_HISTORY.has(state.key) ? (
    history(peer, now)
  ) : !peer.path && peer.plannedPath ? (
    <Trans>Proposed path {planned}</Trans>
  ) : null;
  const pathSwitch = peer.pathSwitch;
  // Never mid-proof, whatever the row's word: a reviewed switch would end the proof (#1049's re-check, N6).
  const switchable = pathSwitch !== undefined && !pair.proving && state.end === undefined && !selfAway;
  const reason = state.end === undefined && !selfAway ? why(pair, state, now) : null;
  const measured = useMeasured()(peer);
  return (
    <li className="mesh-pair-row" data-state={state.key} data-self-away={selfAway ? "true" : undefined}>
      <div className="mesh-pair-head">
        <button
          type="button"
          className="mesh-pair-toggle"
          aria-expanded={open}
          aria-controls={factsId}
          aria-label={other ? other.name : t`${first} and ${second}`}
          title={other ? other.name : `${first} ↔ ${second}`}
          onClick={() => setOpen(!open)}
        >
          <Icon name="chevron-right" size={14} className="mesh-chevron" />
          <span className="mesh-pair-names">
            {other ? (
              <code>{other.name}</code>
            ) : (
              <>
                <code>{first}</code>
                <span aria-hidden="true"> ↔ </span>
                <code>{second}</code>
              </>
            )}
          </span>
        </button>
        <span className="mesh-pair-path" title={relay ? `${path(peer.path)} · ${t`via ${relay}`}` : undefined}>
          {peer.path ? path(peer.path) : null}
          {relay ? <span className="mesh-pair-via"> {t`via ${relay}`}</span> : null}
        </span>
        {!selfAway ? (
          <StatusBadge status={state.status} label={state.word} labelIsState className="mesh-pair-state" />
        ) : null}
        {note ? <span className="mesh-pair-note">{note}</span> : null}
      </div>
      {reason ? <p className="mesh-pair-why">{reason}</p> : null}
      {/* On one server's own page, don't repeat this server's restart command on every peer row. */}
      {state.end?.state.fix && !selfAway ? (
        <div className="mesh-pair-act">
          <ServerStateFixButton state={state.end.state} size="sm" />
        </div>
      ) : state.relay?.state?.fix ? (
        <div className="mesh-pair-act">
          <ServerStateFixButton state={state.relay.state} size="sm" />
        </div>
      ) : state.relay ? (
        <RelayUpgrade id={state.relay.id} />
      ) : switchable && onSwitchPath ? (
        <div className="mesh-pair-act">
          <Button variant="secondary" size="sm" onClick={() => onSwitchPath(pathSwitch)}>
            <Trans>Switch to {measured}</Trans>
          </Button>
        </div>
      ) : null}
      <div id={factsId} className="mesh-pair-facts" hidden={!open}>
        {open ? <PairFacts pair={pair} now={now} sinceInNote={NOTE_HISTORY.has(state.key)} other={other} /> : null}
      </div>
    </li>
  );
}

/**
 * Upgrade agent for the relay that keeps a pair, only when its agent is older than the control plane: a current one has
 * nothing to upgrade, and the why line says to reconnect it (#1049's re-check, N5). Its own component, so only such a
 * row reads the whole fleet.
 */
function RelayUpgrade({ id }: { id: string }) {
  if (!useAgentBehind()(id)) return null;
  return (
    <div className="mesh-pair-act">
      <UpgradeAgentLink serverIds={[id]} />
    </div>
  );
}

/** Why a pair waits, or what it does on its own, beside its action, in one short sentence. */
function useWhy() {
  const { problem } = useMeshWords();
  const measuredOf = useMeasured();
  const switchWhy = useSwitchWhy();
  return (pair: MeshPair, state: PairState, now: number): ReactNode => {
    const peer = pair.peer;
    const measured = measuredOf(peer);
    if (state.key === "proving") {
      return <Trans>Proving {measured} on a shadow tunnel. The pair moves to it on its own if the proof holds.</Trans>;
    }
    if (!peer.running) return peer.problem ? problem(peer.reason, peer.problem) : null;
    // A running pair can have a problem too, as a relay that keeps it or a relay move the agents still check (H1).
    const trouble = peer.problem ? problem(peer.reason, peer.problem) : null;
    const offer = switchWhy(peer, measured, now);
    return trouble && offer ? (
      <>
        {trouble} {offer}
      </>
    ) : (
      (trouble ?? offer)
    );
  };
}

/** Why a running pair's measured switch waits, or what Dockwell does with it on its own. */
function useSwitchWhy() {
  const { problem } = useMeshWords();
  return (peer: ServerMeshPeer, measured: string, now: number): ReactNode => {
    const reason = peer.switchReviewReason;
    const retry = peer.switchRetryAt;
    const waits = retry !== undefined && timestampDate(retry).getTime() > now;
    if (!peer.pathSwitch) {
      // A faster path that failed is held back for its whole rejection, with nothing to switch to until then: the pair
      // says when Dockwell tries it again, or, for one it can't prove on its own, when it can be reviewed again.
      if (reason?.code === "recovery_rejected") {
        return waits ? (
          <Trans>
            A faster path failed its last proof. Dockwell tries again in <Until at={retry} now={now} />.
          </Trans>
        ) : (
          <Trans>A faster path failed its last proof. Dockwell tries again once its checks hold.</Trans>
        );
      }
      if (REVIEW_AFTER_HOLD.has(reason?.code ?? "")) {
        return waits ? (
          <Trans>
            A faster path failed its last switch. You can review it again in <Until at={retry} now={now} />.
          </Trans>
        ) : (
          <Trans>A faster path failed its last switch. You can review it again once its checks hold.</Trans>
        );
      }
      return null;
    }
    switch (reason?.code) {
      case undefined:
      case "":
        return <Trans>{measured} passed its checks. Working paths change only after review.</Trans>;
      case "recovery_scheduled":
        return (
          <Trans>{measured} passed its checks. Dockwell proves it on a shadow tunnel, then switches on its own.</Trans>
        );
      case "recovery_rejected": {
        return waits ? (
          <Trans>
            {measured} failed its last proof. Dockwell tries again in <Until at={retry} now={now} />.
          </Trans>
        ) : (
          <Trans>{measured} failed its last proof. Dockwell tries again once its checks hold.</Trans>
        );
      }
      default:
        return problem(reason, "");
    }
  };
}

function Fact({ term, children }: { term: ReactNode; children: ReactNode }) {
  return (
    <>
      <dt>{term}</dt>
      <dd>{children}</dd>
    </>
  );
}

/** A pair's facts, each with its label, in the panel's two columns. */
function PairFacts({
  pair,
  now,
  sinceInNote,
  other,
}: {
  pair: MeshPair;
  now: number;
  sinceInNote: boolean;
  other?: { id: string; name: string } | undefined;
}) {
  const { t, i18n } = useLingui();
  const { path, outcome } = useMeshWords();
  const history = useHistory();
  const peer = pair.peer;
  const relay = peer.relayServer;
  const received = formatBytes(peer.receivedBytes, i18n.locale);
  const sent = formatBytes(peer.sentBytes, i18n.locale);
  const mtu = peer.pathMtu;
  const milliseconds = new Intl.NumberFormat(i18n.locale, { maximumFractionDigits: 1 });
  const fallbacks = peer.fallbackPaths.map(path).join(" · ");
  const since = sinceInNote ? null : history(peer, now);
  return (
    <dl className="facts">
      {other ? (
        <Fact term={t`Peer`}>
          <Link to="/servers/$serverId" params={{ serverId: other.id }}>
            <code>{other.name}</code>
          </Link>
        </Fact>
      ) : null}
      <Fact term={t`Path`}>
        {peer.path ? path(peer.path) : <span className="fact-muted">{t`None yet`}</span>}
        {relay ? ` · ${t`via ${relay}`}` : null}
      </Fact>
      {peer.plannedPath ? <Fact term={t`Proposed path`}>{path(peer.plannedPath)}</Fact> : null}
      {since ? <Fact term={t({ context: "private network pair", message: "Since" })}>{since}</Fact> : null}
      {mtu ? <Fact term={t`Packet size`}>{t`${mtu} bytes`}</Fact> : null}
      {pair.lastHandshake ? (
        <Fact term={t`Last handshake`}>
          <When at={pair.lastHandshake} now={now} />
        </Fact>
      ) : null}
      {pair.lastCheck ? (
        <Fact term={t`Last check`}>
          <When at={pair.lastCheck} now={now} />
        </Fact>
      ) : null}
      {pair.lastHandshake || peer.receivedBytes || peer.sentBytes ? (
        <Fact term={t`Traffic`}>
          <Trans>
            {received} received · {sent} sent
          </Trans>
        </Fact>
      ) : null}
      {peer.observedEndpoint ? (
        <Fact term={t`Observed endpoint`}>
          <code>{peer.observedEndpoint}</code>
        </Fact>
      ) : null}
      {fallbacks ? <Fact term={t`Measured alternatives`}>{fallbacks}</Fact> : null}
      {pair.tests.length ? (
        <Fact term={t`Checks`}>
          <ul className="mesh-tests">
            {pair.tests.map((test) => {
              const state = outcome(test.outcome);
              const ms = milliseconds.format(test.rttMicros / 1000);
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
                  <span>{test.rttMicros ? t`${state} in ${ms} ms` : state}</span>
                </li>
              );
            })}
          </ul>
        </Fact>
      ) : null}
    </dl>
  );
}
