// SPDX-License-Identifier: AGPL-3.0-only

import { timestampMs } from "@bufbuild/protobuf/wkt";
import {
  type BackupFirst,
  BackupMethod,
  Connection,
  DockerContainerAction,
  DockerDaemonAction,
  DockerImageOutcome,
  DockerReceiptState,
  HostAccessKind,
  type HostAgentUpgrade,
  type Intent,
  type PackageInstall,
  type Plan,
  type PlanRollout,
  type PlanStep,
  PlanWarning,
  type RestorePlan,
  type ServerPlan,
  type StepProgress,
  StepState,
} from "@dockwell/api";
import { Icon, StatusBadge, Tag } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Fragment } from "react";
import { useTimeWords } from "../../lib/time";
import { splitVersion } from "../../lib/versions";
import { DockerCleanupReceipts } from "../docker/DockerCleanupReceipts";
import { useLifecycleVerbs } from "../docker/DockerLifecycle";
import { useServerState } from "../servers/serverState";
import { useControlPlaneNow, useSharedFleetView } from "../servers/useFleet";
import { DockerArchiveStep } from "./DockerArchiveStep";
import { DockerBuildStep } from "./DockerBuildStep";
import { DockerPushStep } from "./DockerPushStep";
import { DockerStops } from "./DockerStops";
import {
  AvailabilityActions,
  DockerFailureLinks,
  DockerPromotions,
  DockerUpgradeDetails,
  dockerNoteText,
} from "./DockerUpgradeDetails";
import { MachineWords } from "./FailureNotice";
import { PanelLine, PanelPlan } from "./PanelPlan";
import { ProviderMeta, useProviderLine, writesAt } from "./ProviderSteps";
import {
  intentOf,
  isFleet,
  keepsData,
  longestDowntime,
  longestUntilHealthy,
  progressOf,
  type StepGroup,
  stepGroups,
  waveProgress,
} from "./plan";
import { RebootPlan } from "./RebootPlan";
/** How a step's verb reads, from how it is going. */
import { SshKeyDetails, SshProofs } from "./SshKeyDetails";
import { UnitLine, UnitPlan } from "./UnitPlan";
import { type ChangeWords, reachLines, type Tense, tunnelledRoutes, useChangeWords } from "./words";

function tenseOf(state: StepState | undefined): Tense {
  switch (state) {
    case StepState.RUNNING:
      return "doing";
    case StepState.DONE:
      return "done";
    case StepState.FAILED:
      return "failed";
  }
  return "plan";
}

/**
 * A plan's steps, with how each is going once the change applies. A fleet's
 * come server by server; one server's are a plain list, with nothing to tell
 * apart. A change that rolls out has them wave by wave (ADR 0094), each wave
 * with how it stands, after what the rollout does between them.
 */
export function PlanSteps({
  plan,
  progress,
  changeId = "",
}: {
  plan: Plan | undefined;
  progress: readonly StepProgress[];
  changeId?: string;
}) {
  const { t, i18n } = useLingui();
  const words = useChangeWords();
  const fleet = isFleet(plan);
  const groups = stepGroups(plan);
  if (groups.length === 0) return null;
  const rollout = plan?.rollout;
  const tunnelled = tunnelledRoutes(plan);
  return (
    <section className="plan-section" aria-label={fleet ? t`Steps by server` : t`Steps`}>
      {fleet ? (
        <h3 className="dw-text-label plan-heading">
          {rollout ? <Trans>Steps by wave</Trans> : <Trans>Steps by server</Trans>}
        </h3>
      ) : null}
      {plan?.resources.some((r) => r.sshKeys) ? <SshProofs plan={plan} progress={progress} id={changeId} /> : null}
      {rollout ? <RolloutLine rollout={rollout} docker={!!plan?.waveRules} /> : null}
      {rollout?.waves
        .flatMap((w) => (w.heldNotes.length ? w.heldNotes.map((n) => dockerNoteText(n, i18n)) : w.held))
        .map((line) => (
          <p key={line} className="plan-rollout">
            {line}
          </p>
        ))}
      {plan?.waveRules && progress.length === 0 ? <DockerPromotions plan={plan} /> : null}
      {groups.map((group) => (
        <div key={group.key} className="plan-group">
          {group.key === "drain" ? (
            <h4 className="dw-text-label plan-heading">
              <Trans>Move replicas off first</Trans>
            </h4>
          ) : null}
          {group.wave !== undefined ? <WaveHead group={group} progress={progress} /> : null}
          {group.servers.map((server) => (
            <ServerSteps
              key={server.serverId}
              server={server}
              plan={plan}
              progress={progress}
              changeId={changeId}
              words={words}
              fleet={fleet}
              intent={intentOf(plan)}
              noUndo={plan?.removes !== undefined}
              groupedLogs={plan?.notes.some((note) => note.reason === "compose_keeps_data") ?? false}
              tunnelled={tunnelled}
            />
          ))}
        </div>
      ))}
    </section>
  );
}

