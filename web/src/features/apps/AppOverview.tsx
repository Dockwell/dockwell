// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import { createClient } from "@connectrpc/connect";
import { useQuery, useTransport } from "@connectrpc/connect-query";
import {
  ChangeService,
  ChangeState,
  Connection,
  type Container,
  type Domain,
  type DomainRoute,
  DomainService,
  EventKind,
  EventService,
  GuessableSecret,
  HealthCheckKind,
  type Mount,
  Protocol,
  ResourceService,
  RestartPolicy,
  type ServiceInfo,
  ServiceService,
  UpdateSource,
} from "@dockwell/api";
import {
  Button,
  Callout,
  cx,
  Icon,
  Loading,
  Panel,
  PHONE_QUERY,
  Skeleton,
  SkeletonRows,
  StatusBadge,
  Tag,
  Timeline,
  type TimelineEvent,
  useMediaQuery,
  useOff,
} from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { Fragment, type ReactNode, useEffect, useMemo, useState } from "react";

import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { happenedAt, shownSummary, useDescribe, useHealthEventWords } from "../activity/describe";
import { useWatchAddress, WatchAddressView } from "../alerts/WatchAddress";
import { type Offer, useMay } from "../auth/may";
import { AppBackups } from "../backups/AppBackups";
import { InstalledPanel } from "../catalog/InstalledPanel";
import { useChangeSheet } from "../changes/ChangeSheet";
import { MachineWords } from "../changes/FailureNotice";
import { withoutIds } from "../changes/plan";
import { useWaitingFor } from "../changes/waiting";
import { TrafficPathSheet } from "../domains/TrafficPath";
import { CopyButton } from "../servers/CopyButton";
import { PrivateTag } from "../servers/ServerAddress";
import { useAgoNow, useControlPlaneNow, useFleetView } from "../servers/useFleet";
import { ActionMenu } from "../shell/ActionMenu";
import { ReadFailed } from "../shell/ReadFailed";
import { RefLink } from "../shell/RefLink";
import { useRuntimes } from "../websites/website";
import { AddDomainSheet, type MoveBehind, moveBehindOf } from "./AddDomainSheet";
import { AddPortSheet } from "./AddPortSheet";
import { useApp, useRevisions } from "./AppContext";
import { AppMetrics } from "./AppMetrics";
import {
  appOf,
  bareImage,
  canRollBackTo,
  companions,
  deployedAt,
  environmentOf,
  imageOf,
  isDockerSocket,
  isMoving,
  nameOf,
  revisionName,
  stoppedByRevision,
  valuesOf,
} from "./app";
import { DomainFacts, DomainNote, useSilent } from "./DomainNote";
import {
  type DomainRead,
  isRateLimitedTestAddress,
  lookOf,
  mayBeBehind,
  routeWhere,
  useAppDomains,
  visitorUrl,
} from "./domains";
import { ExportSheet } from "./ExportSheet";
import { envCountWords } from "./envCounts";
import { HealthBadge, RunsOnServers, resolveHealthCheck, useHealthWords, useRunsNow } from "./Health";
import { type AppHealth, type RunsOnServer, runsAsFarAsAnyoneKnows, useHealth } from "./health";
import { BuiltImageLabel, builtSourceParts, WhatRuns, WholeImage } from "./ImageName";
import { useImageConfig } from "./imageConfig";
import { isPrivate, type OpenWay, openWaysOf, PrivateButton, PrivateFact, PrivateSheet } from "./PrivateSheet";
import { ReplicasPanel } from "./Replicas";
import { RuntimeSheet } from "./RuntimeSheet";
import { useRevisionLook, useRevisionTitle, useWhoWords } from "./revision";
import { knownVersion, newerBuild, runtimeEnv, runtimeOf, runtimeWords } from "./runtime";
import { SourcePanel } from "./Source";
import { offered, UpdateCard } from "./updates";
import { UpgradeProgress } from "./upgrade";
import { usePlaces } from "./useServices";
import { useAppWords } from "./words";

const RECENT = 5;

/**
 * One app at a glance (App-Overview, M-App): how it runs now and where it is reached,
 * how that has gone, its recent deployments, how it is configured, and what it runs
 * with. It says what is wrong first, with the way out. What it uses is its Metrics
 * card, once its servers' samples carry it (#797).
 */
export function AppOverview() {
  const { service } = useApp();
  // A catalog install's update is its catalog panel's, with its plan, as it has been (ADR 0079).
  const update = service.update?.source === UpdateSource.CATALOG ? undefined : service.update;
  return (
    <div className="app-overview">
      <div className="app-main">
        <WaitingNotice />
        <AppNotice />
        <RunningPanel />
        <ReplicasPanel />
        {/* What's newer takes room in the main column when there's something to take, and an
            update under way, or just landed, takes its place (ADR 0079, ADR 0080). */}
        <UpgradeProgress
          service={service}
          fallback={update && offered(update) ? <UpdateCard service={service} /> : null}
        />
        <InstalledPanel service={service} />
        <RecentHealth />
        <RecentDeployments />
      </div>
      <div className="app-aside">
        <AppMetrics service={service} />
        <SourcePanel />
        <ConfigurationPanel />
        {update && !offered(update) ? <UpdateCard service={service} /> : null}
        <HealthCheckPanel />
        <VolumesPanel app={appOf(service)} />
        <AppBackups service={service} app={appOf(service)} />
        <RunsWithPanel />
      </div>
    </div>
  );
}

/**
 * A change to this app, or to one of its routes, that a token proposed and only
 * a person can apply, such as one the CLI stopped at for a person: whoever
 * didn't run it learns of it here, and on Activity.
 */
function WaitingNotice() {
  const { i18n } = useLingui();
  const { service } = useApp();
  const sheet = useChangeSheet();
  const name = nameOf(service);
  const scope = service.resource?.scope ?? "";
  const routes = new Set(
    useAppDomains(service).domains.flatMap((domain) =>
      domain.routes.filter((route) => route.service === name).map((route) => route.name),
    ),
  );
  const waiting = useWaitingFor(
    (ref) =>
      ref.scope === scope &&
      ((ref.kind === "service" && ref.name === name) || (ref.kind === "route" && routes.has(ref.name))),
  );
  const first = waiting[0];
  if (!first) return null;
  return (
    <Callout
      tone="warning"
      title={plural(waiting.length, {
        one: "# change to this app needs your approval",
        other: "# changes to this app need your approval",
      })}
      actions={
        <Button variant="primary" icon="commit" onClick={() => sheet.open({ kind: "change", id: first.id })}>
          <Trans>Review plan</Trans>
        </Button>
      }
    >
      {waiting.length === 1 ? (
        <Trans>
          {shownSummary(first, i18n)}. It was proposed with an API token, and its plan is one only a signed-in person
          may apply. Nothing changes until someone does.
        </Trans>
      ) : (
        <Trans>
          The newest is {shownSummary(first, i18n)}. They were proposed with API tokens, and their plans are ones only a
          signed-in person may apply. Nothing changes until someone does; Activity lists them all.
        </Trans>
      )}
    </Callout>
  );
}

/**
 * What a health state comes to, as a notice, where the record has nothing worse to say:
 * the fact, what follows and what to do. What its check said is in the panel below it.
 */
