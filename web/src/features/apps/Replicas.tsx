// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { ConnectError, createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import { ChangeState, type PlacementServer, ServiceService } from "@dockwell/api";
import {
  Button,
  Callout,
  cx,
  Loading,
  Panel,
  SegmentedControl,
  SelectField,
  SkeletonRows,
  StatusBadge,
  Tag,
  TextField,
  useOff,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { keepPreviousData } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useEffect, useMemo, useState } from "react";

import { reasonOf, sentence } from "../../lib/errors";
import { formatDay } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useMay } from "../auth/may";
import { useChangeSheet } from "../changes/ChangeSheet";
import { PlaceCacheReader } from "../changes/PlaceCacheReader";
import { TrafficPathSheet } from "../domains/TrafficPath";
import { LossPolicyControls, RebalanceButton } from "../servers/LossPolicyControls";
import { usePlacementReason } from "../servers/placementWords";
import { useServerState } from "../servers/serverState";
import { useFleetView } from "../servers/useFleet";
import { ReadFailed } from "../shell/ReadFailed";
import { RefLink } from "../shell/RefLink";
import { useApp } from "./AppContext";
import { environmentOf } from "./app";
import { useHealthWords } from "./Health";
import { ReplicasTrafficBar, ReplicaTrafficLine, useAppReplicaTraffic } from "./ReplicaTraffic";
import "./Replicas.css";

type Mode = "auto" | "pool" | "match" | "servers";

/** What the panel asks for, before anyone plans it. */
interface Asked {
  replicas: number;
  mode: Mode;
  pool: string;
  /** A selector of any other shape, such as "region:eu", which the panel keeps as it is. */
  match: string;
  servers: readonly string[];
}

const POOL = "pool:";

/** A selector that's one pool term alone, such as "pool:web". */
const isPool = (selector: string) => /^pool:\S+$/.test(selector.trim());

/** The selector a placement asks for, as the panel has it. */
function selectorOf(want: Asked): string {
  if (want.mode === "pool") return want.pool ? POOL + want.pool : "";
  if (want.mode === "match") return want.match.trim();
  return "";
}

/**
 * How many replicas an app runs, where, and why each server (ADR 0118): one row a
 * server with its health and the scheduler's reason, a count and a placement to
 * change them, and Review plan, which plans it. With one server there's nothing to
 * choose, so it isn't shown (PRD principle 4).
 */
/** A server's name as a pick's label, which Open beside it makes a way to its page. */
const pickName = (s: PlacementServer) => s.serverName;

export function ReplicasPanel() {
  const { fleet } = useFleetView();
  if (!fleet) return null;
  return <Replicas />;
}