/** What a rollout does between its waves, and when it stops, in a line. */
function RolloutLine({ rollout, docker }: { rollout: PlanRollout; docker: boolean }) {
  const { t } = useLingui();
  const time = useTimeWords();
  const count = rollout.waves.length;
  const waves = plural(count, { one: "# wave", other: "# waves" });
  const pauseMs = rollout.pause ? Number(rollout.pause.seconds) * 1000 + rollout.pause.nanos / 1e6 : 0;
  const pause = time.span(pauseMs);
  const parts = [
    pauseMs > 0 ? t`${waves}, ${pause} apart` : t`${waves}, one after another`,
    docker && count > 1 && rollout.waves.every((w) => w.serverIds.length === 1) ? t`one server per wave` : "",
    rollout.keepGoing
      ? t`a step that fails doesn't stop the rest, and the change fails at the end`
      : t`the first step that fails stops the change, and no server after it is touched`,
  ];
  return <p className="plan-rollout">{parts.filter(Boolean).join(" · ")}</p>;
}

/** A wave's heading: which wave, its servers, and, as the change applies, how it stands. */
function WaveHead({ group, progress }: { group: StepGroup; progress: readonly StepProgress[] }) {
  const { t } = useLingui();
  const wave = group.wave ?? 0;
  const singleDocker = group.servers.length === 1 && group.servers[0]?.steps[0]?.dockerUpgrade;
  const live = progress.length > 0 ? waveProgress(group, progress) : undefined;
  const servers =
    group.servers.length === 1
      ? (group.servers[0]?.serverName ?? "")
      : plural(group.servers.length, { one: "# server", other: "# servers" });
  const { done = 0, total = 0 } = live ?? {};
  const said = live
    ? {
        waiting: t`Waiting`,
        running: t`${done} of ${total} done`,
        done: t`Done`,
        failed: t`Failed`,
        skipped: t`Not run`,
      }[live.state]
    : "";
  const status = live
    ? ({ waiting: "stopped", running: "deploying", done: "healthy", failed: "down", skipped: "unknown" } as const)[
        live.state
      ]
    : undefined;
  return (
    <div className={`plan-wave-head${live ? ` is-${live.state}` : ""}`}>
      <span className="plan-wave-name">{t`Wave ${wave}`}</span>
      {singleDocker ? null : <span className="plan-wave-servers">{servers}</span>}
      {live && status && !(singleDocker && live.state === "waiting") ? (
        <StatusBadge status={status} label={said} />
      ) : null}
      {live && total > 0 ? (
        <span className="plan-wave-bar" aria-hidden="true">
          <span style={{ width: `${Math.round((done / total) * 100)}%` }} />
        </span>
      ) : null}
    </div>
  );
}

function ServerSteps({
  plan,
  server,
  progress,
  changeId,
  words,
  fleet,
  intent,
  noUndo,
  groupedLogs,
  tunnelled,
}: {
  plan: Plan | undefined;
  server: ServerPlan;
  progress: readonly StepProgress[];
  changeId: string;
  words: ChangeWords;
  fleet: boolean;
  intent: Intent | undefined;
  /** The change has no undo, as a removal hasn't (ADR 0090). */
  noUndo: boolean;
  groupedLogs: boolean;
  /** The routes the plan publishes through a tunnel at Cloudflare, by ID. */
  tunnelled: Set<string>;
}) {
  const { t } = useLingui();
  const time = useTimeWords();
  const fleetServers = useSharedFleetView()?.servers;
  const stateOf = useServerState();
  const awayWord = (id: string) => {
    const known = fleetServers?.find((s) => s.id === id);
    return known && known.connection === Connection.PENDING ? stateOf(known).word : t`Down`;
  };
  const failure = progress.find(
    (s) =>
      s.serverId === server.serverId &&
      s.state === StepState.FAILED &&
      server.steps.some((step) => step.resourceId === s.resourceId),
  );
  const down = longestDowntime([server]);
  const span = time.span(down);
  const healthy = longestUntilHealthy([server]);
  const bound = time.bound(healthy);
  return (
    <div className="plan-server">
      {fleet ? (
        <div className="plan-server-head">
          <Icon name="server" size={14} />
          <code className="plan-server-name">{server.serverName}</code>
          {/* Down, or waiting for its agent, in the word every fleet screen has for it (#1049). */}
          {server.offline ? <Tag>{awayWord(server.serverId)}</Tag> : null}
          {server.removed ? <Tag>{t`Removed`}</Tag> : null}
          <span className="plan-server-meta">
            {server.removed ? (
              <Trans>No steps: it left the fleet</Trans>
            ) : server.steps.some(
                (s) =>
                  s.dockerUpgrade?.transaction?.keepsRunning === false ||
                  s.unit?.dockerRestarts ||
                  (s.install?.dockerRestarts && !s.install.keepsRunning),
              ) ? (
              <Trans>Docker restarts</Trans>
            ) : server.steps.some((s) => s.reboot) ? (
              <Trans>Server reboots</Trans>
            ) : down > 0 && healthy > down ? (
              <Trans>
                About {span} down, and up to {bound} until healthy
              </Trans>
            ) : down > 0 ? (
              <Trans>About {span} down</Trans>
            ) : (
              <Trans>No downtime</Trans>
            )}
          </span>
        </div>
      ) : null}
      {plan?.waveRules && failure ? <DockerFailureLinks plan={plan} failure={failure} /> : null}
      {server.steps.length > 0 ? (
        <ol className="plan-steps">
          {server.steps.map((step) => (
            <StepRow
              key={step.resourceId}
              step={step}
              server={server.serverName}
              serverId={server.serverId}
              changeId={changeId}
              live={progressOf(progress, server.serverId, step.resourceId)}
              words={words}
              fleet={fleet}
              intent={intent?.resourceId === step.resourceId ? intent : undefined}
              noUndo={noUndo}
              groupedLogs={groupedLogs}
              tunnelled={tunnelled.has(step.resourceId)}
            />
          ))}
        </ol>
      ) : null}
    </div>
  );
}