function HealthNotice({
  health,
  name,
  serviceId,
  restart,
}: {
  health: AppHealth;
  name: string;
  serviceId: string;
  restart: RestartPolicy;
}) {
  const { t } = useLingui();
  const { fleet, servers } = useFleetView();
  if (health.read !== "read") return null;
  const where = health.servers
    .filter((s) => s.kind === health.kind)
    .map((s) => s.serverName)
    .join(", ");
  const logs = (
    <RouterButtonLink to="/apps/$serviceId/logs" params={{ serviceId }}>
      <Trans>See its logs</Trans>
    </RouterButtonLink>
  );
  switch (health.kind) {
    case "not-running":
      return (
        <Callout
          tone="critical"
          title={fleet ? t`${name} isn't running on ${where}` : t`${name} isn't running`}
          actions={logs}
        >
          {/* What says none gets unless-stopped, as its Restarts row says. */}
          {restart === RestartPolicy.ALWAYS ||
          restart === RestartPolicy.UNLESS_STOPPED ||
          restart === RestartPolicy.UNSPECIFIED ? (
            <Trans>Docker restarts it only when it stops on its own, so someone stopped it. Start it, or deploy.</Trans>
          ) : restart === RestartPolicy.ON_FAILURE ? (
            <Trans>Docker restarts it only when it exits with an error, and doesn't now. Start it, or deploy.</Trans>
          ) : (
            <Trans>Nothing starts it again on its own. Start it, or deploy.</Trans>
          )}
        </Callout>
      );
    case "unhealthy":
      return (
        <Callout
          tone="warning"
          title={fleet ? t`${name} fails its health check on ${where}` : t`${name} fails its health check`}
          actions={logs}
        >
          <Trans>
            It stays up until someone changes something. Fix what its check reports, or the check, then deploy.
          </Trans>
        </Callout>
      );
    case "paused":
      return (
        <Callout tone="warning" title={fleet ? t`${name} is paused on ${where}` : t`${name} is paused`}>
          <Trans>It serves no traffic while paused.</Trans>
        </Callout>
      );
    case "unknown": {
      const unknown = health.servers.filter((s) => s.kind === "unknown");
      const blind = unknown.find((s) => s.dockerUnreadableSince);
      const gone = unknown.find((s) =>
        servers?.some((f) => f.id === s.serverId && f.connection !== Connection.CONNECTED),
      );
      const which = blind ?? gone ?? unknown[0];
      const server = which?.serverName ?? "";
      const waiting =
        gone !== undefined && servers?.find((f) => f.id === gone.serverId)?.connection === Connection.PENDING;
      // What puts it right is on the server's page, with the command to run there when only a shell can.
      return (
        <Callout
          tone="warning"
          title={t`Nobody can say how ${name} runs`}
          actions={which ? <ServerLink id={which.serverId} name={server} /> : undefined}
        >
          {blind ? (
            <Trans>Docker isn't answering the agent on {server}. It may well be running.</Trans>
          ) : gone && waiting ? (
            <Trans>{server} is waiting for its agent. It may well be running.</Trans>
          ) : gone ? (
            <Trans>{server} is down. It may well be running.</Trans>
          ) : (
            <Trans>The agent on {server} hasn't said how it runs lately. It may well be running.</Trans>
          )}
        </Callout>
      );
    }
    case "healthy":
    case "running":
    case "starting":
      return null;
  }
}

/** The fact, then what it means, then what to do, when anything needs saying. */
function AppNotice() {
  const { t } = useLingui();
  const { service, state, health } = useApp();
  const sheet = useChangeSheet();
  const name = nameOf(service);
  const downList = state.downServers ?? (state.away === "waiting" ? [] : state.servers);
  const waitingList = state.waitingServers ?? (state.away === "waiting" ? state.servers : []);
  const downPhrase = (list: readonly string[]) => {
    const servers = list.join(", ");
    return plural(list.length, { one: `${servers} is down`, other: `${servers} are down` });
  };
  const waitingPhrase = (list: readonly string[]) => {
    const servers = list.join(", ");
    return plural(list.length, {
      one: `${servers} is waiting for its agent`,
      other: `${servers} are waiting for their agents`,
    });
  };
  const awayTitle =
    downList.length > 0 && waitingList.length > 0
      ? `${downPhrase(downList)} · ${waitingPhrase(waitingList)}`
      : waitingList.length > 0
        ? waitingPhrase(waitingList)
        : downPhrase(downList.length > 0 ? downList : state.servers);
  const image = imageOf(service);
  const revision = revisionName(service.revision);
  const runsNow = useRunsNow(health, name);
  const openChange = (id: string) => sheet.open({ kind: "change", id });
  switch (state.kind) {
    case "deploying":
      // An update says how it goes as its phases, in the place of what's newer, where any other deploy has
      // its steps in the plan (ADR 0080).
      return (
        <UpgradeProgress
          service={service}
          elsewhere
          fallback={
            <Callout
              tone="info"
              shape="spinner"
              title={t`Deploying ${revision} of ${name}`}
              actions={
                <Button onClick={() => openChange(service.changeId)}>
                  <Trans>Follow it</Trans>
                </Button>
              }
            >
              <Trans>It keeps going whether or not you stay here. Its steps show in the plan.</Trans>
            </Callout>
          }
        />
      );
    case "waiting":
      return (
        <Callout
          tone="warning"
          title={awayTitle}
          actions={
            <>
              <ServerLinks names={state.servers} />
              {service.rolledBackChangeId !== "" ? (
                <Button onClick={() => openChange(service.rolledBackChangeId)}>
                  <Trans>See why</Trans>
                </Button>
              ) : (
                <Button onClick={() => openChange(service.changeId)}>
                  <Trans>Open the plan</Trans>
                </Button>
              )}
            </>
          }
        >
          {service.rolledBackChangeId !== "" ? (
            <Trans>
              Once it reconnects, Dockwell puts <code>{image}</code> back, after a deploy that failed.
            </Trans>
          ) : state.away === "waiting" ? (
            state.servers.length > 1 ? (
              <Trans>The deploy carries on once their agents connect.</Trans>
            ) : (
              <Trans>The deploy carries on once its agent connects.</Trans>
            )
          ) : state.away === "mixed" ? (
            <Trans>The deploy carries on once their agents are back.</Trans>
          ) : (
            <Trans>The deploy carries on once its agent reconnects.</Trans>
          )}
        </Callout>
      );
    case "rollback-failed":
      return (
        <Callout
          tone="critical"
          title={t`Putting ${name} back failed too`}
          actions={
            <Button onClick={() => openChange(service.rolledBackChangeId)}>
              <Trans>See why</Trans>
            </Button>
          }
        >
          {state.error ? (
            <span>
              <MachineWords>{withoutIds(state.error)}</MachineWords>{" "}
            </span>
          ) : null}
          {health.read !== "read" ? (
            <Trans>
              {name} may not be running, or may be running the new version. Check it, then deploy what should run, or
              fix it on the server.
            </Trans>
          ) : runsNow ? (
            <>
              {runsNow} <Trans>Deploy what should run, or fix it on the server.</Trans>
            </>
          ) : (
            <Trans>
              Something of {name} runs, and Dockwell can't say which version. Check it, then deploy what should run, or
              fix it on the server.
            </Trans>
          )}
        </Callout>
      );
    case "failed":
      return (
        <Callout
          tone="critical"
          title={t`The last deploy of ${name} failed`}
          actions={
            <Button onClick={() => openChange(service.changeId)}>
              <Trans>Open the plan</Trans>
            </Button>
          }
        >
          {state.error ? (
            <span>
              <MachineWords>{withoutIds(state.error)}</MachineWords>{" "}
            </span>
          ) : null}
        </Callout>
      );
    case "rolled-back":
      return (
        <Callout
          tone="warning"
          title={t`The last deploy failed, so Dockwell rolled it back`}
          actions={
            <Button onClick={() => openChange(service.rolledBackChangeId)}>
              <Trans>See why</Trans>
            </Button>
          }
        >
          {runsAsFarAsAnyoneKnows(health) ? (
            <Trans>
              {name} is on <code>{image}</code>, as it was before that deploy. Fix what stopped the deploy, then deploy
              again.
            </Trans>
          ) : (
            <>
              <Trans>
                Dockwell put <code>{image}</code> back, as it was before that deploy.
              </Trans>{" "}
              {runsNow} <Trans>Fix what stopped the deploy, then deploy again.</Trans>
            </>
          )}
        </Callout>
      );
    case "offline":
      return (
        <Callout tone="warning" title={awayTitle} actions={<ServerLinks names={state.servers} />}>
          {state.away === "waiting" ? (
            state.servers.length > 1 ? (
              <Trans>Dockwell can't see or change {name} there until their agents connect.</Trans>
            ) : (
              <Trans>Dockwell can't see or change {name} there until its agent connects.</Trans>
            )
          ) : state.away === "mixed" ? (
            <Trans>
              Dockwell can't see or change {name} there until their agents are back. It may still run on{" "}
              {downList.join(", ")}.
            </Trans>
          ) : (
            <Trans>Dockwell can't see or change {name} there until its agent reconnects. It may well be running.</Trans>
          )}
        </Callout>
      );
    case "unreadable":
      return (
        <Callout tone="critical" title={t`Dockwell can't read what ${name} runs`}>
          <Trans>
            What the control plane stores for it was changed, or sealed with keys this install hasn't got, so Dockwell
            won't use it, and can't change {name}. Its containers keep running as they are. Restore the database and the
            key file from the same backup.
          </Trans>
        </Callout>
      );
    case "unplaced":
      return (
        <Callout tone="warning" title={t`${name} has no server in the fleet`}>
          <Trans>
            Each server it ran on has left the fleet, so Dockwell can't see it or change it there, and its containers
            may still be running on them. Deploy it to run it on a server in the fleet.
          </Trans>
        </Callout>
      );
  }
  if (stoppedByRevision(service, state)) return null;
  // An update that just landed says so, with Undo, in the place of what's newer (ADR 0080), so here
  // it's what its health says.
  return (
    <HealthNotice
      health={health}
      name={name}
      serviceId={service.id}
      restart={appOf(service)?.restart ?? RestartPolicy.UNSPECIFIED}
    />
  );
}