function Replicas() {
  const { t, i18n } = useLingui();
  const { servers: fleetServers } = useFleetView();
  const stateOf = useServerState();
  const reasonWords = usePlacementReason();
  const { service, health } = useApp();
  const words = useHealthWords();
  const sheet = useChangeSheet();
  const transport = useTransport();
  const client = useMemo(() => createClient(ServiceService, transport), [transport]);
  const may = useMay()(ServiceService.method.scaleService, { environment: environmentOf(service) });
  const off = useOff(may.reason || undefined);
  const mayMove = useMay()(ServiceService.method.relocateService, { install: true });
  const [asked, setAsked] = useState<Asked>();
  const [showMove, setShowMove] = useState(false);
  const [target, setTarget] = useState("");
  const [trafficDomain, setTrafficDomain] = useState<string>();
  const traffic = useAppReplicaTraffic(service, true);
  const selector = asked ? selectorOf(asked) : "";
  const read = useQuery(
    ServiceService.method.getServicePlacement,
    {
      id: service.id,
      replicas: asked && asked.mode !== "servers" ? asked.replicas : 0,
      selector,
    },
    { placeholderData: keepPreviousData },
  );
  const placement = read.data;
  // A way here to move it opens Move, once it's read where the app runs (the re-check's R7). Going back or reading
  // the page again doesn't open it again.
  const { add }: { add?: string } = useSearch({ strict: false });
  const navigate = useNavigate();
  const [nowhere, setNowhere] = useState<"servers" | "layout">();
  useEffect(() => {
    if (add !== "move" || !placement) return;
    // With nowhere to go, it says why, rather than open an empty Move (the third check's nit): no server that
    // may take it, or data Dockwell can't move (the fourth check's N2).
    const anywhere = placement.servers.some((s) => !s.replica && s.eligible);
    if (placement.canMoveData && anywhere) setShowMove(true);
    else setNowhere(placement.canMoveData ? "servers" : "layout");
    void navigate({ to: "/apps/$serviceId", params: { serviceId: service.id }, search: {}, replace: true });
  }, [add, placement, navigate, service.id]);
  if (!placement) {
    return (
      <Panel id="replicas" title={t`Replicas`} className="replicas">
        {read.isError ? (
          <ReadFailed
            error={read.error}
            title={t`Couldn't read where it runs`}
            onRetry={() => void read.refetch()}
            retrying={read.isFetching}
          >
            <Trans>It still runs as it did.</Trans>
          </ReadFailed>
        ) : (
          <Loading label={t`Reading where it runs`}>
            <SkeletonRows rows={2} lead="icon" end="value" dense />
          </Loading>
        )}
      </Panel>
    );
  }
  const runsOn = placement.servers.filter((s) => s.replica).map((s) => s.serverId);
  const set = placement.placement;
  const setSelector = set?.selector.trim() ?? "";
  // A selector is kept as it was set, whatever shape it has: a pool, or any other.
  const now: Asked = {
    replicas: set?.replicas || runsOn.length || 1,
    mode: !set ? "servers" : setSelector === "" ? "auto" : isPool(setSelector) ? "pool" : "match",
    pool: isPool(setSelector) ? setSelector.slice(POOL.length) : (placement.pools[0] ?? ""),
    match: isPool(setSelector) ? "" : setSelector,
    servers: runsOn,
  };
  const want = asked ?? now;
  const changed =
    asked !== undefined &&
    (want.mode !== now.mode ||
      (want.mode === "servers"
        ? want.servers.length > 0 && [...want.servers].sort().join() !== [...now.servers].sort().join()
        : want.replicas !== now.replicas || selectorOf(want) !== setSelector));
  const setWant = (next: Partial<Asked>) => setAsked({ ...want, ...next });
  // As many as the servers that may run it can hold, one each.
  const most = Math.max(1, placement.eligible);
  const fits = placement.eligible;
  const pinned = placement.pinnedBecause;
  const count = now.replicas;
  const pinnedTo = runsOn.length;
  const others =
    placement.servers.length -
    (want.mode === "servers"
      ? placement.servers.length
      : placement.servers.filter((s) => s.replica || s.chosen).length);
  const asking = want.replicas;
  const healthOf = (id: string) => health.servers.find((s) => s.serverId === id);

  const review = () => {
    const name = service.resource?.name ?? "";
    sheet.open({
      kind: "plan",
      make: () =>
        client.scaleService(
          want.mode === "servers"
            ? { id: service.id, serverIds: [...want.servers] }
            : { id: service.id, replicas: want.replicas, selector },
        ),
      planningLabel: t`Placing ${name}'s replicas`,
      // Once it applies, what the panel shows is what runs; a plan left unapplied keeps what was asked.
      onClose: (after) => {
        if (after && after.state !== ChangeState.PLANNED) setAsked(undefined);
      },
    });
  };

  const moveTargets = placement.servers.filter((s) => !s.replica && s.eligible);
  const reviewMove = (moveBackChangeId = "", destination = target) => {
    const name = service.resource?.name ?? "";
    sheet.open({
      kind: "plan",
      make: () =>
        client.relocateService({
          id: service.id,
          targetServerId: moveBackChangeId ? "" : destination,
          moveBackChangeId,
        }),
      planningLabel: t`Checking disk space and the private network for ${name}`,
      fixRefusal: (error, leave) => {
        switch (reasonOf(error)) {
          case "fleet_move_replica":
            return {
              message: t`This database has a read replica. Review promotion before moving its data.`,
              action: (
                <RouterButtonLink
                  to="/databases/$serviceId"
                  params={{ serviceId: service.id }}
                  hash="replicas"
                  onClick={leave}
                >
                  <Trans>Open database replicas</Trans>
                </RouterButtonLink>
              ),
            };
          case "fleet_move_cache_agent": {
            const fields = ConnectError.from(error).metadata;
            const server = fields.get("Dockwell-Server") ?? "";
            const serverName = fields.get("Dockwell-Server-Name") || server;
            if (fields.get("Dockwell-Server-Offline") === "true") {
              return {
                message: t`${serverName} is disconnected, so Dockwell can't check the cache from its reader. Reconnect its agent and review the move again.`,
                action: (
                  <RouterButtonLink to="/servers/$serverId" params={{ serverId: server }} onClick={leave}>
                    <Trans>Open server</Trans>
                  </RouterButtonLink>
                ),
              };
            }
            return {
              message:
                fields.get("Dockwell-Cache-Target-Agent") === "true"
                  ? t`The agent on ${serverName} can't end sessions for cache users. Update the agent and review the move again.`
                  : t`The agent on ${serverName} can't check the cache before the move. Update the agent and review the move again.`,
              action: (
                <RouterButtonLink to="/servers/$serverId/updates" params={{ serverId: server }} onClick={leave}>
                  <Trans>Open server updates</Trans>
                </RouterButtonLink>
              ),
            };
          }
          case "fleet_move_cache_return": {
            const fields = ConnectError.from(error).metadata;
            const server = fields.get("Dockwell-Target-Id") ?? "";
            const serverName = fields.get("Dockwell-Target") ?? server;
            return {
              message: t`The original cache endpoint on ${serverName} can't serve the current readers.`,
              action: (
                <Button variant="secondary" size="sm" onClick={() => reviewMove("", server)}>
                  <Trans>Review a new move</Trans>
                </Button>
              ),
            };
          }
          case "fleet_move_cache_default_user": {
            const fields = ConnectError.from(error).metadata;
            const reader = fields.get("Dockwell-Reader") ?? "";
            const readerId = fields.get("Dockwell-Reader-Id") ?? "";
            const environment = fields.get("Dockwell-Environment") ?? "";
            const target = fields.get("Dockwell-Target") ?? "";
            const targetId = fields.get("Dockwell-Target-Id") ?? "";
            const cache = fields.get("Dockwell-Cache") ?? "";
            return {
              message: (
                <Trans>
                  <RefLink kind="app" id={readerId} look="plain">
                    {reader}
                  </RefLink>{" "}
                  signs in to {cache} as its administrator. Moving the cache would send that password between servers in
                  clear text. Move the app to {target} first.
                </Trans>
              ),
              action: <PlaceCacheReader {...{ reader, readerId, environment, cache, target, targetId }} />,
            };
          }
          default:
            return undefined;
        }
      },
      onClose: (after) => {
        if (after?.state === ChangeState.APPLIED) {
          setTarget("");
          setShowMove(false);
          void read.refetch();
        }
      },
    });
  };

  const modes = [
    { value: "auto" as const, label: t`Auto` },
    ...(placement.pools.length > 0 ? [{ value: "pool" as const, label: t`Pool` }] : []),
    { value: "match" as const, label: t`Matching` },
    { value: "servers" as const, label: t`Servers` },
  ];
  const rows: readonly PlacementServer[] =
    want.mode === "servers" ? placement.servers : placement.servers.filter((s) => s.replica || s.chosen);
  const awayIds = new Set((fleetServers ?? []).filter((f) => stateOf(f).kind !== "live").map((f) => f.id));

  return (
    <Panel
      id="replicas"
      title={t`Replicas`}
      className="replicas"
      actions={
        placement.canMoveData && mayMove.allowed && moveTargets.length > 0 ? (
          <Button size="sm" variant="secondary" onClick={() => setShowMove(!showMove)}>
            <Trans>Move</Trans>
          </Button>
        ) : placement.pinnedBecause ? null : (
          <span className="replicas-count">
            {placement.placement ? (
              <Trans>{count} wanted</Trans>
            ) : (
              plural(pinnedTo, { one: "Pinned to # server", other: "Pinned to # servers" })
            )}
          </span>
        )
      }
    >
      {pinned ? (
        // The server says it whole, as its words carry the app's name and its data.
        <p className="replicas-pinned">{`${pinned}.`}</p>
      ) : (
        <div className="replicas-controls">
          {want.mode === "servers" ? null : (
            <fieldset className="replicas-stepper" disabled={!may.allowed} {...off.props}>
              <legend className="replicas-legend">
                <Trans>Replicas</Trans>
              </legend>
              <Button
                variant="ghost"
                size="sm"
                icon="minus"
                aria-label={t`Fewer replicas`}
                disabled={want.replicas <= 1}
                onClick={() => setWant({ replicas: want.replicas - 1 })}
              />
              <output className="replicas-number" aria-live="polite">
                {want.replicas}
              </output>
              <Button
                variant="ghost"
                size="sm"
                icon="plus"
                aria-label={t`More replicas`}
                disabled={want.replicas >= most}
                onClick={() => setWant({ replicas: want.replicas + 1 })}
              />
            </fieldset>
          )}
          <SegmentedControl
            label={t`Placement`}
            size="sm"
            options={modes}
            value={want.mode}
            onChange={(mode) =>
              setWant({
                mode,
                servers: mode === "servers" ? now.servers : want.servers,
                // A count that came from servers named carries over as a count.
                replicas: want.mode === "servers" ? Math.max(1, want.servers.length) : want.replicas,
              })
            }
          />
          {want.mode === "match" ? (
            <TextField
              label={t`Servers matching`}
              size="sm"
              mono
              placeholder="region:eu"
              value={want.match}
              disabled={!may.allowed}
              error={read.isError ? sentence(read.error) : undefined}
              onChange={(e) => setWant({ match: e.target.value })}
            />
          ) : null}
          {want.mode === "pool" && placement.pools.length > 1 ? (
            <SelectField
              label={t`Pool`}
              size="sm"
              mono
              value={want.pool}
              options={placement.pools.map((p) => ({ value: p, label: p }))}
              onChange={(e) => setWant({ pool: e.target.value })}
            />
          ) : null}
          {off.why}
        </div>
      )}
      {nowhere && !showMove ? (
        <p className="replicas-muted" role="status">
          {nowhere === "servers"
            ? t`No other server can take ${service.resource?.name ?? ""} now, so it can't move. Each server below says why.`
            : t`Dockwell can't move ${service.resource?.name ?? ""}'s data, which isn't in volumes it manages, so it can't move.`}
        </p>
      ) : null}
      {showMove && placement.canMoveData && mayMove.allowed ? (
        <div className="replicas-controls">
          <SelectField
            label={t`Destination server`}
            size="sm"
            value={target}
            options={[
              { value: "", label: t`Choose a server` },
              ...moveTargets.map((s) => ({ value: s.serverId, label: s.serverName })),
            ]}
            onChange={(e) => setTarget(e.target.value)}
          />
          <Button
            size="sm"
            variant="primary"
            icon="commit"
            disabled={!moveTargets.some((s) => s.serverId === target)}
            onClick={() => reviewMove()}
          >
            <Trans>Review move</Trans>
          </Button>
        </div>
      ) : null}
      {placement.moveBackChangeId && placement.moveBackUntil && mayMove.allowed ? (
        <div className="replicas-controls">
          <p className="replicas-muted">
            <Trans>Previous server kept until {formatDay(timestampDate(placement.moveBackUntil), i18n.locale)}.</Trans>
          </p>
          <Button size="sm" onClick={() => reviewMove(placement.moveBackChangeId)}>
            <Trans>Move back</Trans>
          </Button>
        </div>
      ) : null}
      {placement.canReschedule ? (
        <>
          <LossPolicyControls
            key={service.id}
            target={{ serviceId: service.id }}
            enabled={set?.rescheduleOnLoss}
            boundSeconds={set?.lossBoundSeconds}
            onApplied={() => void read.refetch()}
          />
          <RebalanceButton
            servers={placement.rebalanceServers}
            target={{ serviceId: service.id }}
            onApplied={() => void read.refetch()}
          />
        </>
      ) : null}
      <ReplicasTrafficBar
        traffic={traffic}
        replicaServerIds={runsOn}
        awayIds={awayIds}
        onOpenTraffic={setTrafficDomain}
      />
      <ul className="replicas-list">
        {rows.map((s) => {
          const h = healthOf(s.serverId);
          const picked = want.mode === "servers" && want.servers.includes(s.serverId);
          const gains = want.mode === "servers" ? picked && !s.replica : s.chosen && !s.replica;
          const loses = want.mode === "servers" ? s.replica && !picked : s.replica && !s.chosen;
          const listed = fleetServers?.find((f) => f.id === s.serverId);
          const awayState = listed ? stateOf(listed) : undefined;
          const away = awayState && awayState.kind !== "live" ? awayState : undefined;
          return (
            <li
              key={s.serverId}
              className={cx(
                "replicas-row",
                !s.replica && !gains && "is-idle",
                !s.eligible && !s.replica && "is-ineligible",
              )}
            >
              {want.mode === "servers" && !placement.pinnedBecause ? (
                // Picking: the whole of the server's name takes the tap, as one label, and Open is its own (#1049, G9).
                <label className="replicas-pick-label">
                  <input
                    type="checkbox"
                    className="dw-checkbox replicas-pick"
                    checked={picked}
                    disabled={!may.allowed || (!s.eligible && !s.replica)}
                    onChange={(e) =>
                      setWant({
                        servers: e.target.checked
                          ? [...want.servers, s.serverId]
                          : want.servers.filter((id) => id !== s.serverId),
                      })
                    }
                  />
                  {/* A link can't sit in a checkbox's label: the name is the label's words, and Open beside the
                      row opens its page, so the name still leads to the server. */}
                  <code className="replicas-server">{pickName(s)}</code>
                </label>
              ) : (
                <code className="replicas-server">
                  <RefLink kind="server" id={s.serverId} look="plain">
                    {s.serverName}
                  </RefLink>
                </code>
              )}
              {away ? (
                // A server that's down, or waiting for its agent, in the word every fleet screen has for it (#1049).
                <StatusBadge status={away.status} label={away.word} labelIsState />
              ) : s.replica && h ? (
                <StatusBadge status={h.status} label={words.kind(h.kind)} labelIsState />
              ) : null}
              {gains ? <Tag label={t`Gains a replica`} /> : null}
              {loses ? <Tag label={t`Loses its replica`} /> : null}
              {s.cordoned ? <Tag label={t`Cordoned`} /> : null}
              {/* The scheduler's "offline" is what the badge says already. Its reason in the reader's words (#1049, H1). */}
              {away && (s.reasonCode === "offline" || s.reason === "offline") ? null : (
                <span className="replicas-reason">{reasonWords(s)}</span>
              )}
              {want.mode === "servers" && !placement.pinnedBecause ? (
                <Link
                  to="/servers/$serverId"
                  params={{ serverId: s.serverId }}
                  className="replicas-open"
                  aria-label={t`Open ${s.serverName}`}
                >
                  <Trans>Open</Trans>
                </Link>
              ) : null}
              {s.replica ? (
                <ReplicaTrafficLine
                  serverId={s.serverId}
                  serverName={s.serverName}
                  away={away}
                  traffic={traffic.byServer.get(s.serverId)}
                  hasFleetDomains={traffic.domains.length > 0}
                  onOpenTraffic={setTrafficDomain}
                />
              ) : null}
            </li>
          );
        })}
      </ul>
      {others > 0 ? (
        <p className="replicas-muted">
          {plural(others, { one: "# more server runs none", other: "# more servers run none" })}
        </p>
      ) : null}
      {placement.refusal && asked && want.mode !== "servers" ? (
        <Callout
          tone="warning"
          title={t`Can't place ${asking} replicas`}
          actions={
            fits > 0 ? (
              <Button size="sm" onClick={() => setWant({ replicas: fits })}>
                {t`Use ${fits}`}
              </Button>
            ) : (
              <RouterButtonLink to="/servers" size="sm">
                <Trans>Open servers</Trans>
              </RouterButtonLink>
            )
          }
        >
          {fits > 0
            ? plural(fits, {
                one: "The servers it may run on hold # replica.",
                other: "The servers it may run on hold # replicas.",
              })
            : t`No server it may run on takes one.`}
        </Callout>
      ) : null}
      {changed && !placement.pinnedBecause ? (
        <div className="replicas-actions">
          <Button variant="ghost" size="sm" onClick={() => setAsked(undefined)}>
            <Trans>Cancel</Trans>
          </Button>
          <Button
            variant="primary"
            size="sm"
            icon="commit"
            disabled={!may.allowed || (placement.refusal !== "" && want.mode !== "servers")}
            onClick={review}
          >
            <Trans>Review plan</Trans>
          </Button>
        </div>
      ) : null}
      {trafficDomain ? <TrafficPathSheet domain={trafficDomain} onClose={() => setTrafficDomain(undefined)} /> : null}
    </Panel>
  );
}