function StepRow({
  step,
  server,
  serverId,
  changeId,
  live,
  words,
  fleet,
  intent,
  noUndo,
  groupedLogs,
  tunnelled,
}: {
  step: PlanStep;
  server: string;
  serverId: string;
  changeId: string;
  live: StepProgress | undefined;
  words: ChangeWords;
  fleet: boolean;
  /** What the change is for, when this step is what does it. */
  intent: Intent | undefined;
  noUndo: boolean;
  groupedLogs: boolean;
  /** Whether the plan publishes this route through a tunnel at Cloudflare. */
  tunnelled: boolean;
}) {
  const { t, i18n } = useLingui();
  const time = useTimeWords();
  const providerLine = useProviderLine();
  if (step.dockerDaemon?.impact) {
    const impact = step.dockerDaemon.impact;
    const willRestart = impact.action === DockerDaemonAction.RESTART;
    const recoveryRestart = impact.recoveryAction === DockerDaemonAction.RESTART;
    const status = live ? words.step(live.state) : undefined;
    return (
      <li className="plan-step">
        <span className="plan-step-what">
          {status ? <StatusBadge label={status.word} status={status.status} /> : null}
          <span className="plan-step-line">
            {willRestart
              ? t`Restart Docker on ${server}`
              : impact.action === DockerDaemonAction.RELOAD
                ? t`Reload Docker on ${server}`
                : t`Save Docker settings on ${server}`}
          </span>
        </span>
        {willRestart && impact.liveRestore ? (
          <span>
            <Trans>
              Live restore is on. Running standalone containers are expected to keep running. Docker commands and log
              streams pause.
            </Trans>
          </span>
        ) : willRestart ? (
          <span>
            <Trans>
              Live restore is off. Docker stops {impact.runningCount} running containers. {impact.mayStayStoppedCount}{" "}
              may stay stopped.
            </Trans>
          </span>
        ) : null}
        {!willRestart && recoveryRestart ? (
          <span>
            <Trans>If reload fails, Dockwell restarts Docker with the previous settings.</Trans>{" "}
            {impact.liveRestore
              ? t`Live restore is on.`
              : t`Docker stops ${impact.runningCount} running containers. ${impact.mayStayStoppedCount} may stay stopped.`}
          </span>
        ) : null}
        {step.dockerDaemon.fileChanges.length > 0 ? (
          <div>
            <strong>
              <Trans>Changes in daemon.json</Trans>
            </strong>
            <dl>
              {step.dockerDaemon.fileChanges.map((field) => (
                <Fragment key={field.path}>
                  <dt>
                    <code>{field.path}</code>
                  </dt>
                  <dd>
                    <code>{field.from || t`Not set`}</code>
                    {" → "}
                    <code>{field.to || t`Not set`}</code>
                  </dd>
                </Fragment>
              ))}
            </dl>
          </div>
        ) : null}
        {impact.affectedWorkloads.length > 0 ? (
          <span>
            <Trans>Containers affected by a restart</Trans>
            {" · "}
            {impact.affectedWorkloads.join(", ")}
          </span>
        ) : null}
        {willRestart ? (
          <span>
            <Trans>If Docker fails its health check, Dockwell restarts it again with the previous settings.</Trans>
          </span>
        ) : impact.action === DockerDaemonAction.RELOAD && !recoveryRestart ? (
          <span>
            <Trans>If Docker fails its health check, Dockwell reloads the previous settings.</Trans>
          </span>
        ) : null}
        {live?.message && live.state === StepState.DONE ? <span>{live.message}</span> : null}
      </li>
    );
  }
  const imageAction = step.dockerMaintenance?.imageAction;
  if (imageAction?.build)
    return <DockerBuildStep action={imageAction} serverId={serverId} changeId={changeId} live={live} />;
  if (imageAction?.push) return <DockerPushStep action={imageAction} server={server} live={live} />;
  if (imageAction?.load || imageAction?.export)
    return <DockerArchiveStep action={imageAction} server={server} live={live} />;
  if (imageAction) {
    const binding = imageAction.bindings[0];
    const reference = binding?.reference ?? "";
    const old = binding?.imageId ?? "";
    const remote = imageAction.descriptor;
    const local = binding?.local;
    const status = live ? words.step(live.state) : undefined;
    const receipt = live?.dockerImageReceipts[0];
    const verified = receipt?.outcome === DockerImageOutcome.APPLIED ? receipt.imageKey?.imageId : undefined;
    const replaces = Boolean(old && imageAction.pull);
    const evidence = [
      [t`Current image ID`, old],
      [t`Current registry index digest`, local?.indexDigest],
      [t`Current platform manifest digest`, local?.manifestDigest],
      [t`Current image config digest`, local?.configDigest],
      verified
        ? [t`Verified image ID`, verified]
        : [old ? t`New image ID` : t`Image ID`, imageAction.tag?.sourceKey?.imageId],
      [replaces ? t`New registry index digest` : t`Registry index digest`, remote?.indexDigest],
      [replaces ? t`New platform manifest digest` : t`Platform manifest digest`, remote?.manifestDigest],
      [replaces ? t`New image config digest` : t`Image config digest`, remote?.configDigest],
      [t`Platform`, remote?.platform],
    ] as const;
    const login = imageAction.approvedLogins[0]?.name;
    return (
      <li className="plan-step plan-step-image">
        <span className="plan-step-what">
          {status ? <StatusBadge label={status.word} status={status.status} /> : null}
          <span className="plan-step-line">
            {receipt?.outcome === DockerImageOutcome.UNKNOWN ? (
              <Trans>Result unknown</Trans>
            ) : imageAction.pull ? (
              <Trans>
                Pull <code>{reference}</code> on <code>{server}</code>
              </Trans>
            ) : (
              <Trans>
                Set tag <code>{reference}</code> on <code>{server}</code>
              </Trans>
            )}
          </span>
        </span>
        <dl className="plan-image-evidence">
          {evidence.map(([label, value]) =>
            value ? (
              <div key={label}>
                <dt>{label}</dt>
                <dd>
                  <code>{value}</code>
                </dd>
              </div>
            ) : null,
          )}
          {login ? (
            <div>
              <dt>
                <Trans>Registry login</Trans>
              </dt>
              <dd>{login}</dd>
            </div>
          ) : null}
        </dl>
      </li>
    );
  }
  if (step.dockerMaintenance?.lifecycle) {
    return <DockerLifecycleStep action={step.dockerMaintenance.lifecycle} server={server} live={live} />;
  }
  if (step.dockerMaintenance?.networkMove) {
    return <NetworkMoveStep move={step.dockerMaintenance.networkMove} server={server} live={live} />;
  }
  if (step.dockerMaintenance) {
    const status = live ? words.step(live.state) : undefined;
    return (
      <li className="plan-step">
        <span className="plan-step-what">
          {status ? <StatusBadge label={status.word} status={status.status} /> : null}
          <span className="plan-step-line">
            {step.dockerMaintenance.resumeCleanupToken ? (
              <Trans>
                Re-enable Docker cleanup on <code>{server}</code>
              </Trans>
            ) : (
              <Trans>
                Clean up Docker on <code>{server}</code>
              </Trans>
            )}
          </span>
        </span>
        {step.dockerMaintenance.targets.length > 0 ? (
          <DockerCleanupReceipts targets={step.dockerMaintenance.targets} receipts={live?.dockerReceipts ?? []} />
        ) : null}
      </li>
    );
  }
  const name = step.resource?.name ?? step.resourceId;
  const ufw =
    step.resource?.kind === "firewall.policy" ? step.changes.find((field) => field.path === "ufw_evidence") : undefined;
  const look = live ? words.step(live.state) : undefined;
  const planning = !live;
  const availability = step.availability.filter((note) => planning || note.reason === "docker_ingress_accepted");
  const stepDown = step.downtime ? Number(step.downtime.seconds) * 1000 + step.downtime.nanos / 1e6 : 0;
  const stepSpan = time.span(stepDown);
  const stepHealthy = step.untilHealthy ? Number(step.untilHealthy.seconds) * 1000 + step.untilHealthy.nanos / 1e6 : 0;
  const stepBound = time.bound(stepHealthy);
  const effect = planning ? words.effect(step.effect) : "";
  const kept = step.keptPaths.join(", ");
  // The keys a Redis user's delete leaves, by their prefix, such as "shop:".
  const keysUnder = step.keysLeft.replace(/\*$/, "");
  // A database user taken on, and its database, which a delete leaves as they are.
  const leftDatabase = step.leavesDatabase;
  const reach = step.hostAccess
    .filter((a) => a.kind !== HostAccessKind.HTTPS_OFF && a.kind !== HostAccessKind.ACCESS_OPENED)
    .map((a) => words.access(a))
    .join("; ");
  const httpsOff = step.hostAccess.filter((a) => a.kind === HostAccessKind.HTTPS_OFF);
  const opens = step.hostAccess.filter((a) => a.kind === HostAccessKind.ACCESS_OPENED);
  const dns = words.domain(step.domainCheck);
  const returning = words.returning(step.returningContainers, server);
  const handEdited = words.handEdited(step.handEditedBeside, server);
  const buildLogins = step.buildLogins.join(", ");
  const activity = live?.state === StepState.RUNNING ? live.activity : "";
  // Why it waits is the step's own to say; every other state its badge says, and a failure is said above.
  const said =
    live?.state === StepState.WAITING
      ? live.dockerUpgrade?.gate
        ? dockerNoteText(live.dockerUpgrade.gate, i18n)
        : live.message
      : "";
  return (
    <li className={`plan-step${live?.state === StepState.RUNNING ? " is-running" : ""}`}>
      <span className="plan-step-what">
        {look ? <StatusBadge status={look.status} label={look.word} /> : null}
        <span className="plan-step-line">
          {activity !== "" ? (
            <span className="plan-step-activity">{activity}</span>
          ) : ufw ? (
            ufw.to ? (
              t`Disable ufw when you select Keep`
            ) : (
              t`Enable ufw before removing the imported rules`
            )
          ) : intent ? (
            <MachineWords>{words.intent(intent, tenseOf(live?.state))}</MachineWords>
          ) : step.provider ? (
            // A step at Cloudflare, for the route: where it runs is its own to say.
            providerLine(step.provider, live?.state === StepState.DONE ? "done" : "plan", writesAt(step))
          ) : step.backupFirst ? (
            <BackupFirstLine first={step.backupFirst} name={name} />
          ) : step.reboot ? (
            <Trans>
              Reboot <code>{server}</code>
            </Trans>
          ) : step.sshKeys ? (
            <Trans>
              SSH keys for {step.sshKeys.account} on {server}
            </Trans>
          ) : step.dockerUpgrade ? (
            fleet ? (
              <Trans>
                Docker {step.dockerUpgrade.from} → {step.dockerUpgrade.to}
              </Trans>
            ) : (
              <Trans>
                Docker {step.dockerUpgrade.from} → {step.dockerUpgrade.to} on {server}
              </Trans>
            )
          ) : step.install ? (
            <InstallLine install={step.install} server={server} />
          ) : step.unit ? (
            <UnitLine unit={step.unit} server={server} />
          ) : step.panel ? (
            <PanelLine panel={step.panel} server={server} />
          ) : step.agentUpgrade ? (
            <AgentUpgradeLine upgrade={step.agentUpgrade} server={server} />
          ) : step.restore?.databaseName ? (
            <OneDatabaseRestoreLine restore={step.restore} />
          ) : (
            <>
              {step.adopts
                ? words.takesOn(tenseOf(live?.state))
                : step.releases
                  ? words.letsGo(tenseOf(live?.state))
                  : words.verb(step.action, tenseOf(live?.state))}{" "}
              <code>{name}</code> <span className="plan-step-kind">{words.kind(step.resource?.kind ?? "")}</span>
            </>
          )}
        </span>
        {/* A reboot's step counts while it waits for its server, as that's the reboot; so does an agent's upgrade. */}
        {live ? <StepTime live={live} waits={Boolean(step.reboot ?? step.agentUpgrade)} /> : null}
      </span>
      {planning && fleet ? (
        <span className="plan-step-meta">
          {effect ? <span>{effect}</span> : null}
          {stepDown > 0 ? <span>{t`About ${stepSpan} down`}</span> : null}
          {stepHealthy > stepDown ? <span>{t`Up to ${stepBound} until healthy`}</span> : null}
          {step.keptPaths.length > 0 ? (
            <span className="plan-step-warn">{t`Takes out of use what its image keeps at ${kept}, which the server keeps for 7 days`}</span>
          ) : keepsData(step) ? (
            <span className="plan-step-warn">{t`Keeps its data for 7 days, then deletes it`}</span>
          ) : step.destroysData ? (
            <span className="plan-step-warn">{t`Destroys data`}</span>
          ) : null}
          {step.keysLeft ? (
            <span>
              {step.keysLeft === "*"
                ? t`Leaves the keys it wrote on the server`
                : t`Leaves the keys under ${keysUnder} on the server`}
            </span>
          ) : null}
          {step.leavesDatabase ? (
            <span>{t`Leaves ${name} and its database ${leftDatabase} on the server, which Dockwell didn't make`}</span>
          ) : null}
          {step.restores ? <span>{t`Brings back the data the server kept`}</span> : null}
          {step.registryLogin ? <span>{t`Pulls with the registry login ${step.registryLogin}`}</span> : null}
          {buildLogins ? (
            <span className="plan-step-warn">{t`Its Dockerfile can read any image ${buildLogins} can read`}</span>
          ) : null}
          {step.hidesLogs && !groupedLogs ? (
            <span>
              {noUndo
                ? t`Its kept logs can't be read from then on, and go in 7 days`
                : t`Its kept logs can't be read from then on, and go in 7 days. Undoing this brings them back`}
            </span>
          ) : null}
          {reach ? <span className="plan-step-warn">{t`Reaches ${reach} on ${server}`}</span> : null}
          {httpsOff.map((a) => {
            const stopping = words.access(a);
            return (
              <span key={a.path} className="plan-step-warn">
                {t`Takes away ${stopping}`}
              </span>
            );
          })}
          {opens.map((a) => {
            const opening = words.access(a);
            return (
              <span key={`opens ${a.path}`} className="plan-step-warn">
                {t`Opens ${opening}`}
              </span>
            );
          })}
          {step.warnings.includes(PlanWarning.MAY_LOCK_OUT) ? (
            <span className="plan-step-warn">{t`May cut off access to ${server}`}</span>
          ) : null}
          {words.ingress(step.ingress, server).map((note) => (
            <span key={note.title}>
              {note.title} · {note.detail}
            </span>
          ))}
          {returning ? <span className="plan-step-warn">{returning}</span> : null}
          {handEdited ? <span className="plan-step-warn">{handEdited}</span> : null}
          {dns ? <span className="plan-step-warn">{dns}</span> : null}
          {step.goes ? <span className="plan-step-notice">{words.goes(step.goes)}</span> : null}
          {step.moves ? <span className="plan-step-notice">{words.moves(step.moves)}</span> : null}
          {step.redirects ? <span className="plan-step-notice">{words.redirects(step.redirects)}</span> : null}
          {reachLines(words, step, server, tunnelled).map((line) => (
            <span key={line} className="plan-step-notice">
              {line}
            </span>
          ))}
        </span>
      ) : null}
      {said ? <span className="plan-step-meta">{said}</span> : null}
      {availability.length > 0 ? (
        <div className="plan-install plan-engine">
          {availability
            .map((note) => dockerNoteText(note, i18n))
            .map((line) => (
              <span key={line}>{line}</span>
            ))}
        </div>
      ) : null}
      {planning && step.provider ? <ProviderMeta step={step.provider} /> : null}
      {step.sshKeys ? <SshKeyDetails keys={step.sshKeys} live={live} /> : null}
      {step.dockerUpgrade ? (
        <DockerUpgradeDetails upgrade={step.dockerUpgrade} live={live} serverId={serverId} changeId={changeId} />
      ) : live?.dockerUpgrade?.phase === "gate" ? (
        <AvailabilityActions live={live} serverId={serverId} changeId={changeId} />
      ) : null}
      {planning && step.install ? <InstallList install={step.install} server={server} serverId={serverId} /> : null}
      {planning && step.reboot ? <RebootPlan reboot={step.reboot} server={server} serverId={serverId} /> : null}
      {planning && step.unit ? <UnitPlan unit={step.unit} server={server} serverId={serverId} /> : null}
      {planning && step.panel ? <PanelPlan panel={step.panel} server={server} /> : null}
      {planning && step.agentUpgrade ? <AgentUpgradePlan upgrade={step.agentUpgrade} /> : null}
    </li>
  );
}