/**
 * How it runs now, by what its servers say, and where it is reached. Who deployed it
 * and when is the page's lead and the timeline's first line, so wide screens lead here
 * with the address; a phone has no lead, so it says it here. During a deploy the image
 * that runs is the one before it, until it is replaced.
 */
function RunningPanel() {
  const { t } = useLingui();
  const { service, state, health } = useApp();
  const phone = useMediaQuery(PHONE_QUERY);
  const { fleet } = useFleetView();
  const who = useWhoWords();
  const time = useTimeWords();
  const now = useAgoNow(deployedAt(service));
  const revisions = useRevisions(service.id).revisions;
  const app = appOf(service);
  const image = imageOf(service);
  const revision = revisionName(service.revision);
  const when = service.updateTime ? time.ago(timestampDate(service.updateTime), now) : "";
  const moving = isMoving(state);
  const [addingPort, setAddingPort] = useState(false);
  const [addingDomain, setAddingDomain] = useState(false);
  // An action on what you can see stays where it is, off, with why (ADR 0059).
  const mayAddPort = useMay()(ServiceService.method.addServicePort, { environment: environmentOf(service) });
  // An arrival sends you here to add one. Going back or reading the page again shouldn't open it again.
  const navigate = useNavigate();
  const { add }: { add?: "domain" | "port" | "move" } = useSearch({ strict: false });
  useEffect(() => {
    // Move is the Replicas panel's, which opens it once it knows where the app runs.
    if (!add || add === "move") return;
    if (add === "domain") setAddingDomain(true);
    if (add === "port") setAddingPort(true);
    void navigate({ to: "/apps/$serviceId", params: { serviceId: service.id }, search: {}, replace: true });
  }, [add, navigate, service.id]);
  // Once something reaches it, the ways to add another sit up here.
  const { domains, failed: domainsUnread } = useAppDomains(service);
  const [movingBehind, setMovingBehind] = useState<MoveBehind>();
  // What it couldn't read may well be there, so the ways to add another stay in reach.
  const reached = (app?.ports.length ?? 0) > 0 || domains.length > 0 || domainsUnread;
  // While it deploys, what runs is the revision before it, if there is one.
  const before = moving
    ? revisions?.find((r) => r.number < service.revision && !r.deleted && r.image !== "")
    : undefined;
  // While a rollback runs or waits, what is there is what nobody can say yet.
  const rollingBack = (moving && service.rolledBackChangeId !== "") || state.kind === "rollback-failed";
  const running = rollingBack ? "" : moving ? bareImage(before?.image ?? "") : image;
  const runningBuild = rollingBack
    ? undefined
    : moving
      ? (before?.gitSource ??
        (before?.build ? { url: before.build.url, ref: before.build.ref, commit: before.build.commit } : undefined))
      : service.spec?.build?.source.case === "git"
        ? service.spec.build.source.value
        : undefined;
  const builtParts = builtSourceParts(runningBuild, nameOf(service));
  const away = state.servers.join(", ");
  return (
    <Panel
      title={t`What runs`}
      actions={
        // The title carries the state on wide screens; the phone's header has only the word.
        <span className="app-running-actions">
          {reached ? (
            <>
              <PanelLink offer={mayAddPort} onClick={() => setAddingDomain(true)}>
                <Trans>Add a domain</Trans>
              </PanelLink>
              <PanelLink offer={mayAddPort} onClick={() => setAddingPort(true)}>
                <Trans>Add a port</Trans>
              </PanelLink>
            </>
          ) : null}
        </span>
      }
      flush
      className="app-running"
    >
      {stoppedByRevision(service, state) ? (
        <ul className="app-runs">
          {service.deployments.map((deployment) => (
            <li key={deployment.serverId} className="app-runs-row">
              {fleet ? (
                <code className="app-runs-server">
                  <RefLink kind="server" id={deployment.serverId} look="plain">
                    {deployment.serverName}
                  </RefLink>
                </code>
              ) : null}
              <StatusBadge status="stopped" label={t`Stopped`} labelIsState />
            </li>
          ))}
        </ul>
      ) : (
        <RunsOnServers health={health} fleet={fleet} />
      )}
      {phone ? (
        <p className="app-running-now">
          {state.kind === "rollback-failed" ? (
            <Trans>Rolling back failed {when}</Trans>
          ) : state.kind === "rolled-back" ? (
            <Trans>
              {revision} rolled back by Dockwell {when}
            </Trans>
          ) : moving ? (
            <Trans>
              {revision} started deploying {when}
            </Trans>
          ) : (
            who.revisionDeployed(revisions?.[0]?.change, revision, when)
          )}
        </p>
      ) : null}
      <ReachedAt
        app={app}
        service={service}
        onAddPort={() => setAddingPort(true)}
        onAddDomain={() => setAddingDomain(true)}
        onMoveBehind={setMovingBehind}
      />
      <div className="app-running-image">
        {running ? (
          <>
            <span className="app-running-label">
              <Trans>Image</Trans>
            </span>
            {builtParts ? (
              <span className="app-running-built" title={running}>
                <BuiltImageLabel parts={builtParts} />
              </span>
            ) : (
              <WholeImage image={running} />
            )}
            <CopyButton text={running} label={t`Copy the image`} />
          </>
        ) : rollingBack ? (
          <>
            <span className="app-running-label">
              <Trans>Image</Trans>
            </span>
            <span className="app-muted">
              {state.kind === "rollback-failed" ? (
                <Trans>Unknown, as putting it back failed</Trans>
              ) : state.kind === "waiting" ? (
                <Trans>Unknown until {away} reconnects</Trans>
              ) : (
                <Trans>Unknown until this is put back</Trans>
              )}
            </span>
          </>
        ) : (
          <span className="app-muted">
            <Trans>Nothing yet. It runs once the deploy finishes.</Trans>
          </span>
        )}
      </div>
      {addingPort ? <AddPortSheet service={service} onClose={() => setAddingPort(false)} /> : null}
      {addingDomain ? <AddDomainSheet service={service} onClose={() => setAddingDomain(false)} /> : null}
      {movingBehind ? (
        <AddDomainSheet service={service} start={movingBehind} onClose={() => setMovingBehind(undefined)} />
      ) : null}
    </Panel>
  );
}

/**
 * Where an app is reached from outside its server: its published ports today.
 * Domains belong here too, first, when routes land (#27), and the way to add
 * one sits beside the way to add a port.
 */
/** A domain whose line may break only after a dot or a slash, never inside a word of its name (#795). */
function atDots(where: string): ReactNode {
  const parts = where.split(/(?<=[./])/);
  return parts.map((part, i) => (
    // biome-ignore lint/suspicious/noArrayIndexKey: the parts of one name, in order, never move
    <Fragment key={i}>
      {part}
      {i < parts.length - 1 ? <wbr /> : null}
    </Fragment>
  ));
}

/**
 * A domain the app is reached at: open once it serves; until then, what the server
 * says of its certificate, which it keeps trying by itself.
 */
function DomainRow({
  domain,
  route,
  read,
  offer,
  onRemove,
  onMoveBehind,
  onAddDomain,
  onPrivate,
  onTraffic,
  open,
  redirectsHere = [],
  onStopRedirect,
}: {
  domain: Domain;
  route: DomainRoute;
  read: DomainRead;
  /** The other domains of its environment that redirect here, whole (ADR 0070). */
  redirectsHere?: readonly { domain: Domain; route: DomainRoute }[];
  onStopRedirect?: (at: { domain: Domain; route: DomainRoute }) => void;
  /** Whether its reader may plan here: removing it is off, with why, when not (ADR 0059). */
  offer: Offer;
  onRemove: () => void;
  onMoveBehind: () => void;
  onAddDomain: () => void;
  onPrivate: () => void;
  /** Opens the fleet domain's traffic path, when served from every server (#1049, E5). */
  onTraffic?: (() => void) | undefined;
  /** The ways into the app around this route, when it keeps strangers out. */
  open: readonly OpenWay[];
}) {
  const { t } = useLingui();
  const look = lookOf(domain, useControlPlaneNow(30_000));
  const silent = useSilent(domain, look);
  const where = routeWhere(domain, route);
  // Past how long a reading stands, its row stays, and says nothing of how it was.
  const said = read === "read";
  // A phone gives the name its own line and the actions one menu (#795).
  const phone = useMediaQuery(PHONE_QUERY);
  const watch = useWatchAddress({ url: visitorUrl(domain, route), where, serving: look.state === "serving" });
  return (
    <li
      className={cx(
        "app-reach-row",
        "app-reach-domain",
        said && look.state === "failed" && "is-failed",
        said && look.warning && "is-warning",
      )}
    >
      <Icon name="globe" size={16} />
      <div className="app-reach-main">
        <code className="app-reach-at">{atDots(where)}</code>
        <DomainFacts domain={domain} route={route} look={look} silent={silent} read={read} />
        {phone && said && watch.badge ? watch.badge : null}
        <PrivateFact domain={domain} route={route} open={open} />
        {redirectsHere.map((at) => {
          const from = routeWhere(at.domain, at.route);
          return (
            <span key={at.route.id} className="app-reach-redirect">
              <Icon name="arrow-right" size={12} />
              <span>
                <Trans>
                  <code>{from}</code> redirects here
                </Trans>
              </span>
              {onStopRedirect ? (
                <Button
                  variant="ghost"
                  size="sm"
                  icon="trash"
                  aria-label={t`Stop sending ${from} here`}
                  onClick={() => onStopRedirect(at)}
                  {...offer.off}
                />
              ) : null}
            </span>
          );
        })}
      </div>
      {phone ? (
        <ActionMenu
          className="app-reach-menu"
          label={t`Actions for ${where}`}
          actions={[
            ...(said && look.state === "serving"
              ? [{ id: "open", icon: "external" as const, label: t`Open ${where}`, href: visitorUrl(domain, route) }]
              : []),
            ...(onTraffic
              ? [{ id: "traffic", icon: "network" as const, label: t`Traffic path`, onSelect: onTraffic }]
              : []),
            ...(said && watch.watch ? [watch.watch] : []),
            {
              id: "private",
              icon: "lock",
              label: isPrivate(route) ? t`Who gets in` : t`Make it private`,
              off: offer.off.off,
              disabled: offer.off.disabled ?? false,
              onSelect: onPrivate,
            },
            {
              id: "remove",
              icon: "trash",
              label: t`Remove ${where}`,
              danger: true,
              off: offer.off.off,
              disabled: offer.off.disabled ?? false,
              onSelect: onRemove,
            },
          ]}
        />
      ) : (
        <div className="app-reach-acts">
          {onTraffic ? (
            <Button variant="ghost" size="sm" onClick={onTraffic}>
              <Trans>Traffic path</Trans>
            </Button>
          ) : null}
          {said ? <WatchAddressView state={watch} where={where} /> : null}
          {said && look.state === "serving" ? (
            <a
              className="app-reach-open"
              href={visitorUrl(domain, route)}
              target="_blank"
              rel="noreferrer"
              aria-label={t`Open ${where}`}
            >
              <Icon name="external" size={16} />
            </a>
          ) : null}
          <PrivateButton domain={domain} route={route} onOpen={onPrivate} off={offer.off} />
          <Button
            variant="ghost"
            size="sm"
            icon="trash"
            aria-label={t`Remove ${where}`}
            onClick={onRemove}
            {...offer.off}
          />
        </div>
      )}
      {phone && said ? watch.sheet : null}
      {said ? (
        <p className="app-domain-note">
          <DomainNote domain={domain} look={look} silent={silent} />
          {offer.allowed && isRateLimitedTestAddress(domain) ? (
            <>
              {" "}
              <button type="button" className="app-panel-link" onClick={onAddDomain}>
                <Trans>Add your own domain</Trans>
              </button>
            </>
          ) : mayBeBehind(look) ? (
            <>
              {" "}
              <button type="button" className="app-panel-link" onClick={onMoveBehind}>
                <Trans>It's behind a tunnel or a proxy</Trans>
              </button>
            </>
          ) : null}
        </p>
      ) : null}
    </li>
  );
}