/** What upgrading a server's agent does, as its step's line: from the version it runs to the control plane's. */
function AgentUpgradeLine({ upgrade, server }: { upgrade: HostAgentUpgrade; server: string }) {
  const { from, to } = upgrade;
  return (
    <Trans>
      Upgrade the agent on <code>{server}</code> from {from} to {to}
    </Trans>
  );
}

/**
 * Under an agent upgrade's step: what runs, named by its SHA-256 as the plan holds it,
 * and that it can't be undone (ADR 0094).
 */
function AgentUpgradePlan({ upgrade }: { upgrade: HostAgentUpgrade }) {
  const { t } = useLingui();
  const sha = upgrade.scriptSha256.slice(0, 12);
  return (
    <div className="plan-install">
      <span className="plan-step-meta">
        <span>{t`Runs the control plane's install script, SHA-256 ${sha}, which checks the release's signature before it installs it`}</span>
        <span>{t`The step passes once the agent is back at the new version`}</span>
        <span className="plan-step-warn">{t`An upgrade can't be undone`}</span>
      </span>
    </div>
  );
}

/** What a single-database import or restore step does, rather than saying the whole volume is replaced. */
function OneDatabaseRestoreLine({ restore }: { restore: RestorePlan }) {
  if (restore.importFile) {
    return (
      <Trans>
        Import <code>{restore.importFile}</code> into <code>{restore.databaseName}</code>
      </Trans>
    );
  }
  if (restore.undoes) {
    return (
      <Trans>
        Put back <code>{restore.databaseName}</code>
      </Trans>
    );
  }
  return (
    <Trans>
      Restore <code>{restore.databaseName}</code>
    </Trans>
  );
}