function ReachedAt({
  app,
  service,
  onAddPort,
  onAddDomain,
  onMoveBehind,
}: {
  app: Container | undefined;
  service: ServiceInfo;
  onAddPort: () => void;
  onAddDomain: () => void;
  onMoveBehind: (start: MoveBehind) => void;
}) {
  const { t } = useLingui();
  const { servers, fleet } = useFleetView();
  const may = useMay();
  const mayAdd = may(ServiceService.method.addServicePort, { environment: environmentOf(service) });
  const mayPlan = may(ChangeService.method.proposeChange, { environment: environmentOf(service) });
  const { domains, read, isPending, failed, retrying, retry } = useAppDomains(service);
  const around = useQuery(
    DomainService.method.listDomains,
    { environment: environmentOf(service) },
    { enabled: domains.length > 0 },
  ).data?.domains;
  const sheet = useChangeSheet();
  // Who gets in to one of its routes (ADR 0087), read fresh from its domains while open.
  const [privateId, setPrivateId] = useState<string>();
  const [traffic, setTraffic] = useState<string>();
  const name = nameOf(service);
  const ports = app?.ports ?? [];
  // Couldn't read isn't none: it may well be reached at something this can't say.
  const unread = failed ? (
    <div className="app-reach-unread">
      <Callout
        tone="warning"
        title={t`Couldn't read this app's domains`}
        actions={
          <Button onClick={retry} loading={retrying}>
            <Trans>Try again</Trans>
          </Button>
        }
      >
        <Trans>It may be reached at more than this says. Nothing has changed.</Trans>
      </Callout>
    </div>
  ) : null;
  if (ports.length === 0 && domains.length === 0 && failed) return unread;
  if (ports.length === 0 && domains.length === 0) {
    return (
      <div className="app-reach-none">
        <Icon name="globe" size={16} />
        <div className="app-reach-none-text">
          {isPending ? (
            <Loading label={t`Reading this app's domains`}>
              <Skeleton width={280} />
            </Loading>
          ) : (
            <p>
              {(app?.networks.length ?? 0) > 0 ? (
                <Trans>Nothing outside the server reaches it yet. Other apps on its network do.</Trans>
              ) : (
                <Trans>Nothing outside the server reaches it yet.</Trans>
              )}
            </p>
          )}
          <div className="app-reach-actions">
            <Button icon="plus" onClick={onAddDomain} {...mayAdd.off}>
              <Trans>Add a domain</Trans>
            </Button>
            <Button icon="plus" onClick={onAddPort} {...mayAdd.off}>
              <Trans>Add a port</Trans>
            </Button>
          </div>
        </div>
      </div>
    );
  }
  const manyServers = service.deployments.length > 1;
  const rows = service.deployments.flatMap((d) => {
    const address = servers?.find((s) => s.id === d.serverId)?.address ?? d.serverName;
    return ports.map((port) => {
      const local = port.hostIp === "127.0.0.1" || port.hostIp === "::1";
      const host = port.hostIp && port.hostIp !== "0.0.0.0" && port.hostIp !== "::" ? port.hostIp : address;
      const at = `${host.includes(":") ? `[${host}]` : host}:${port.hostPort}`;
      const udp = port.protocol === Protocol.UDP;
      // The same port over TCP and over UDP are two rows at one address.
      return {
        key: `${d.serverId}:${at}/${udp ? "udp" : "tcp"}`,
        at,
        host,
        local,
        target: port.containerPort,
        udp,
        server: manyServers ? d.serverName : undefined,
      };
    });
  });
  const routes = domains.flatMap((domain) =>
    domain.routes.filter((route) => route.service === name).map((route) => ({ domain, route })),
  );
  const privateAt = routes.find((at) => at.route.id === privateId);
  // A whole domain of its environment that redirects to one of its own (ADR 0070). The
  // app's own list holds only domains with a route to it, so its environment's is read.
  const redirectsTo = (target: Domain) =>
    (around ?? []).flatMap((domain) =>
      domain.routes
        .filter((route) => {
          if (route.path !== "" || !route.redirect) return false;
          try {
            return new URL(route.redirect.to).hostname === target.name;
          } catch {
            return false;
          }
        })
        .map((route) => ({ domain, route })),
    );
  const remove = (where: string, route: string) =>
    sheet.open({
      kind: "propose",
      summary: t`Remove ${where} from ${name}`,
      edits: [{ resource: { kind: "route", scope: environmentOf(service), name: route }, delete: true }],
    });
  return (
    <>
      {unread}
      {privateAt ? (
        <PrivateSheet
          domain={privateAt.domain}
          route={privateAt.route}
          onClose={() => setPrivateId(undefined)}
          service={service}
          all={domains}
          onOther={setPrivateId}
        />
      ) : null}
      {traffic ? <TrafficPathSheet domain={traffic} onClose={() => setTraffic(undefined)} /> : null}
      <ul className="app-reach">
        {routes.map(({ domain, route }) => (
          <DomainRow
            key={route.id}
            domain={domain}
            route={route}
            read={read}
            offer={mayPlan}
            onRemove={() => remove(routeWhere(domain, route), route.name)}
            onAddDomain={onAddDomain}
            onMoveBehind={() => onMoveBehind(moveBehindOf(domain, route))}
            onPrivate={() => setPrivateId(route.id)}
            onTraffic={fleet && domain.fleet ? () => setTraffic(domain.name) : undefined}
            open={openWaysOf(domain, route, service, domains)}
            redirectsHere={route.path === "" ? redirectsTo(domain) : []}
            onStopRedirect={(at) => {
              const from = routeWhere(at.domain, at.route);
              const to = routeWhere(domain, route);
              sheet.open({
                kind: "propose",
                summary: t`Stop sending ${from} to ${to}`,
                edits: [
                  { resource: { kind: "route", scope: environmentOf(service), name: at.route.name }, delete: true },
                ],
              });
            }}
          />
        ))}
        {rows.map((row) => {
          const { target, at } = row;
          return (
            <li key={row.key} className="app-reach-row">
              <Icon name="globe" size={16} />
              <span className="app-reach-where">
                <code className="app-reach-at">{row.at}</code>
                {row.local ? null : <PrivateTag address={row.host} />}
              </span>
              <span className="app-reach-to">
                {row.udp ? <Trans>port {target}, UDP</Trans> : <Trans>port {target}</Trans>}
                {row.server ? (
                  <span>
                    {" · "}
                    <Trans>
                      on <code>{row.server}</code>
                    </Trans>
                  </span>
                ) : null}
                {row.local ? <span> · {t`only on the server`}</span> : null}
              </span>
              {row.local || row.udp ? null : (
                <a
                  className="app-reach-open"
                  href={`http://${row.at}`}
                  target="_blank"
                  rel="noreferrer"
                  aria-label={t`Open ${at}`}
                >
                  <Icon name="external" size={16} />
                </a>
              )}
            </li>
          );
        })}
      </ul>
    </>
  );
}

/** How many of a service's health events its page shows. The server has told of each at most once in 5 minutes. */
const RECENT_HEALTH = 5;

/**
 * How it has run lately, as the timeline tells of it. A flapping app is one line every
 * few minutes that says how many times it changed. It says nothing while nothing has
 * gone wrong, and a page reads the same in that case as in one whose read failed, as
 * what runs now is said above.
 */
function RecentHealth() {
  const { t } = useLingui();
  const { service } = useApp();
  const words = useHealthEventWords();
  const describe = useDescribe();
  const time = useTimeWords();
  const events = useQuery(
    EventService.method.listEvents,
    { kinds: [EventKind.HEALTH], resourceId: service.id, pageSize: RECENT_HEALTH },
    { refetchInterval: 30_000 },
  );
  const list = events.data?.events ?? [];
  const newest = list[0]?.time;
  const now = useAgoNow(newest ? timestampDate(newest) : undefined);
  if (list.length === 0) return null;
  const items: TimelineEvent[] = list.map((event) => {
    const when = happenedAt(event);
    const look = words.look(event);
    return {
      id: event.id,
      kind: "config",
      icon: "activity",
      ...(look ? { status: look.status, statusLabel: look.word } : {}),
      title: describe(event, new Map()).title,
      meta: words.detail(event),
      time: time.ago(when, now),
      datetime: when.toISOString(),
    };
  });
  return (
    <Panel
      title={t`Recent health`}
      actions={
        <Link to="/activity" search={{ kind: "health", resource: service.id }} className="app-panel-link">
          <Trans>All of it</Trans>
        </Link>
      }
    >
      <Timeline className="app-timeline" events={items} />
    </Panel>
  );
}

/** The latest deployments, each with who did it, and a way back from the one that is live. */
function RecentDeployments() {
  const { t } = useLingui();
  const { service, state } = useApp();
  const name = nameOf(service);
  const time = useTimeWords();
  const now = useAgoNow(deployedAt(service));
  const sheet = useChangeSheet();
  const transport = useTransport();
  const lookOf = useRevisionLook();
  const revisionTitle = useRevisionTitle();
  const who = useWhoWords();
  const { revisions, isPending, error, refetch, isFetching } = useRevisions(service.id);
  const moving = isMoving(state);
  const shown = (revisions ?? []).slice(0, RECENT);
  // The newest revision that would run, and that differs from what runs now.
  // A timeline's undo has no off state, so it isn't drawn for someone who may not roll back (ADR 0059).
  const mayRollBack = useMay()(ServiceService.method.rollBackService, { environment: environmentOf(service) }).allowed;
  const back = !mayRollBack
    ? undefined
    : (revisions ?? [])
        .slice(1)
        .find((r) => canRollBackTo(r, state.kind === "failed" || state.kind === "rollback-failed"));
  const backTo = back ? revisionName(back.number) : "";
  const events: TimelineEvent[] = shown.map((rev, i) => {
    const change = rev.change;
    const when = rev.createTime ? timestampDate(rev.createTime) : new Date(0);
    const failed = change?.state === ChangeState.FAILED;
    const look = lookOf(rev, service.revision, state);
    return {
      id: rev.number.toString(),
      kind: change?.reverts || rev.rolledBackTo > 0n ? "rollback" : "deploy",
      ...(failed ? { tone: "critical" as const } : {}),
      // The state shows where it says something: on the one that is live, and on what didn't work.
      ...((i === 0 || failed) && look.status ? { status: look.status, statusLabel: look.word } : {}),
      title: revisionTitle(rev, revisions ?? []).node,
      revision: revisionName(rev.number),
      actor: who.name(change),
      time: time.ago(when, now),
      datetime: when.toISOString(),
      // Nothing goes back while it is still moving. After a failure, going back
      // is how someone recovers.
      undoable: i === 0 && back !== undefined && !moving,
      undoLabel: t`Roll back to ${backTo}`,
    };
  });
  return (
    <Panel
      title={t`Recent deployments`}
      actions={
        <Link to="/apps/$serviceId/deployments" params={{ serviceId: service.id }} className="app-panel-link">
          <Trans>All deployments</Trans>
        </Link>
      }
    >
      {error && !revisions ? (
        <ReadFailed
          error={error}
          title={t`Can't load the deployments`}
          actions={
            <Button onClick={() => void refetch()} loading={isFetching}>
              <Trans>Try again</Trans>
            </Button>
          }
        />
      ) : isPending ? (
        // As many rows as are coming, so nothing under them moves.
        <Loading label={t`Loading deployments`}>
          <SkeletonRows rows={Math.max(1, Math.min(Number(service.revision), RECENT))} lead="icon" dense />
        </Loading>
      ) : (
        <Timeline
          className="app-timeline"
          events={events}
          onUndo={() => {
            if (!back) return;
            const target = revisionName(back.number);
            sheet.open({
              kind: "plan",
              make: () =>
                createClient(ServiceService, transport).rollBackService({
                  id: service.id,
                  revision: back.number,
                  summary: t`Roll back ${name} to ${target}`,
                }),
            });
          }}
        />
      )}
    </Panel>
  );
}

/**
 * What checks the app and what its check last said, in a panel of its own as
 * App-Overview has it, with how many of its servers pass. Healthy only ever
 * means a check passed, so with no check there's no badge.
 */