/** How long a step has taken, counting up in tabular figures while it runs. */
/** What a step that backs up a volume does: its own dump, or a copy of what stops for it. */
function BackupFirstLine({ first, name }: { first: BackupFirst; name: string }) {
  const { i18n } = useLingui();
  const list = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" });
  const stops = list.format(first.stops);
  if (first.databaseName && first.also.length > 0) {
    // Several apps' databases on one server, each dumped alone (ADR 0084).
    const databases = list.format([first.databaseName, ...first.also.map((d) => d.databaseName)]);
    return (
      <Trans>
        Dump {databases} alone from <code>{name}</code>, each as a backup of its own, with nothing stopped
      </Trans>
    );
  }
  if (first.databaseName) {
    return (
      <Trans>
        Dump <code>{first.databaseName}</code> alone from <code>{name}</code>, with nothing stopped
      </Trans>
    );
  }
  if (first.method === BackupMethod.DUMP) {
    return (
      <Trans>
        Back up <code>{name}</code> with {first.database}'s own dump, with nothing stopped
      </Trans>
    );
  }
  if (first.stops.length > 0) {
    return (
      <Trans>
        Back up <code>{name}</code>, with {stops} stopped for an exact copy and started again after
      </Trans>
    );
  }
  return (
    <Trans>
      Back up <code>{name}</code>
    </Trans>
  );
}