function HealthCheckPanel() {
  const { t } = useLingui();
  const { service, state, health } = useApp();
  const stopped = stoppedByRevision(service, state);
  const words = useHealthWords();
  const time = useTimeWords();
  const now = useControlPlaneNow(15_000);
  const mayPlan = useMay()(ChangeService.method.proposeChange, { environment: environmentOf(service) }).allowed;
  const app = appOf(service);
  const check = app?.healthcheck;
  const image = useImageConfig(service, app?.image ?? "");
  const resolved = resolveHealthCheck(check, health, image);
  const read = health.read === "read";
  // Whether anything checks it: what its spec sets, or what the image/servers say it has.
  const hasCheck =
    resolved.kind === "http" ||
    resolved.kind === "tcp" ||
    resolved.kind === "command" ||
    resolved.kind === "image" ||
    health.check === HealthCheckKind.HTTP ||
    health.check === HealthCheckKind.TCP;
  // Every server it's placed on counts, whether or not it has answered.
  const placed = [
    ...new Set([...service.deployments.map((d) => d.serverId), ...health.servers.map((s) => s.serverId)]),
  ];
  const byId = new Map(health.servers.map((s) => [s.serverId, s] as const));
  let passing = 0;
  let failing = 0;
  let unread = 0;
  for (const id of placed) {
    const server = byId.get(id);
    // What can't be heard from passes nothing, however it last read.
    if (!read || !server || server.stale || server.kind === "unknown") unread += 1;
    else if (server.kind === "healthy") passing += 1;
    else if (server.kind === "unhealthy") failing += 1;
  }
  const total = placed.length;
  const several = total > 1;
  // The badge goes by how each server reads, as the head does, never by a single
  // check's result: a check can fail below its retries and the app still read healthy.
  let badge: ReactNode = null;
  if (hasCheck && stopped) {
    badge = <StatusBadge status="stopped" label={t`Paused`} labelIsState />;
  } else if (hasCheck && unread > 0) {
    badge = (
      <StatusBadge status="unknown" label={several ? t`${passing} of ${total} passing` : t`Unknown`} labelIsState />
    );
  } else if (hasCheck && failing > 0) {
    badge = (
      <StatusBadge
        status="degraded"
        label={several ? t`${failing} of ${total} failing` : t({ message: "Failing", context: "health check" })}
        labelIsState
      />
    );
  } else if (hasCheck && passing > 0) {
    badge = (
      <StatusBadge
        status={passing === total ? "healthy" : health.status}
        label={several ? t`${passing} of ${total} passing` : t`Passing`}
        labelIsState
      />
    );
  }
  // What to say it said: the newest failing server's, or else the newest of any,
  // and during a rollout what the latest revision's container said.
  const heard = read && !stopped ? health.servers : [];
  const at = (s: RunsOnServer) => (s.newest ?? s).last?.at?.getTime() ?? 0;
  const failingFirst = heard.filter((s) => s.kind === "unhealthy").sort((a, b) => at(b) - at(a));
  const chosen = failingFirst[0] ?? [...heard].sort((a, b) => at(b) - at(a))[0];
  const about = chosen?.newest ? { ...chosen, kind: chosen.newest.kind, last: chosen.newest.last } : chosen;
  const waiting =
    hasCheck &&
    heard.length > 0 &&
    heard.every((s) => !(s.newest ?? s).last && (s.kind === "healthy" || s.kind === "starting"));
  const said = !about || !hasCheck ? "" : waiting ? t`Waiting for its first result.` : words.says(about, now);
  // Where a check is set: Settings, at its section.
  const setCheck = (label: string) =>
    mayPlan ? (
      <>
        {" · "}
        <Link to="/apps/$serviceId/settings" params={{ serviceId: service.id }} hash="health">
          {label}
        </Link>
      </>
    ) : null;
  if (resolved.kind === "none") {
    return (
      <Panel title={t`Health check`} actions={badge}>
        <p className="app-health-none">
          <span className="app-muted">{t`No health check`}</span>
          {setCheck(t`Add one`)}
        </p>
      </Panel>
    );
  }
  return (
    <Panel title={t`Health check`} actions={badge}>
      <dl className="app-facts">
        <dt>{t`Checks`}</dt>
        <dd className="app-health-check">
          {resolved.kind === "http" ? (
            <span>
              <code>GET {resolved.path}</code> <Trans>on port {resolved.port}</Trans>
            </span>
          ) : resolved.kind === "tcp" ? (
            <span>
              <Trans>A connection to port {resolved.port}</Trans>
            </span>
          ) : resolved.kind === "off" ? (
            <span>
              <span className="app-muted">{t`Turned off`}</span>
              {setCheck(t`Turn it on`)}
            </span>
          ) : resolved.kind === "command" ? (
            <code>{resolved.command}</code>
          ) : resolved.kind === "image" ? (
            resolved.test ? (
              <span>
                <Trans>
                  The image's own: <code>{resolved.test}</code>
                </Trans>
              </span>
            ) : (
              <span>
                <Trans>The image's own</Trans>
              </span>
            )
          ) : (
            <span>
              <span className="app-muted">{t`The image's own, if it has one`}</span>
              {setCheck(t`Set one`)}
            </span>
          )}
        </dd>
        {said ? (
          <>
            <dt>{t`It said`}</dt>
            <dd className="app-check-said">
              <span>{said}</span>
              {about?.last?.at && !waiting ? (
                <span className="app-muted">
                  {several && about ? `${about.serverName} · ` : ""}
                  {time.ago(about.last.at, now)}
                </span>
              ) : null}
            </dd>
          </>
        ) : null}
      </dl>
    </Panel>
  );
}

/**
 * What an app from a folder runs on (ADR 0058): its language's version and build, with
 * a newer build to update to, the folder, and how it installs, starts and listens.
 */
function RuntimeFacts() {
  const { t } = useLingui();
  const { service } = useApp();
  const runtimes = useRuntimes().data;
  const [changing, setChanging] = useState(false);
  const runtime = runtimeOf(service);
  if (!runtime) return null;
  const offered = knownVersion(runtime.language, runtime.version, runtimes);
  const retired = offered?.retired === true;
  const newer = newerBuild(service, runtimes);
  const server = service.deployments[0]?.serverId ?? "";
  const release = newer ? "" : (offered?.release ?? "");
  return (
    <>
      <dt>{t`Runtime`}</dt>
      <dd className="app-runtime">
        <span>
          {runtimeWords(runtime, runtimes)}
          {release ? <span className="app-muted"> · {release}</span> : null}
        </span>
        {retired ? (
          <span className="app-runtime-older">
            <span className="app-muted">
              <Trans>Dockwell no longer offers this version, so no new app runs on it</Trans>
            </span>
            <Button size="sm" onClick={() => setChanging(true)}>
              <Trans>Change version</Trans>
            </Button>
          </span>
        ) : null}
        {newer ? (
          <span className="app-runtime-older">
            <span className="app-muted">
              <Trans>An older build of {runtime.version}</Trans>
            </span>
            <Button size="sm" onClick={() => setChanging(true)}>
              <Trans>Update to {newer.release}</Trans>
            </Button>
          </span>
        ) : null}
        {changing ? <RuntimeSheet service={service} onClose={() => setChanging(false)} /> : null}
      </dd>
      <dt>{t`Folder`}</dt>
      <dd className="app-runtime-folder">
        <code>{runtime.folder}</code>
        {server ? (
          <Link to="/servers/$serverId/files" params={{ serverId: server }} search={{ path: runtime.folder }}>
            <Trans>Open in Files</Trans>
          </Link>
        ) : null}
      </dd>
      <dt>{t`Installs with`}</dt>
      <dd>
        {runtime.install.trim() === "-" ? (
          <span className="app-muted">{t`Nothing`}</span>
        ) : (
          <code>{runtime.install || offered?.install}</code>
        )}
      </dd>
      <dt>{t`Starts with`}</dt>
      <dd>
        <code>{runtime.start || offered?.start}</code>
      </dd>
      <dt>{t`Port`}</dt>
      <dd>
        <code>{runtime.port}</code>
      </dd>
      <dd className="app-runtime-note">
        <Trans>Each start installs again, so what you change in its folder runs once you restart it.</Trans>
      </dd>
    </>
  );
}