/** What installing a server's updates does, in a line (ADR 0064). */
function InstallLine({ install, server }: { install: PackageInstall; server: string }) {
  const n = install.packages.length;
  return (
    <>
      {plural(n, { one: "Install # package on", other: "Install # packages on" })} <code>{server}</code>
    </>
  );
}

/**
 * Each package the install installs, from the version there to the one it gets, the
 * part that changes marked, with those the others pull in too: for packages picked by
 * name, every one not picked; otherwise each new to the server. Then what follows: a
 * reboot, Docker restarting, and that it can't be undone.
 */
function InstallList({ install, server, serverId }: { install: PackageInstall; server: string; serverId: string }) {
  const { t } = useLingui();
  const asked = new Set(install.asked);
  // What was picked comes first, then what it needs.
  const packages =
    asked.size > 0
      ? [...install.packages].sort((a, b) => Number(!asked.has(a.name)) - Number(!asked.has(b.name)))
      : install.packages;
  return (
    <div className="plan-install">
      <ul className="plan-install-packages" aria-label={t`Packages it installs on ${server}`}>
        {packages.map((p) => {
          const [same, changed] = splitVersion(p.installed, p.available);
          const pulled = asked.size > 0 ? !asked.has(p.name) : !p.installed;
          return (
            <li key={p.name}>
              <code>{p.name}</code>{" "}
              <span className="plan-install-versions">
                {p.installed ? `${p.installed} → ` : null}
                {same}
                <mark className="plan-install-changed">{changed}</mark>
              </span>
              {pulled ? <Tag words>{t`Pulled in`}</Tag> : null}
              {p.security ? <Tag words>{t({ message: "Security fix", context: "a package update" })}</Tag> : null}
            </li>
          );
        })}
      </ul>
      <span className="plan-step-meta">
        {install.dockerRestarts ? (
          install.keepsRunning ? (
            <span>{t`Docker restarts, and keeps containers running while it does: it's a patch release, and live-restore is on`}</span>
          ) : (
            <span className="plan-step-warn">
              {t`Docker restarts: every app and website on ${server} stops until it's back, the domains Caddy serves there too`}
            </span>
          )
        ) : null}
        {install.dockerRestarts && !install.keepsRunning ? <DockerStops serverId={serverId} server={server} /> : null}
        {install.reboot ? (
          <span className="plan-step-warn">{t`${server} needs a reboot for this to take effect, which is a change of its own`}</span>
        ) : null}
        <span>
          {t`Services these packages run may restart as they're installed. It can't be undone: what it installs stays installed`}
        </span>
      </span>
    </div>
  );
}

function StepTime({ live, waits = false }: { live: StepProgress; waits?: boolean }) {
  if (!live.startTime) return null;
  const start = timestampMs(live.startTime);
  if (live.finishTime) return <Took ms={timestampMs(live.finishTime) - start} />;
  return live.state === StepState.RUNNING || (waits && live.state === StepState.WAITING) ? (
    <Counting start={start} />
  ) : null;
}

function Counting({ start }: { start: number }) {
  const now = useControlPlaneNow(1_000);
  return <Took ms={now - start} />;
}

function Took({ ms }: { ms: number }) {
  const time = useTimeWords();
  return <span className="plan-step-time">{time.bound(Math.max(ms, 0))}</span>;
}

/**
 * A network move out of its server's fleet range (#1060): what moves, from where, and the
 * containers that come off it and go back on, which keep running. An environment's own bridge
 * that nothing uses goes instead.
 */
function NetworkMoveStep({
  move,
  server,
  live,
}: {
  move: NonNullable<NonNullable<PlanStep["dockerMaintenance"]>["networkMove"]>;
  server: string;
  live: StepProgress | undefined;
}) {
  const words = useChangeWords();
  const status = live ? words.step(live.state) : undefined;
  const { name, subnet } = move;
  return (
    <li className="plan-step">
      <span className="plan-step-what">
        {status ? <StatusBadge label={status.word} status={status.status} /> : null}
        <span className="plan-step-line">
          {move.remove ? (
            <Trans>
              Remove network <code>{name}</code> on <code>{server}</code>
            </Trans>
          ) : (
            <Trans>
              Move network <code>{name}</code> on <code>{server}</code> out of the fleet range
            </Trans>
          )}
        </span>
      </span>
      <span>
        {move.remove ? (
          <Trans>Nothing uses it. Dockwell makes it again outside the fleet range when an app needs it</Trans>
        ) : move.containers.some((c) => c.restarts) ? (
          <Trans>
            From <code>{subnet}</code> to a free subnet. Connections over it drop while its containers come off and go
            back on, and the running ones restart with new addresses
          </Trans>
        ) : (
          <Trans>
            From <code>{subnet}</code> to a free subnet. Its containers come off it and go back on, with new addresses
          </Trans>
        )}
      </span>
      {move.containers.length > 0 ? (
        <dl className="plan-image-evidence">
          {move.containers.map((container) => (
            <div key={container.containerId}>
              <dt>
                <code>{container.name}</code>
              </dt>
              <dd className="plan-docker-target">
                <code title={container.containerId}>{container.containerId.slice(0, 12)}</code>
                {container.restarts ? (
                  <Tag icon="refresh">
                    <Trans context="a container a network move restarts">Restarts</Trans>
                  </Tag>
                ) : null}
              </dd>
            </div>
          ))}
        </dl>
      ) : null}
    </li>
  );
}