/** How it is set up, as far as that isn't the image's own. */
function ConfigurationPanel() {
  const { t } = useLingui();
  const { service } = useApp();
  const words = useAppWords();
  const [exporting, setExporting] = useState(false);
  const app = appOf(service);
  const runtime = runtimeOf(service);
  // What its runtime gives it is said with the runtime, not counted as the app's.
  const values = valuesOf(service, new Set(runtimeEnv(service).keys())).filter((v) => v.kind !== "runtime");
  const secrets = values.filter((v) => v.kind === "secret").length;
  const plain = values.length - secrets;
  const networks = app?.networks ?? [];
  return (
    <Panel
      title={t`Configuration`}
      actions={
        <button type="button" className="app-panel-link" onClick={() => setExporting(true)}>
          <Trans>Export as Compose</Trans>
        </button>
      }
    >
      <dl className="app-facts">
        {runtime ? (
          <RuntimeFacts />
        ) : (
          <>
            <dt>{t`Command`}</dt>
            <dd>
              {app?.command.length ? (
                <code>{app.command.join(" ")}</code>
              ) : (
                <span className="app-muted">{t`The image's own`}</span>
              )}
            </dd>
          </>
        )}
        {!runtime && app?.entrypoint.length ? (
          <>
            <dt>{t`Entrypoint`}</dt>
            <dd>
              <code>{app.entrypoint.join(" ")}</code>
            </dd>
          </>
        ) : null}
        {app?.user ? (
          <>
            <dt>{t`User`}</dt>
            <dd>
              <code>{app.user}</code>
            </dd>
          </>
        ) : null}
        {!runtime && app?.workingDir ? (
          <>
            <dt>{t`Directory`}</dt>
            <dd>
              <code>{app.workingDir}</code>
            </dd>
          </>
        ) : null}
        <dt>{t`Restarts`}</dt>
        <dd>{words.restart(app?.restart ?? 0)}</dd>
        <dt>{t`Environment`}</dt>
        <dd>
          {values.length > 0 ? (
            <Link to="/apps/$serviceId/environment" params={{ serviceId: service.id }}>
              {envCountWords(plain, secrets)}
            </Link>
          ) : (
            <span className="app-muted">{t`None set`}</span>
          )}
          {/* A database password that's one of its own names, as a template's can be: a state,
              with no action until changing a database's password is Dockwell's (ADR 0096). */}
          {service.guessablePassword ? (
            <div className="app-guessable">
              <StatusBadge
                status="degraded"
                label={
                  service.guessable === GuessableSecret.KEY
                    ? t`Its key is guessable`
                    : service.guessable === GuessableSecret.PASSWORD
                      ? t`Its password is guessable`
                      : t`Its database password is guessable`
                }
                labelIsState
              />
            </div>
          ) : null}
        </dd>
        {networks.length > 0 ? (
          <>
            <dt>{t`Networks`}</dt>
            <dd className="app-tags">
              {networks.map((network) => (
                <code key={network}>{network}</code>
              ))}
            </dd>
          </>
        ) : null}
      </dl>
      {exporting ? (
        <ExportSheet
          environment={environmentOf(service)}
          service={nameOf(service)}
          onClose={() => setExporting(false)}
        />
      ) : null}
    </Panel>
  );
}

/** What it keeps, and anything of the server's it reaches. */
function VolumesPanel({ app }: { app: Container | undefined }) {
  const { t } = useLingui();
  const { service } = useApp();
  const mounts = app?.mounts ?? [];
  const volumeIds = useVolumeIds(service.resource?.scope);
  if (mounts.length === 0) return null;
  return (
    <Panel title={t`Volumes`} flush>
      <ul className="app-mounts">
        {mounts.map((mount) => (
          <MountRow
            key={mount.target}
            mount={mount}
            volumeId={mount.source.case === "volume" ? volumeIds.get(mount.source.value) : undefined}
          />
        ))}
      </ul>
    </Panel>
  );
}

/** The volumes of an environment by name, to open each one's page. */
function useVolumeIds(environment: string | undefined): ReadonlyMap<string, string> {
  const volumes = useQuery(ResourceService.method.listResources, { kind: "volume" }).data?.resources;
  return useMemo(
    () =>
      new Map(
        (volumes ?? [])
          .filter((v) => v.resource?.scope === environment)
          .map((v) => [v.resource?.name ?? "", v.id] as const),
      ),
    [volumes, environment],
  );
}

function MountRow({ mount, volumeId }: { mount: Mount; volumeId: string | undefined }) {
  const { t } = useLingui();
  const isPath = mount.source.case === "hostPath";
  if (mount.source.case === "file" || mount.source.case === "secretFile") {
    const secret = mount.source.case === "secretFile" ? mount.source.value : undefined;
    return (
      <li className="app-mount">
        <span className="app-mount-source">
          <Icon name="file" size={14} />
          <span>{secret ? t`Secret file from a connection` : t`A file Dockwell writes`}</span>
        </span>
        <span className="app-mount-target">
          <Icon name="arrow-right" size={12} />
          <code>{mount.target}</code>
        </span>
        {secret ? (
          <span className="app-mount-tags">
            <Tag words>{t`Read-only`}</Tag>
            {secret.environmentName ? <code>{secret.environmentName}</code> : null}
          </span>
        ) : null}
      </li>
    );
  }
  return (
    <li className="app-mount">
      <span className="app-mount-source">
        <Icon name={isPath ? "server" : "archive"} size={14} />
        <code>
          {/* A volume of its environment opens its own page (#566). */}
          {!isPath && volumeId ? (
            <RefLink kind="volume" id={volumeId} look="plain">
              {mount.source.value}
            </RefLink>
          ) : (
            mount.source.value
          )}
        </code>
      </span>
      <span className="app-mount-target">
        <Icon name="arrow-right" size={12} />
        <code>{mount.target}</code>
      </span>
      <span className="app-mount-tags">
        {isPath ? (
          <Tag words>{isDockerSocket(mount.source.value ?? "") ? t`Docker's socket` : t`Server path`}</Tag>
        ) : null}
        {mount.readOnly ? <Tag words>{t`Read-only`}</Tag> : null}
      </span>
    </li>
  );
}

/** The others of its stack, each a link and a state. */
function RunsWithPanel() {
  const { t } = useLingui();
  const { service, services } = useApp();
  const places = usePlaces();
  const health = useHealth();
  const others = companions(service, services, places.place);
  if (others.length === 0) return null;
  return (
    <Panel title={t`Runs with`} flush>
      <ul className="app-companions">
        {others.map((other) => {
          return (
            <li key={other.id}>
              <Link to="/apps/$serviceId" params={{ serviceId: other.id }} className="app-companion">
                <span className="app-companion-text">
                  <span className="app-companion-name">{nameOf(other)}</span>
                  <WhatRuns service={other} className="app-companion-image" />
                </span>
                <HealthBadge health={health.of(other)} />
              </Link>
            </li>
          );
        })}
      </ul>
    </Panel>
  );
}

/** A panel's link that acts, which stays where it is, off, with why, for someone who may not (ADR 0059). */
function PanelLink({ offer, onClick, children }: { offer: Offer; onClick: () => void; children: ReactNode }) {
  const off = useOff(offer.reason || undefined);
  return (
    <button type="button" className="app-panel-link" onClick={onClick} disabled={offer.off.disabled} {...off.props}>
      <span>{children}</span>
      {off.why}
    </button>
  );
}

/**
 * A server a state is about, as a link to its page, which says what puts it
 * right and, where only a shell can, the command to run there (#451).
 */
function ServerLink({ id, name }: { id: string; name: string }) {
  const { t } = useLingui();
  return (
    <RouterButtonLink
      to="/servers/$serverId"
      params={{ serverId: id }}
      icon="server"
      className="app-server-link"
      title={t`Open ${name}`}
    >
      {t`Open ${name}`}
    </RouterButtonLink>
  );
}

/** The servers a state names, by name, as links: two at most, as the rest are a click from the first. */
function ServerLinks({ names }: { names: readonly string[] }) {
  const { service } = useApp();
  const found = names.flatMap((name) => {
    const id = service.deployments.find((d) => d.serverName === name)?.serverId;
    return id ? [{ id, name }] : [];
  });
  return (
    <>
      {found.slice(0, 2).map(({ id, name }) => (
        <ServerLink key={id} id={id} name={name} />
      ))}
    </>
  );
}