function DockerLifecycleStep({
  action,
  server,
  live,
}: {
  action: NonNullable<NonNullable<PlanStep["dockerMaintenance"]>["lifecycle"]>;
  server: string;
  live: StepProgress | undefined;
}) {
  const { t } = useLingui();
  const words = useChangeWords();
  const verb = useLifecycleVerbs().find((item) => item.action === action.action)?.label ?? t`Act on containers`;
  const status = live ? words.step(live.state) : undefined;
  const receipts = new Map(live?.dockerReceipts.map((receipt) => [receipt.containerTarget?.engineId, receipt.state]));
  const states: Partial<Record<DockerReceiptState, string>> = {
    [DockerReceiptState.APPLIED]: t`Applied`,
    [DockerReceiptState.CHANGED]: t`Changed since review`,
    [DockerReceiptState.FAILED]: t`Refused`,
    [DockerReceiptState.UNKNOWN]: t`Result unknown`,
  };
  return (
    <li className="plan-step">
      <span className="plan-step-what">
        {status ? <StatusBadge label={status.word} status={status.status} /> : null}
        <span className="plan-step-line">
          <Trans>
            {verb} on <code>{server}</code>
          </Trans>
        </span>
      </span>
      {action.action === DockerContainerAction.KILL ? (
        action.signal ? (
          <span>
            <Trans>
              Send <code>{action.signal}</code>
            </Trans>
          </span>
        ) : (
          <span>
            <Trans>Send SIGTERM, then SIGKILL after {action.timeoutSeconds || 10} s</Trans>
          </span>
        )
      ) : null}
      {action.action === DockerContainerAction.REMOVE ? (
        <span>
          {action.removeAnonymousVolumes ? (
            <Trans>Also remove the listed anonymous volumes</Trans>
          ) : (
            <Trans>Keep all volumes</Trans>
          )}
        </span>
      ) : null}
      <dl className="plan-image-evidence">
        {action.targets.map((target) => {
          const result = receipts.get(target.engineId);
          return (
            <div key={target.engineId}>
              <dt>
                <code>{target.name}</code>
              </dt>
              <dd className="plan-docker-target">
                <code title={target.engineId}>{target.engineId.slice(0, 12)}</code>
                {target.composeProject ? <code>{target.composeProject}</code> : null}
                {target.newName ? (
                  <span>
                    <Trans>
                      New name <code>{target.newName}</code>
                    </Trans>
                  </span>
                ) : null}
                {target.hostAccess ? (
                  <Tag icon="lock">
                    <Trans>Host access</Trans>
                  </Tag>
                ) : null}
                {target.anonymousVolumes.map((volume) => (
                  <code key={volume} title={volume}>
                    {volume.slice(0, 12)}
                  </code>
                ))}
                {result ? <span>{states[result]}</span> : null}
              </dd>
            </div>
          );
        })}
      </dl>
    </li>
  );
}
