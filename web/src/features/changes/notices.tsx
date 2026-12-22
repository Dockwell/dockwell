// SPDX-License-Identifier: AGPL-3.0-only

import { timestampDate } from "@bufbuild/protobuf/wkt";
import {
  BackupMethod,
  ChangeService,
  Connection,
  DockerCleanupKind,
  type HostAccess,
  HostAccessKind,
  ImageBuild_Builder,
  IntentKind,
  type Plan,
  PlanAction,
  type PlanNote,
  PlanWarning,
  type RestorePlan,
  type StepProgress,
} from "@dockwell/api";
import { Button, CopyButton } from "@dockwell/ui";
import { plural } from "@lingui/core/macro";
import { Trans, useLingui } from "@lingui/react/macro";
import { Link } from "@tanstack/react-router";
import type { ReactNode } from "react";
import { shownRef } from "../../lib/built";
import { formatBytes, formatDateTime, formatDrainPace } from "../../lib/format";
import { RouterButtonLink } from "../../lib/links";
import { useTimeWords } from "../../lib/time";
import { appOf as appOfService } from "../apps/app";
import { shownRepository } from "../apps/Build";
import { useDetectionWords } from "../apps/detection";
import { deployKeyNameOf, gitlabConnectionNameOf } from "../apps/gitHost";
import { useServices } from "../apps/useServices";
import { useMay } from "../auth/may";
import { failoverLossWords } from "../databases/failoverLag";
import { engineOfImage } from "../databases/useDatabases";
import { providerDisplayName } from "../dns/dns";
import { customMetricWords, seriesWords } from "../drains/series";
import { UpgradeAgentTextLink, useAgentBehind, useMayUpgradeAgents } from "../servers/AgentUpdate";
import { useMeshWords } from "../servers/meshWords";
import { useFleetView, useSharedFleetView } from "../servers/useFleet";
import { installationOf, useGitHubApps } from "../settings/github";
import { RefLink } from "../shell/RefLink";
import { When } from "../shell/When";
import { useScheduleWords } from "../updates/scheduleWords";
import { MachineWords } from "./FailureNotice";
import { gitHookResumeEffect } from "./GitHookReview";
import { PlaceCacheReader } from "./PlaceCacheReader";
import {
  asGoodAsRoot,
  changing,
  cleansDocker,
  dnsConsent,
  dockerImageAction,
  dockerImagePasskey,
  dockerLifecycle,
  factAndRest,
  installs,
  keepsData,
  onlyIfNewer,
  reboots,
  reloadsProxy,
  resumesDockerCleanup,
  shownName,
  startsStopped,
} from "./plan";
import { LOOPBACK, namesARange, plain, type RolloutLine, reachLines, tunnelledRoutes, useChangeWords } from "./words";

/** One thing to know about a plan before applying it. */
export interface Notice {
  key: string;
  /** The fact, short: "web gets root on hz-1". */
  title: ReactNode;
  /** One short sentence: what to do about it, where something resolves it. */
  detail?: ReactNode;
  /** Why, and how it comes about, for whoever opens "How this works". */
  more?: ReactNode;
  /** It comes down to what the resource runs, which only whoever applies it can judge. */
  trust?: boolean;
  /** Something to know that someone may well have chosen, so it stands out, and isn't an alarm. */
  notice?: boolean;
  /** A risk of how this goes, not of what it does, so it's amber beside what's red. */
  amber?: boolean;
  /** The server its title names, shortened in the middle where it's long. */
  server?: string;
  /** The plan note it says, by reason, for a way out the page that opened it offers. */
  reason?: string;
}

/** Everything a plan says it reaches, on its resources and its steps. */
function accessOf(plan: Plan): HostAccess[] {
  return [
    ...plan.resources.flatMap((r) => r.hostAccess),
    ...plan.servers.flatMap((s) => s.steps.flatMap((step) => step.hostAccess)),
  ];
}

/**
 * Whether a plan asks whoever applies it to type its fingerprint: for destroying
 * data, and for what is as good as root. Every plan that reaches the server needs
 * a signed-in person, and the fingerprint goes with Apply, whatever this says: a
 * folder of the app's own stops at a warning, so that this means something when
 * it comes (ADR 0028). A plan that says it reaches the server and doesn't say what
 * is treated as the worst, but for an install of updates that restarts nothing,
 * which grants nothing and takes the passkey alone (ADR 0064, "What asks for the
 * typed code").
 */
export function needsConfirming(plan: Plan | undefined): boolean {
  if (!plan) return false;
  if (cleansDocker(plan) || dockerImageAction(plan) || dockerLifecycle(plan)) return false;
  const access = accessOf(plan);
  // A removal that destroys nothing more is confirmed by its passkey alone, which it always asks (#800):
  // the plan says it's for good, and a second code to type says nothing more.
  if (plan.removes && !access.some(asGoodAsRoot) && !removalDestroysMore(plan)) return false;
  if (plan.destructive) return true;
  if (plan.resources.length > 0 && plan.resources.every((r) => r.toolbox !== undefined)) {
    return plan.resources.some((r) => r.toolbox?.operation?.operation.case === "service");
  }
  if (access.some(asGoodAsRoot)) return true;
  if (quietInstall(plan)) return false;
  // An action on a system service says what it reaches: the typed code only for what stops everything, may cut
  // the server off, or opens the firewall (ADR 0082).
  const units = plan.resources.filter((r) => r.unit !== undefined);
  if (units.length > 0 && units.length === plan.resources.length) return units.some((r) => r.unit?.confirm === true);
  // Stopping the panel an import came from reaches nothing new, and its undo starts it again (ADR 0089).
  if (plan.resources.length > 0 && plan.resources.every((r) => r.panel !== undefined)) return false;
  return plan.hostAccess && access.length === 0;
}

/** Whether a removal's steps destroy data, warn, or let two containers write to one place, beside the removal itself. */
function removalDestroysMore(plan: Plan): boolean {
  return (
    plan.notes.some((n) => n.reason === "database_retired_copy_cloud_delete") ||
    plan.servers.some((server) =>
      server.steps.some(
        (step) =>
          step.destroysData || step.warnings.length > 0 || (step.rollout?.rolling === true && step.rollout.chosen),
      ),
    )
  );
}

/**
 * Whether a plan only installs updates from the servers' own package sources and
 * stops nothing: no Docker restart and no reboot, and nothing else in it. Its
 * packages run as root, which the passkey guards, but it gives no workload any more
 * of its server than it had.
 */
function quietInstall(plan: Plan): boolean {
  return (
    plan.resources.length > 0 &&
    plan.resources.every((r) => r.install !== undefined && !r.install.dockerRestarts && r.reboot === undefined)
  );
}

/**
 * Whether applying a plan asks the person to say they changed a password everyone
 * knows first: an Open of a store's app that signs in with one (ADR 0105, the
 * review's M2).
 */
export function needsChangedFirst(plan: Plan | undefined): boolean {
  return plan?.notes.some((n) => n.reason === "known_password") ?? false;
}

/** Whether applying a plan asks for a passkey, as the control plane decides it: anything as good as root does. */
export function needsPasskey(plan: Plan | undefined): boolean {
  // An install's maintainer scripts run as root, which its plan says by what it installs.
  return (
    plan !== undefined &&
    (accessOf(plan).some(asGoodAsRoot) ||
      // A decision about DNS records takes a fresh passkey, with no typed code (ADR 0104, section 5; ADR 0138).
      accessOf(plan).some((a) => dnsConsent(a.kind)) ||
      installs(plan) ||
      plan.resources.some((r) => r.sshKeys !== undefined || r.dockerUpgrade !== undefined) ||
      reboots(plan) ||
      plan.resources.some((r) => r.resource?.kind === "updates.schedule" && r.action !== PlanAction.NONE) ||
      // A removal cuts a server off and revokes what it holds (ADR 0090).
      plan.removes !== undefined ||
      (plan.meshNeedsPasskey ?? plan.resources.some((r) => r.resource?.kind === "fleet.mesh")) ||
      cleansDocker(plan) ||
      dockerImagePasskey(plan) ||
      plan.resources.some((r) => {
        const lifecycle = r.dockerMaintenance?.lifecycle;
        return lifecycle?.removeAnonymousVolumes || lifecycle?.targets.some((target) => target.hostAccess);
      }) ||
      plan.resources.some(
        (r) => r.resource?.kind === "registry.login" && r.changes.some((c) => c.path === "allow_push"),
      ) ||
      plan.resources.some((r) => r.unit?.passkey === true || r.toolbox !== undefined) ||
      plan.armsDatabaseFailover === true ||
      // An Open whose owner isn't made: who reaches it first takes it, or anyone signs
      // in with a password everyone knows (ADR 0105).
      plan.notes.some((n) =>
        [
          "opens_to_everyone",
          "known_password",
          "postgres_replica_promote",
          "database_replica_remove_last_copy",
          "database_retired_copy_delete",
          "database_retired_copy_cloud_delete",
        ].includes(n.reason),
      ))
  );
}

/** How much worse one reach is than another, so the worst leads. */
const WORST: Readonly<Partial<Record<HostAccessKind, number>>> = {
  [HostAccessKind.DOCKER_SOCKET]: 0,
  [HostAccessKind.PRIVILEGED]: 0,
  [HostAccessKind.HOST_NETWORK]: 1,
  [HostAccessKind.CAPABILITY]: 2,
  [HostAccessKind.GROUP]: 2,
  // What makes the rest root together leads, once for the app (ADR 0097).
  [HostAccessKind.ROOT_TOGETHER]: 0,
  [HostAccessKind.HOST_PROCESSES]: 0,
  [HostAccessKind.DEVICE]: 2,
  [HostAccessKind.SECURITY_OPTION]: 2,
  [HostAccessKind.GPUS]: 3,
  [HostAccessKind.NETWORK_DRIVER]: 3,
  [HostAccessKind.EXTERNAL_NETWORK]: 3,
  [HostAccessKind.EXTERNAL_VOLUME]: 3,
  [HostAccessKind.TAKES_ON]: 3,
  [HostAccessKind.BACKUP_OF]: 0,
  [HostAccessKind.SERVER_SHELL]: 0,
  [HostAccessKind.DOCKER_DAEMON_SETTINGS]: 0,
  [HostAccessKind.DOCKER_IMAGE_PUSH]: 2,
  [HostAccessKind.CERTIFICATE_KEY]: 2,
  [HostAccessKind.SERVER_PORT]: 3,
  [HostAccessKind.PLAIN_FOR_ANYONE]: 4,
  [HostAccessKind.PUBLIC_PORT]: 4,
  [HostAccessKind.TRUSTED_PROXY]: 4,
  [HostAccessKind.HTTPS_OFF]: 4,
  [HostAccessKind.ACCESS_OPENED]: 4,
  [HostAccessKind.VOLUME_MOUNT]: 5,
  [HostAccessKind.SERVER_PATH]: 6,
};

/**
 * What a plan says of how its steps replace what runs, each thing once, as servers
 * mostly agree. A plan of several services says which it means.
 */
function useRolloutLines(plan: Plan | undefined): (RolloutLine & { key: string })[] {
  const { t } = useLingui();
  const words = useChangeWords();
  const time = useTimeWords();
  const database = useRunsADatabase(plan);
  const steps = (plan?.servers ?? []).flatMap((s) => s.steps).filter((step) => step.rollout);
  const several = new Set(steps.map((step) => step.resourceId)).size > 1;
  const out = new Map<string, RolloutLine & { key: string }>();
  for (const step of steps) {
    const name = step.resource?.name ?? step.resourceId;
    const lines = words.rollout(
      step.rollout,
      time.span,
      step.restart !== "",
      startsStopped(step),
      database(step.resourceId),
    );
    for (const line of lines) {
      const text = several && !line.lead ? t`${name}: ${line.text}` : line.text;
      const lead = several && line.lead ? t`${name}: ${line.lead}` : line.lead;
      const key = `rollout-${lead ?? ""}-${text}`;
      if (!out.has(key)) out.set(key, { ...line, text, lead, key });
    }
  }
  return [...out.values()];
}

/**
 * Which of a plan's services run a database, by the image the plan gives them or the
 * one they run now, as the control plane recognises one (#798).
 */
export function useRunsADatabase(plan: Plan | undefined): (resourceId: string) => boolean {
  const services = useServices().data;
  return (id) => {
    const planned = plan?.resources.find((r) => r.id === id);
    if (planned?.resource && planned.resource.kind !== "service") return false;
    const given = planned?.changes.find((c) => c.path === "image" || c.path.endsWith(".image"))?.to;
    const running = services?.find((s) => s.id === id);
    const image = given || (running ? appOfService(running)?.image : undefined) || "";
    return engineOfImage(image) !== undefined;
  };
}

/** Whether a plan publishes a route through a tunnel at Cloudflare. */
function publishesThroughTunnel(plan: Plan): boolean {
  return tunnelledRoutes(plan).size > 0;
}

/** What a plan lets a resource reach on its server, in words, worst first, with what is as good as root apart. */
function useReaches(plan: Plan | undefined): { root: Notice[]; rest: Notice[] } {
  const { t } = useLingui();
  const words = useChangeWords();
  if (!plan) return { root: [], rest: [] };

  const reaches: { name: string; server: string; access: HostAccess }[] = [];
  const seen = new Set<string>();
  // Through a tunnel Dockwell proved runs on the server, believing the tunnel's own
  // address, and the zone's rule its step at Cloudflare says, are the happy path: no
  // warning (ADR 0104, the polish round).
  const tunnelled = publishesThroughTunnel(plan);
  const add = (name: string, server: string, access: HostAccess) => {
    // The push step names its destination and publication has its own notice.
    if (access.kind === HostAccessKind.TUNNEL_RULE || access.kind === HostAccessKind.DOCKER_IMAGE_PUSH) return;
    if (tunnelled && access.kind === HostAccessKind.TRUSTED_PROXY && LOOPBACK.has(access.path)) return;
    const key = `${name}/${server}/${access.kind}/${access.path}/${access.address}/${access.readOnly}/${access.holds}/${access.heldBy}/${access.detail}`;
    if (seen.has(key)) return;
    seen.add(key);
    reaches.push({ name, server, access });
  };
  for (const server of plan.servers) {
    for (const step of server.steps) {
      const planned = plan?.resources.find((r) => r.id === step.resourceId);
      const name = (planned && shownName(planned)) || step.resource?.name || step.resourceId;
      for (const access of step.hostAccess) add(name, server.serverName, access);
    }
  }
  // At the plan's level too, as a plan with no steps has nowhere else.
  for (const resource of plan.resources) {
    const name = shownName(resource) || resource.id;
    const server = plan.servers.find((s) => resource.servers.includes(s.serverId))?.serverName ?? t`its server`;
    for (const access of resource.hostAccess) add(name, server, access);
  }
  reaches.sort((a, b) => (WORST[a.access.kind] ?? 9) - (WORST[b.access.kind] ?? 9));

  const dnsNotice = (access: HostAccess): { title: string; detail: string } => {
    const { path, detail } = access;
    const provider = providerDisplayName(access.type);
    switch (access.kind) {
      case HostAccessKind.DNS_HAND_OVER:
        return detail
          ? {
              title: t`Dockwell stops managing ${detail} for ${path} at ${provider}`,
              detail: t`It stays there for you to keep current.`,
            }
          : {
              title: t`Dockwell stops managing ${path}'s DNS records`,
              detail: t`They stay at the providers for you to keep current. Publishing it again takes them back after a review.`,
            };
      case HostAccessKind.DNS_MOVE_DELETE:
        return {
          title: t`Deletes Dockwell's ${detail} for ${path} at ${provider}`,
          detail: t`The move ends there. Undo can't put it back, but another move can.`,
        };
      case HostAccessKind.DNS_CANCEL_DELETE:
        return {
          title: t`Deletes Dockwell's ${detail} for ${path} at ${provider}`,
          detail: t`Undo starts the move again and writes it back.`,
        };
      case HostAccessKind.DNS_DROP_DELETE:
        return {
          title: t`Deletes Dockwell's ${detail} for ${path} at ${provider}`,
          detail: t`Adding the server back, or undo, writes it again.`,
        };
      case HostAccessKind.DNS_REMOVAL_DELETE:
        return {
          title: t`Deletes Dockwell's ${detail} for ${path} at ${provider}`,
          detail: t`Undo publishes the domain again.`,
        };
      case HostAccessKind.DNS_TAKE_BACK:
        return {
          title: t`Dockwell takes back ${detail} for ${path} at ${provider}`,
          detail: t`It was yours to manage after DNS management was released. Dockwell manages it again and may delete it later.`,
        };
      case HostAccessKind.DNS_UNPROXY:
        return {
          title: t`Publishes ${detail} for ${path} at ${provider} without Cloudflare's proxy`,
          detail: t`Anyone can look up the server's address at ${provider} from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known.`,
        };
      case HostAccessKind.DNS_KEPT_COPY:
        return {
          title: t`${detail} for ${path} isn't put back at ${provider}`,
          detail: t`Dockwell keeps it under Integrations, where Put it back writes it again.`,
        };
      case HostAccessKind.DNSSEC_OFF:
        return {
          title: t`Turns off DNSSEC for all of ${path} at ${provider}`,
          detail: t`Every name in the zone stops being signed. Undo doesn't turn it back on.`,
        };
      case HostAccessKind.CERTIFICATE_PROOF: {
        const to = access.address;
        return {
          title: t`${to} renews ${path}'s HTTPS certificate from now on`,
          detail: t`It replaces ${detail}. Undo goes back to ${detail} only while public DNS points there.`,
        };
      }
      default:
        return {
          title: t`${path}'s ${detail}, made in ${provider}, becomes Dockwell's`,
          detail: t`Dockwell keeps it whole, so undo puts it back.`,
        };
    }
  };

  const notice = ({ name, server, access }: (typeof reaches)[number], key: string): Notice => {
    // A decision about DNS records runs nothing on a server: it says what it does at
    // the provider, then whether undo gives it back (ADR 0104, section 5; ADR 0138).
    if (dnsConsent(access.kind)) return { key, ...dnsNotice(access), amber: true };
    // What a spec holds is quoted where it isn't what a name holds, so it can't write these words.
    const [path, leadsTo] = [plain(access.path), plain(access.leadsTo)];
    // A relabel writes on the server, however read-only the mount is (ADR 0021).
    const relabel =
      access.relabel === "Z"
        ? t`Where SELinux is enforced, Docker relabels everything there as private to this app, so nothing else can use it.`
        : access.relabel === "z"
          ? t`Where SELinux is enforced, Docker relabels everything there, to share it between containers.`
          : "";
    const andRelabel = (detail: ReactNode): ReactNode =>
      relabel ? (
        <>
          {detail} {relabel}
        </>
      ) : (
        detail
      );
    // Whose code writes what's read-write, and as whom (#247), in the control plane's
    // own words for it: root writes over what anyone owns there, and any image can hold
    // a program that runs as root, so code from another image asks again.
    const by = plain(access.writtenBy);
    const writes =
      access.kind === HostAccessKind.SERVER_PATH ||
      access.kind === HostAccessKind.VOLUME_MOUNT ||
      access.kind === HostAccessKind.EXTERNAL_VOLUME;
    const writer =
      !writes || access.readOnly || by === ""
        ? ""
        : access.detail === "root"
          ? t`${by} writes there as root, so it can change any file there, whoever owns it, and leave files that run as root.`
          : access.detail === "named"
            ? t`${by} writes there as a user by name, which only its image can say is root or not.`
            : access.detail === "image"
              ? t`${by} writes there as its own user, who is root unless the image says otherwise.`
              : t`${by} writes there. Code from another image asks again, as a program in any image can run as root.`;
    const andWriter = (detail: ReactNode): ReactNode =>
      writer ? (
        <>
          {detail} {writer}
        </>
      ) : (
        detail
      );
    switch (access.kind) {
      case HostAccessKind.DOCKER_SOCKET:
        return {
          key,
          title: t`${name} gets root on ${server}`,
          detail: leadsTo ? (
            <Trans>
              <code>{path}</code> leads to <code>{leadsTo}</code> through a symlink, which gives it control of Docker on
              the server, the same as root.
            </Trans>
          ) : (
            <Trans>
              <code>{path}</code> gives it control of Docker on the server, the same as root.
            </Trans>
          ),
          trust: true,
        };
      case HostAccessKind.ROOT_TOGETHER:
        return {
          key,
          title: t`${name} gets root on ${server}`,
          detail: (
            <Trans>
              What it reaches of the server, with <code>{path}</code>, is the same as root.
            </Trans>
          ),
          trust: true,
        };
      case HostAccessKind.HOST_PROCESSES:
        return {
          key,
          title: t`${name} gets root on ${server}`,
          detail: t`It sees and signals every process on the server.`,
          trust: true,
        };
      case HostAccessKind.DEVICE:
        return access.sameAsRoot
          ? {
              key,
              title: t`${name} gets root on ${server}`,
              detail: (
                <Trans>
                  It uses the device <code>{path}</code>, which is the same as root.
                </Trans>
              ),
              trust: true,
            }
          : {
              key,
              title: access.readOnly
                ? t`${name} reads the device ${path} on ${server}`
                : t`${name} uses the device ${path} on ${server}`,
            };
      case HostAccessKind.GPUS: {
        const driver = access.type;
        const what = access.detail;
        return {
          key,
          title:
            path === "all"
              ? t`${name} uses all the GPUs on ${server}`
              : /^[0-9]+$/.test(path)
                ? t`${name} uses ${path} GPUs on ${server}`
                : t`${name} uses the GPUs ${path} on ${server}`,
          more:
            driver && what
              ? t`By the ${driver} driver, for ${what}.`
              : driver
                ? t`By the ${driver} driver.`
                : what
                  ? t`For ${what}.`
                  : undefined,
        };
      }
      case HostAccessKind.SECURITY_OPTION:
        return access.sameAsRoot
          ? {
              key,
              title: t`${name} gets root on ${server}`,
              detail: (
                <Trans>
                  It runs with <code>{path}</code>, which is the same as root.
                </Trans>
              ),
              trust: true,
            }
          : {
              key,
              title: t`${name} runs with ${path} on ${server}`,
              more: t`That takes away some of what Docker confines a container in.`,
            };
      case HostAccessKind.PRIVILEGED:
        return {
          key,
          title: t`${name} gets root on ${server}`,
          detail: t`It runs in privileged mode, which gives it every device and capability on the server.`,
          trust: true,
        };
      case HostAccessKind.CAPABILITY:
        return access.sameAsRoot
          ? {
              key,
              title: t`${name} gets root on ${server}`,
              detail: (
                <Trans>
                  It has the Linux capability <code>{path}</code>, which is the same as root.
                </Trans>
              ),
              trust: true,
            }
          : {
              key,
              title: t`${name} has the Linux capability ${path} on ${server}`,
              more: t`That goes beyond what Docker gives a container by default.`,
            };
      case HostAccessKind.GROUP:
        return access.sameAsRoot
          ? {
              key,
              title: t`${name} gets root on ${server}`,
              detail: (
                <Trans>
                  It joins the group <code>{path}</code>, which is the same as root.
                </Trans>
              ),
              trust: true,
            }
          : {
              key,
              title: t`${name} joins the group ${path} on ${server}`,
              more: t`That is the same as root if it is the group that owns Docker's socket on the server.`,
            };
      case HostAccessKind.EXTERNAL_NETWORK:
        return {
          key,
          title: leadsTo
            ? t`${name} joins the ${leadsTo} network ${path} on ${server}`
            : t`${name} joins the network ${path} on ${server}`,
          more: leadsTo
            ? t`Dockwell didn't make that network, and it reaches past the server's firewall. Whatever else is on it, other projects' services too, can reach ${name}, and it them.`
            : t`Dockwell didn't make that network. Whatever else is on it, other projects' services too, can reach ${name}, and it them.`,
        };
      case HostAccessKind.EXTERNAL_VOLUME:
        return {
          key,
          title: t`${name} mounts the volume ${path} on ${server}`,
          more: andWriter(
            t`Dockwell didn't make that volume, and won't delete it. Whatever else mounts it shares what it holds.`,
          ),
        };
      case HostAccessKind.CERTIFICATE_KEY: {
        // A shared certificate's names, which its key serves from that server too.
        const names = access.detail;
        return {
          key,
          title: names
            ? t`${name} sends the key of the shared certificate for ${names} to ${server} for the first time`
            : t`${name} sends a certificate's key for ${path} to ${server} for the first time`,
          more: t`The control plane proves ${path} by DNS. A key on a server serves its names from there, so you confirm the first one with your passkey.`,
        };
      }
      case HostAccessKind.DOCKER_DAEMON_SETTINGS:
        return {
          key,
          title: t`Change Docker daemon settings on ${server}`,
          more: t`You confirm this change with your passkey.`,
        };
      case HostAccessKind.SERVER_SHELL:
        return {
          key,
          title: t`${name} runs a shell command as root on ${server}`,
          more: t`It runs on its schedule, and whenever someone runs it now. Whatever it runs, it runs with everything root can do there.`,
        };
      case HostAccessKind.BACKUP_OF:
        return {
          key,
          title: t`${name} gets back what reached root on ${server}`,
          detail: (
            <Trans>
              This backup was taken when the volume reached <code>{path}</code>, so whatever mounts it can read what
              comes back.
            </Trans>
          ),
          trust: true,
        };
      case HostAccessKind.TAKES_ON:
        return {
          key,
          title: t`${name} takes on the container ${path} on ${server}`,
          more: t`Its environment comes into Dockwell with it, sealed. No plan or log shows a value of it, and it keeps running.`,
        };
      case HostAccessKind.SERVER_PORT: {
        const at = plain(access.detail);
        return {
          key,
          title: t`${name} reaches the port ${path} on ${server}`,
          detail:
            access.type === "http"
              ? t`That is the server itself, past its containers, at ${at} over plain HTTP.`
              : t`That is the server itself, past its containers, at ${at}.`,
        };
      }
      case HostAccessKind.TRUSTED_PROXY:
        return {
          key,
          title: t`${name} trusts the proxy at ${path} on ${server}`,
          ...(namesARange(access.path)
            ? {
                detail: t`Name a network the proxy has to itself.`,
                more: t`It trusts that proxy to report where requests came from. Whatever else is in that range can reach the route and say who its client is.`,
              }
            : { more: t`It trusts that proxy to report where requests came from.` }),
        };
      case HostAccessKind.PUBLIC_PORT:
        return {
          key,
          title: t`${name} answers on port ${path} on every address of ${server}`,
          more: t`Anyone who can reach this server reaches it there, as its catalog entry means it to.`,
        };
      case HostAccessKind.PLAIN_FOR_ANYONE:
        return {
          key,
          title: t`${name} answers plain HTTP on ${path} on ${server}`,
          more: t`Anyone who can reach this server gets it, around whatever is in front of it.`,
        };
      case HostAccessKind.HTTPS_OFF:
        return {
          key,
          title: t`${name} stops HTTPS on ${path} on ${server}`,
          more: t`https:// addresses get an error, and browsers that saw HSTS from it refuse plain HTTP until that runs out.`,
        };
      case HostAccessKind.ACCESS_OPENED: {
        const opening = words.access(access);
        return {
          key,
          title: t`${name} lets in someone ${path} kept out`,
          more: t`It opens ${opening}. A token can keep out more, and only a person lets anyone in.`,
        };
      }
      case HostAccessKind.HOST_NETWORK:
        return {
          key,
          title: t`${name} shares ${server}'s own network`,
          more: t`It reaches what the server reaches, past Docker's network and the firewall.`,
          trust: true,
        };
      case HostAccessKind.SERVER_PATH: {
        const [held, holdsFor, heldIn, heldBy] = [access.holds, access.holdsFor, access.heldIn, access.heldBy].map(
          plain,
        );
        if (held !== "") {
          const holder = path;
          return {
            key,
            title: t`${name} can move what ${held} leads to on ${server}`,
            detail:
              holdsFor !== ""
                ? t`It can write to ${holder}, which holds ${held}, which ${holdsFor} mounts.`
                : t`It can write to ${holder}, which holds ${held}, which it mounts as well.`,
            more:
              holdsFor !== "" ? (
                <Trans>
                  It can write to <code>{holder}</code>, which holds <code>{held}</code>, which {holdsFor} mounts. So it
                  can turn that into a link to anywhere on the server, which {holdsFor} follows when it next starts.
                  That's as good as root, so from now on any change to {name} but another tag asks for a passkey.
                </Trans>
              ) : (
                <Trans>
                  It can write to <code>{holder}</code>, which holds <code>{held}</code>, which it mounts as well. So it
                  can turn that into a link to anywhere on the server, which it follows when it next starts. That's as
                  good as root, so from now on any change to {name} but another tag asks for a passkey.
                </Trans>
              ),
            trust: true,
          };
        }
        if (heldBy !== "") {
          return {
            key,
            title: t`${heldBy} can move what ${path} leads to on ${server}`,
            detail: t`${name} mounts ${path}, inside ${heldIn}, which ${heldBy} can write.`,
            more: (
              <Trans>
                {name} mounts <code>{path}</code>, inside <code>{heldIn}</code>, which {heldBy} can write. So {heldBy}{" "}
                can turn it into a link to anywhere on the server, which {name} follows when it next starts. That's as
                good as root, so from now on any change to {heldBy} but another tag asks for a passkey.
              </Trans>
            ),
            trust: true,
          };
        }
        return asGoodAsRoot(access)
          ? {
              key,
              title: leadsTo
                ? t`${name} reaches ${path} on ${server}, which leads to ${leadsTo}`
                : t`${name} reaches ${path} on ${server}`,
              more: andRelabel(
                leadsTo ? (
                  <Trans>
                    It leads to <code>{leadsTo}</code> through a symlink, and the server's security rests on what is
                    there, so reaching it is as good as root.
                  </Trans>
                ) : (
                  t`The server's security rests on what is there, so reaching it is as good as root.`
                ),
              ),
              trust: true,
            }
          : {
              key,
              title: leadsTo
                ? t`${name} reaches ${path} on ${server}, which leads to ${leadsTo}`
                : t`${name} reaches ${path} on ${server}`,
              // Whether it writes there is the fact; who writes, and a relabel, are how.
              detail: access.readOnly
                ? t`It can read that path on the server.`
                : t`It can read and write that path on the server.`,
              more: [access.readOnly ? "" : writer, relabel].filter(Boolean).join(" ") || undefined,
            };
      }
    }
    const reach = words.access(access);
    const isDomain = access.kind === HostAccessKind.DOMAIN || access.kind === HostAccessKind.PANEL_DOMAIN;
    return {
      key,
      title: t`${name} reaches ${reach} on ${server}`,
      ...(isDomain
        ? {}
        : {
            more: asGoodAsRoot(access)
              ? t`The server's security rests on what that reaches, so it is as good as root.`
              : andWriter(t`That goes beyond what Docker keeps for it.`),
          }),
      ...(asGoodAsRoot(access) ? { trust: true } : {}),
    };
  };
  const named = reaches.map((reach, i) => ({ reach, key: `reach-${i}` }));
  return {
    root: named.filter(({ reach }) => asGoodAsRoot(reach.access)).map(({ reach, key }) => notice(reach, key)),
    rest: named.filter(({ reach }) => !asGoodAsRoot(reach.access)).map(({ reach, key }) => notice(reach, key)),
  };
}

/** A note that a tool it can name still manages a container. */
const namesItsManager = (note: PlanNote) => note.reason === "managed_elsewhere" && (note.names[0] ?? "") !== "";

/** What a plan says of what else may run a container it takes on or replaces. */
function useManagedElsewhere(): (note: PlanNote, key: string) => Notice {
  const { t } = useLingui();
  return (note, key) => {
    const [tool = "", container = "", project = "", folder = ""] = note.names;
    const where = folder || t`the folder it runs from`;
    if (tool === "1Panel") {
      return {
        key,
        title: t`1Panel still manages ${container}`,
        detail: t`Leave it alone in 1Panel from now on, and never uninstall it there.`,
        more: t`It runs through the Compose project ${project}. Until Dockwell changes its image, anything done to it in 1Panel acts on this container. After that, 1Panel shows it in error, as it can't find the container. Leave that as it is: Start, Rebuild, Upgrade or editing its settings there starts a second copy, on the same folders and under the same name. Don't uninstall it in 1Panel, at either point: that deletes ${where}, which holds what this service mounts.`,
      };
    }
    return tool !== ""
      ? {
          key,
          title: t`${tool} still manages ${container}`,
          detail: t`Leave it alone in ${tool} from now on.`,
          more: t`It runs through the Compose project ${project}. Until Dockwell changes its image, what you do to it in ${tool} acts on this container. After that, starting or redeploying it there can start a second copy, on the same folders and under the same name. Before you remove it there, find out what that does to ${where}, as it may delete what this service mounts.`,
        }
      : {
          key,
          title: t`Something may still manage ${container}`,
          detail: t`Don't start its Compose project again.`,
          more: t`It came from the Compose project ${project}. Until Dockwell changes its image, whatever runs that acts on this container. After that, starting the project again starts a second copy, on the same folders and under the same name. If a panel or a script runs it, find out what its remove does to ${where} before you use it, as it may delete what this service mounts. If you ran docker compose yourself, don't run that file again.`,
        };
  };
}

/**
 * What a plan can't take back, worst first: what is as good as root on its
 * server, what data it takes away, and whether it may cut off access. They are
 * for the top of the plan, in the words the form used, and they are why it asks
 * for its fingerprint. They come from the plan as it is, so a plan undoing or
 * rolling back reads the same as a first deploy.
 */
/** What a restore replaces, and what stops for it, plainly: it's why the plan needs a person. */
function useRestoreNotices(): (restore: RestorePlan, name: string, key: string, server: string) => Notice[] {
  const { t, i18n } = useLingui();
  return (restore, name, key, server) => {
    const taken = restore.takenAt ? formatDateTime(timestampDate(restore.takenAt), i18n.locale) : "";
    const size = formatBytes(restore.sizeBytes, i18n.locale);
    const database = restore.database;
    const list = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(restore.stops);
    const out: Notice[] = [];
    if (restore.importFile !== "") {
      const target = restore.databaseName || name;
      const file = restore.importFile;
      out.push({
        key: `restore-${key}`,
        title: t`Imports ${file} into ${target} on ${server}`,
        detail: t`${target} is backed up first and put back if the import fails.`,
        more: t`Importing ${size}. The pre-import backup stays on ${server} for 7 days, and undoing restores it.`,
      });
    } else if (restore.intoNew) {
      // A new database, filled before it first starts: nothing that runs is touched (ADR 0106).
      const dump = restore.method === BackupMethod.DUMP;
      out.push({
        key: `restore-${key}`,
        title: dump
          ? t`Loads the dump from ${taken} into ${name} on ${server}`
          : t`Fills ${name} on ${server} with the copy from ${taken}`,
        detail: t`The database it was taken of keeps running as it is.`,
        more: dump
          ? t`${database} starts on its new volume and loads the dump, ${size}, before it first serves. If it won't load, Dockwell removes what this made.`
          : t`The copy is ${size}, unpacked into the new volume before it first starts. If that fails, Dockwell removes what this made.`,
      });
    } else if (restore.undoes !== "") {
      const target = restore.databaseName || name;
      out.push({
        key: `restore-${key}`,
        title: restore.databaseName
          ? t`${target} on ${server} goes back to what was there before`
          : t`Everything in ${name} on ${server} goes back to what was there before the restore`,
        detail: t`That's what the server kept on ${taken}, ${size}.`,
        more: restore.databaseName
          ? t`What's in ${target} now goes to a backup the server keeps for 7 days.`
          : t`What's in the volume now goes to a copy the server keeps for 7 days.`,
      });
    } else {
      // A title and one sentence, what stops in it; the rest is How this works (#793).
      const stopping = restore.stops.length > 0;
      const dump = restore.method === BackupMethod.DUMP;
      out.push({
        key: `restore-${key}`,
        title: dump
          ? t`Replaces ${name} on ${server} with the dump from ${taken}`
          : t`Replaces ${name} on ${server} with the copy from ${taken}`,
        detail: stopping
          ? plural(restore.stops.length, {
              one: `${list} stops while it loads, and what was made since goes.`,
              other: `${list} stop while it loads, and what was made since goes.`,
            })
          : t`What was made since goes.`,
        more: dump
          ? t`${database} starts anew on an empty volume and loads the dump, ${size}. Passwords go back to what they were. If it won't load, what's there now comes back. The server keeps a copy of that for 7 days, and undoing this puts it back.`
          : t`The copy is ${size}. The server keeps a copy of what's there now for 7 days, and undoing this puts it back.`,
      });
    }
    if (restore.method === BackupMethod.COPY_RUNNING) {
      out.push({
        key: `restore-running-${key}`,
        title: t`This copy was taken with the app running`,
        more: t`Files changed as they were read, so it can hold half a write, and the app may not start from it.`,
      });
    }
    // What stops is in the restore's own sentence, but for an undo's.
    if (restore.stops.length > 0 && restore.undoes !== "") {
      out.push({
        key: `restore-stops-${key}`,
        title: plural(restore.stops.length, {
          one: `${list} stops while this happens`,
          other: `${list} stop while this happens`,
        }),
        more: t`What stops starts again once the volume is restored. If the restore fails, what's there now goes back first.`,
      });
    }
    if (restore.writtenBy !== "") {
      const { writtenBy, runsOn } = restore;
      out.push({
        key: `restore-release-${key}`,
        amber: true,
        title: t`${writtenBy} wrote these files, and ${runsOn} runs on them now`,
        detail: t`Deploy ${writtenBy} first, or restore a dump instead.`,
        more: t`The database may not start on files from another release.`,
      });
    }
    return out;
  };
}

export interface RiskOptions {
  /** Opens the firewall rule sheet prefilled to keep a closing proxy port open. */
  onKeepProxyPort?: (port: string, ruleName: string, serverId: string) => void;
  /** Ports (such as "8443/tcp") already allowed by another edit in this change. */
  allowedPorts?: ReadonlySet<string>;
}

export function useRisks(plan: Plan | undefined, applied = false, options?: RiskOptions): Notice[] {
  const { t } = useLingui();
  const { servers: fleetServers } = useFleetView();
  const mayPlan = useMay()(ChangeService.method.proposeChange, { install: true }).allowed;
  const restoreNotices = useRestoreNotices();
  const { root } = useReaches(plan);
  const managed = useManagedElsewhere();
  const shownServer = (s: { serverId: string; serverName: string }) =>
    fleetServers?.find((f) => f.id === s.serverId)?.name || s.serverName;
  if (!plan) return [];
  const imageAction = dockerImageAction(plan);
  if (imageAction?.push) {
    return !applied && !imageAction.push.digestOnly && imageAction.bindings[0]?.expectAbsent
      ? [
          {
            key: "registry-tag",
            title: t`Another writer can claim this tag`,
            detail: t`The registry can accept another write between the final check and publication.`,
            amber: true,
          },
        ]
      : [];
  }
  if (imageAction) {
    return !applied && dockerImagePasskey(plan)
      ? [
          {
            key: "image-tag",
            title: t`This moves the tag`,
            detail: t`Both images and their other tags stay.`,
            amber: true,
          },
        ]
      : [];
  }
  const lifecycle = dockerLifecycle(plan);
  if (lifecycle) {
    return applied || !lifecycle.removeAnonymousVolumes
      ? []
      : [
          {
            key: "container-volumes",
            title: t`Anonymous volume data is deleted permanently`,
          },
        ];
  }
  if (cleansDocker(plan)) {
    if (applied || resumesDockerCleanup(plan)) return [];
    const removesVolumes = plan.resources.some((resource) =>
      resource.dockerMaintenance?.targets.some((target) => target.kind === DockerCleanupKind.VOLUME),
    );
    return [
      {
        key: "cleanup",
        title: t`Docker cleanup permanently removes the selected Docker artifacts`,
        ...(removesVolumes ? { detail: t`Volume data is deleted permanently and cannot be undone.` } : {}),
      },
    ];
  }
  // What a tool would delete leads, as acting on it there is what loses data, and it
  // can't wait below everything a plan of many services has to say.
  const out: Notice[] = [
    ...plan.notes.filter(namesItsManager).map((note, i) => managed(note, `managed-${i}`)),
    ...root,
  ];

  for (const note of plan.notes) {
    const atHetzner = note.reason === "database_retired_copy_cloud_delete";
    if (!atHetzner && note.reason !== "database_retired_copy_delete") continue;
    const [database, server, exportAdvice] = note.names;
    const volume = note.resource?.name;
    if (!database || !server || !volume) continue;
    out.push({
      key: `old-primary-${note.resource?.scope}/${volume}`,
      title: atHetzner
        ? t`Deleting ${server} at Hetzner destroys ${volume}, the old primary’s copy of ${database}`
        : t`Deletes ${volume}, the old primary’s copy of ${database} on ${server}`,
      detail: atHetzner
        ? exportAdvice === "export"
          ? t`The copy may contain writes missing from the new primary. Export it off the server first or keep the server.`
          : t`The copy may contain writes missing from the new primary. Keep the server to preserve the data.`
        : t`The copy may contain writes missing from the new primary. Export it first or keep the copy.`,
    });
  }

  // A fleet domain the plan leaves with no server shown to serve it in a family:
  // it applies only as Stop serving anyway (ADR 0147).
  if (!applied && plan.fleetOutage) {
    for (const note of plan.notes) {
      if (note.reason !== "fleet_outage") continue;
      const [domain = "", family = "", why = "", address = ""] = note.names;
      // Why, by the guard's reason, in the panel's words; its specifics, as the
      // control plane says them, under How this works.
      const words: Record<string, string> = {
        ipv6_unchecked: t`Dockwell can't check IPv6 from the control server, and no other server could look.`,
        by_hand: t`Dockwell doesn't read its DNS, so no server can be shown to serve it.`,
        not_seen: t`No other server's address is in its DNS as Dockwell read it just now.`,
        dns_unclear: t`Dockwell has no clear reading of its DNS, so no server can be shown in it.`,
        still_in_dns: t`Remove it from the domain's DNS first, or they get no answer there.`,
        dns_cached: t`It left DNS only just now, and caches may still hold it.`,
        no_server: t`No server would be left serving it.`,
        not_shown: t`No other server has passed two looks in a row in the last 15 s.`,
        no_upstream: t`No other server reaches a replica this change keeps.`,
        record_not_live: t`No other server's record is live at its DNS provider.`,
        record_unreadable: t`Dockwell can't read its records at the DNS provider.`,
        record_unresolved: t`A write to its records hasn't been answered yet.`,
        no_address: t`No other server has an address of that family.`,
        entry_unknown: t`Dockwell cannot verify the reserved IP holder at DigitalOcean.`,
        entry_busy: t`No other proven server has room for the DigitalOcean reserved IP.`,
        no_target: t`No server left eligible for its Hetzner entry is shown to serve it.`,
        released: t`Dockwell stops keeping its records, so no server can be shown to serve it.`,
        uncertain: t`Dockwell can't tell whether its records are live, and no other server is shown to serve it.`,
      };
      const said = words[why];
      out.push({
        key: `fleet-outage-${domain}-${family}-${why}-${address}`,
        title: address
          ? t`Visitors may still be sent to ${address} for ${domain}`
          : t`This leaves ${domain} without a server on ${family}`,
        detail: said ?? <MachineWords>{note.message}</MachineWords>,
        ...(said ? { more: <MachineWords>{note.message}</MachineWords> } : {}),
      });
    }
  }

  for (const server of plan.servers) {
    for (const step of server.steps) {
      const name = step.resource?.name ?? step.resourceId;
      const key = `${server.serverId}/${step.resourceId}`;
      const serverShown = shownServer(server);
      if (step.restore) {
        out.push(...restoreNotices(step.restore, name, key, serverShown));
      } else if (step.keptPaths.length > 0) {
        const paths = step.keptPaths.join(", ");
        out.push({
          key: `data-${key}`,
          title: t`${name} loses what its image keeps at ${paths}`,
          more: t`The server keeps that data for 7 days, and undoing this brings it back. After that it is gone.`,
        });
      } else if (keepsData(step)) {
        // A deleted volume or SQL database stays backed up on its server for 7 days, so undo brings it back until then.
        out.push({
          key: `data-${key}`,
          amber: true,
          title: t`${serverShown} keeps ${name}'s data for 7 days, then deletes it`,
          detail: t`Undoing this brings it back until then.`,
        });
      } else if (step.destroysData) {
        out.push({
          key: `data-${key}`,
          title: t`${name} loses its data on ${serverShown}`,
          detail: t`Back it up first if you need it: undo may not bring it back.`,
        });
      }
      // Only a person can say whether this data can take it, so it needs one.
      const rollout = step.rollout;
      if (rollout?.rolling && rollout.chosen) {
        const shared = [...rollout.volumes, ...rollout.paths, ...rollout.imageData, ...rollout.cantTell].join(", ");
        out.push({
          key: `writers-${key}`,
          // What it can do to the data is the fact to weigh, so it's in the title.
          title: t`Two containers may write to ${shared}, which can corrupt a database`,
          detail: t`Apply this only if the app can take it.`,
          more: t`${name}'s rollout order says to start first, so the old and new containers both write there for as long as this takes.`,
        });
      }
      if (step.warnings.includes(PlanWarning.MAY_LOCK_OUT) && !applied) {
        out.push({
          key: `lock-${key}`,
          title: t`This may cut off access to ${server.serverName}`,
          detail: t`Check that you have another way in, such as your provider's console, before you apply it.`,
        });
      }
      if (step.closes.length > 0) {
        const closes = step.closes.join(", ");
        out.push({
          key: `closes-${key}`,
          amber: true,
          title: t`Ports this plan would close on ${server.serverName}`,
          detail: t`Add a rule for any of these ports you want to keep open: ${closes}.`,
        });
      }
      // Who SSH stays open from, by name: a pin holds only while its address does.
      const stays = step.stays;
      if (stays && stays.sshPorts.length > 0 && !applied) {
        const from = [...stays.pinned, ...stays.allowed].join(", ");
        const ports = stays.sshPorts.join(", ");
        out.push({
          key: `stays-${key}`,
          amber: true,
          title: from
            ? t`SSH on ${server.serverName} stays open only from ${from}`
            : t`SSH on ${server.serverName} stays open from nowhere`,
          detail: t`To keep it open from more, add a rule that allows port ${ports} first.`,
          more: t`If your address isn't one of these, or stops being one, SSH closes to you, and no timer catches that later.`,
        });
      }
      if (stays?.sshSessionsCovered.length && !applied) {
        const peers = stays.sshSessionsCovered.join(", ");
        out.push({
          key: `ssh-sessions-${key}`,
          amber: true,
          title: t`This deny covers addresses with open SSH sessions on ${server.serverName}`,
          detail: t`${peers} stay connected. Check that you can reconnect before you keep the change.`,
        });
      }
      if (stays && stays.tunnels.length > 0 && !applied) {
        const tunnels = stays.tunnels.join(", ");
        out.push({
          key: `tunnels-${key}`,
          amber: true,
          title: t`No rule allows the WireGuard tunnel ${tunnels} on ${server.serverName}`,
          detail: t`Keep a rule that allows the tunnel's UDP port.`,
          more: t`Deny everything else drops the tunnel's next handshake, and SSH over it with it, though it passes the test while the tunnel is up.`,
        });
      }
      // A jail bans whoever keeps failing to sign in, whoever they are: the
      // person applying it too, and for what they failed before it applied.
      if (step.sshPortMove && !applied) {
        const { fromPort, toPort, firewallRules, fail2ban } = step.sshPortMove;
        const rules = firewallRules.join(", ");
        out.push({
          key: `ssh-port-${key}`,
          amber: false,
          title: t`Move SSH from port ${fromPort} to ${toPort}`,
          detail: fail2ban ? t`Move the fail2ban sshd jail with the listener.` : "",
          more: rules ? t`Change TCP port ${fromPort} to ${toPort} in firewall rules ${rules}.` : undefined,
        });
      }
      if (step.resource?.kind === "fail2ban.jail" && step.action !== PlanAction.DELETE && !applied) {
        const jail = step.jail;
        const never = (jail?.neverBans ?? []).join(", ");
        const exposed = (jail?.signedInNotIgnored ?? []).join(", ");
        // Undo puts the jail back as it was, and a ban stays where fail2ban made it.
        const lifting = t`Undoing this, or removing the jail, doesn't lift a ban already made: sign in from another address or your provider's console, and run fail2ban-client unban with the address.`;
        const counts = t`fail2ban counts the failures from just before this applies, so a ban can land as it does.`;
        if (jail?.ignoresEverything) {
          out.push({
            key: `bans-${key}`,
            amber: true,
            title: t`This jail ignores every address on ${server.serverName}, so it bans nobody`,
            detail: t`Take out the range that covers everything for it to ban anyone.`,
            more: t`It never bans ${never}.`,
          });
        } else if (exposed) {
          out.push({
            key: `bans-${key}`,
            amber: true,
            title: t`This jail can ban ${exposed}, signed in to ${server.serverName} over SSH now`,
            detail: t`Add it to what the jail never bans first, or apply this knowing it.`,
            more: t`It never bans ${never}. ${counts} ${lifting}`,
          });
        } else if (jail) {
          out.push({
            key: `bans-${key}`,
            amber: true,
            title: t`This jail never bans ${never} on ${server.serverName}`,
            detail: t`It bans any other address that keeps failing to sign in, yours included.`,
            more: t`${counts} ${lifting}`,
          });
        } else {
          out.push({
            key: `bans-${key}`,
            amber: true,
            title: t`This jail can ban your own address on ${server.serverName}`,
            detail: t`It never bans the server itself or the control server.`,
            more: t`${counts} ${lifting}`,
          });
        }
      }
    }
  }
  if (!applied) {
    for (const [i, note] of plan.notes.entries()) {
      if (note.reason !== "firewall_proxy_ports_closed") continue;
      const name = note.resource?.name ?? "";
      const serverId = note.resource?.scope ?? "";
      const ports = note.names.join(", ");
      const openable =
        mayPlan && options?.onKeepProxyPort ? note.names.filter((port) => !options.allowedPorts?.has(port)) : [];
      out.push({
        key: `proxy-ports-closed-${i}`,
        amber: true,
        title: t`${name} no longer keeps ${ports} open`,
        detail: (
          <>
            <MachineWords>{t`The blocked addresses can't reach ${ports}.`}</MachineWords>
            {openable.length > 0 ? (
              <span className="plan-risk-actions">
                {openable.map((port) => (
                  <Button
                    key={port}
                    size="sm"
                    variant="secondary"
                    onClick={() => options?.onKeepProxyPort?.(port, name, serverId)}
                  >
                    <Trans>Keep {port} open</Trans>
                  </Button>
                ))}
              </span>
            ) : null}
          </>
        ),
      });
    }
  }
  // A removal says what it does to the server itself, which nothing puts back (ADR 0090).
  const removes = plan.removes;
  if (removes) {
    const name = removes.serverName;
    out.push({
      key: "removes",
      title: t`${name} leaves the fleet for good`,
      // When it's revoked is the switch's to say, just above (#800).
      detail: t`Its agent is refused from then on.`,
    });
  }
  // A plan that says it destroys data, with no step of it to say which.
  if (out.length === 0 && plan.destructive) {
    out.push({
      key: "destructive",
      title: t`This plan destroys data, may cut off access, or lets two containers write to one place`,
      detail: t`Undo may not bring everything back.`,
    });
  }
  return out;
}

/**
 * What a failed plan left in the data, when it took no backup: a rollback puts back
 * what runs, and whatever ran meanwhile may have changed what that runs on.
 */
export function useDataLeft(
  plan: Plan | undefined,
  progress: readonly StepProgress[],
): Omit<Notice, "key"> | undefined {
  const { t } = useLingui();
  // A backup changes no data, and one that failed stopped everything after it.
  const backups = (plan?.servers ?? []).flatMap((server) =>
    server.steps.filter((step) => step.backupFirst).map((step) => `${server.serverId}/${step.resourceId}`),
  );
  const ranPast = progress.some((step) => step.startTime && !backups.includes(`${step.serverId}/${step.resourceId}`));
  const backedUp = plan?.notes.some((note) => note.reason === "backup_first");
  if (backedUp && !ranPast) return undefined;
  if (backedUp || plan?.notes.some((note) => note.reason === "undo_backup_first")) {
    return {
      title: t`The data stays as it is now`,
      detail: t`Check that the app reads its data, and restore the backup taken first if it doesn't.`,
      more: t`What ran before this failed may have changed the data, such as with a migration, and the version that runs now may refuse it or misread it.`,
    };
  }
  if (!plan?.notes.some((note) => ["no_backup", "undo_no_backup", "unbacked_move"].includes(note.reason)))
    return undefined;
  return {
    title: t`No backup was taken, and the data stays as it is now`,
    detail: t`Check that the app reads its data, and restore a backup of your own if it doesn't.`,
    more: t`What ran before this failed may have changed the data, such as with a migration, and the version that runs now may refuse it or misread it.`,
  };
}

/**
 * What a person should know before applying a plan, which stops nobody: a folder
 * of the server's that an app reaches, a rollback leaving a service's data as it
 * is, or a Compose variable written where anyone can read it. The API says a
 * note in its own message; the panel has its own words for the reasons it knows,
 * so they translate, and leads with the fact of any it doesn't.
 */
export function useWarnings(plan: Plan | undefined, applied = false, serving: readonly string[] = []): Notice[] {
  const scheduleWords = useScheduleWords();
  const { t, i18n } = useLingui();
  const managed = useManagedElsewhere();
  const mesh = useMeshWords();
  const words = useChangeWords();
  const agentBehind = useAgentBehind();
  const mayUpdateAgents = useMayUpgradeAgents();
  const fleetServers = useSharedFleetView()?.servers;
  const list = (names: readonly string[]) =>
    new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(names);
  const { rest } = useReaches(plan);
  const rollouts = useRolloutLines(plan);
  // Going back is when this is news. Any other plan says it among what it means.
  const rollingBack = plan?.intent?.kind === IntentKind.ROLL_BACK;
  // One a tool still manages leads the plan, as a person acts on it first.
  const worthWarning = (plan?.notes ?? [])
    // A redirect sent back is said in the cache line, and new checks in the asides.
    .filter((note) => !((note.reason === "drain_service" || note.reason === "drain_stop") && note.names.length >= 3))
    .filter((note) => note.reason !== "redirect_reversed" && note.reason !== "route_check")
    // Said as a risk, at the top of the plan (ADR 0147).
    .filter((note) => note.reason !== "fleet_outage")
    .filter((note) => (note.reason !== "volumes_stay" || rollingBack) && !namesItsManager(note))
    .sort((a, b) => Number(b.reason === "managed_elsewhere") - Number(a.reason === "managed_elsewhere"));
  const notes = worthWarning.map((note, i): Notice => {
    const key = `note-${i}`;
    const name = note.resource?.name ?? "";
    switch (note.reason) {
      case "reserved_ip_price":
        return {
          key,
          title: t`DigitalOcean lists a reserved IP as free while it's assigned to a Droplet, and $5.00 a month while it isn't. It's billed until Dockwell deletes it.`,
        };
      case "reserved_ip_risk":
        return {
          key,
          title: t`DigitalOcean gives a reserved IP no name or tag. If it's deleted outside Dockwell and the same address is reserved again in this account, Dockwell can't tell them apart.`,
        };
      case "reserved_ip_traffic":
        return {
          key,
          title: t`IPv4 visitors reach one server through the reserved IP. IPv6 visitors keep their direct records. Moving it to another server can interrupt IPv4 connections.`,
        };
      case "reserved_ip_move": {
        const [from, to] = note.names;
        return {
          key,
          title: t`The reserved IP moves from ${from} to ${to} as this applies. IPv4 visitors may get no answer until DigitalOcean finishes the move.`,
        };
      }
      case "reserved_ip_release": {
        const [ip] = note.names;
        return {
          key,
          title: t`Stop managing ${ip} without changing it at DigitalOcean. DigitalOcean lists $5.00 a month while unassigned.`,
        };
      }
      case "reserved_ip_keep":
      case "reserved_ip_delete": {
        const [ip] = note.names;
        return {
          key,
          title:
            note.reason === "reserved_ip_keep"
              ? t`Restore healthy direct records and wait 60 s. Unassign ${ip} and keep it at DigitalOcean. DigitalOcean lists $5.00 a month while unassigned.`
              : t`Restore healthy direct records, wait 60 s for cached lookups, then unassign and delete ${ip} at DigitalOcean.`,
        };
      }
      case "drain_events": {
        const [host, ...sources] = note.names;
        const what =
          sources.length === 2
            ? t`Activity and the audit log`
            : sources.includes("activity")
              ? t`Activity`
              : t`the audit log`;
        return { key, title: t`The control server sends ${what} to ${host}` };
      }
      case "drain_split":
        return { key, title: t`Two drains share this connection, one for the control server and one for the agents.` };
      case "drain_limits": {
        const [host, limit, what] = note.names;
        if (!host || !limit) return { key, title: note.message };
        const pace = formatDrainPace(Number(limit), i18n.locale);
        if (what === "metrics")
          return {
            key,
            title: t`Send metrics to ${host}`,
            detail: t`Each server holds the key and sends each minute.`,
          };
        return {
          key,
          title: what === "both" ? t`Send logs and metrics to ${host}` : t`Send logs to ${host}`,
          detail: t`Each server holds the key and sends up to ${pace}.`,
        };
      }
      case "drain_series": {
        const [total, servers, hosts, apps] = note.names.map(Number);
        if (!servers) return { key, title: note.message };
        return { key, title: seriesWords({ total: total ?? 0, servers, hosts: hosts ?? 0, apps: apps ?? 0 }) };
      }
      case "drain_custom_metrics": {
        const total = Number(note.names[0] ?? 0);
        return { key, title: customMetricWords(total) };
      }
      case "drain_best_effort":
        return {
          key,
          title: t`Syslog has no receipt`,
          detail: t`Lines in flight when the connection drops can be lost.`,
        };
      case "drain_server":
      case "drain_server_stop": {
        // A server's own source, then the servers it's read on (ADR 0141 slice 4a).
        const [source = "", ...servers] = note.names;
        const on = list(servers);
        const sending = note.reason === "drain_server";
        switch (source) {
          case "dockwell-logs":
            return {
              key,
              title: sending ? t`Send Dockwell's own logs from ${on}` : t`Stop sending Dockwell's own logs from ${on}`,
            };
          case "system-log":
            return {
              key,
              title: sending ? t`Send the system log from ${on}` : t`Stop sending the system log from ${on}`,
            };
          case "unmanaged-logs":
            return {
              key,
              title: sending
                ? t`Send logs of containers Dockwell didn't make from ${on}`
                : t`Stop sending logs of containers Dockwell didn't make from ${on}`,
            };
          case "access-logs":
            return { key, title: sending ? t`Send access logs from ${on}` : t`Stop sending access logs from ${on}` };
        }
        return { key, title: note.message };
      }
      case "drain_unmasked":
        return {
          key,
          title: t`Dockwell doesn't know these containers' secrets`,
          detail: t`Their lines are sent unmasked.`,
        };
      case "drain_access": {
        const [addresses, queries] = note.names;
        return {
          key,
          title:
            addresses === "full" ? t`Client addresses are sent whole` : t`Client addresses are cut to their /24 or /48`,
          detail:
            queries === "on"
              ? t`Query strings are sent, less setup keys and sign-in codes.`
              : t`Query strings are left off.`,
        };
      }
      case "git_hook_source_changed":
        return {
          key,
          title: t`Deploy on push turns off for this source.`,
          detail: note.names[0] === "gitlab" ? t`Dockwell removes the webhook from GitLab.` : undefined,
        };
      case "git_hook_resume": {
        const [action, project, connection] = note.names;
        return {
          key,
          title: `${project} · ${connection}`,
          detail: gitHookResumeEffect(action ?? "", project ?? "", i18n),
        };
      }
      case "git_hook_lifecycle": {
        const [action, mode] = note.names;
        const managed = mode === "gitlab";
        switch (action) {
          case "create":
            return {
              key,
              title: managed
                ? t`Dockwell registers a GitLab webhook with SSL verification.`
                : t`Pushes to the app's branch can plan a deploy.`,
            };
          case "rotate":
            return {
              key,
              title: managed
                ? t`Dockwell replaces the secret on the GitLab webhook.`
                : t`The old secret stops working. Copy the new secret to the repository webhook.`,
            };
          default:
            return {
              key,
              title: managed
                ? t`Dockwell stops accepting pushes and removes the webhook from GitLab.`
                : t`Dockwell stops accepting pushes at this hook URL.`,
            };
        }
      }
      case "automatic_update_catch_up": {
        const [delay, reboot] = note.names;
        return {
          key,
          title: delay ? t`Updates can run within ${delay} of applying` : t`Updates can run soon after applying`,
          detail: reboot === "true" ? t`The server may reboot afterward.` : undefined,
        };
      }
      case "automatic_update_unmanaged_time": {
        const [slot, zone = ""] = note.names;
        return {
          key,
          title: t`The current update time stays in effect without Dockwell management`,
          detail: slot ? scheduleWords(slot, zone) : undefined,
        };
      }
      case "automatic_update_unmanaged_reboot": {
        const [setting, zone = ""] = note.names;
        return {
          key,
          title: t`The resulting reboot setting stays in effect without Dockwell management`,
          detail: setting ? scheduleWords(setting, zone) : undefined,
        };
      }
      case "automatic_update_reboot_next_day":
        return { key, title: t`Reboot may wait until the next day` };
      case "automatic_update_drift":
        return { key, title: t`Changed outside Dockwell`, detail: list(note.names) };
      case "automatic_update_kept_files":
        return { key, title: t`Keeps settings edited outside Dockwell`, detail: list(note.names) };
      case "automatic_update_timer_defaults":
        return { key, title: t`Restores the distribution’s catch-up and delay settings` };
      case "automatic_update_delay": {
        const delay = note.names[0];
        if (!delay) break;
        return { key, title: t`The timer keeps its delay of up to ${delay}` };
      }
      case "automatic_update_reboot_off":
        return { key, title: t`Turns off automatic reboots after package updates` };
      case "automatic_update_reboot": {
        const [time, zone = ""] = note.names;
        if (!time) break;
        const when = scheduleWords(time, zone);
        return { key, title: t`When updates need a reboot, the server goes offline at ${when}` };
      }
      case "database_retired_copy_kept": {
        const server = note.names[0];
        if (!server) break;
        return {
          key,
          title: t`Keeps the old database volume on ${server}`,
          detail: t`The copy may contain writes missing from the new primary.`,
        };
      }
      case "database_failover_rebuild": {
        const [standby, primary] = note.names;
        if (!standby || !primary) break;
        return {
          key,
          title: t`Seeds a fresh standby on ${standby} from ${primary}`,
        };
      }
      case "database_failover_rebuild_space": {
        const [server, freeBytes, needBytes, keptBytes] = note.names;
        if (!server || !freeBytes || !needBytes) break;
        const free = formatBytes(BigInt(freeBytes), i18n.locale);
        const need = formatBytes(BigInt(needBytes), i18n.locale);
        const kept = keptBytes === undefined ? undefined : formatBytes(BigInt(keptBytes), i18n.locale);
        return {
          key,
          title: t`${server} has ${free} free and the new standby needs about ${need}`,
          detail: kept === undefined ? undefined : t`The old primary’s data stays on ${server} and takes up ${kept}.`,
        };
      }
      // When the standby last replayed a write, as an instant, worded when the plan is read,
      // so a plan reviewed hours later still says the real age (#1206 audit's re-check, N3).
      case "postgres_replica_freshness": {
        const [replayed = "", position = ""] = note.names;
        const at = replayed ? new Date(replayed) : undefined;
        if (!at || Number.isNaN(at.getTime())) break;
        return {
          key,
          title: <When at={at}>{(when) => t`The standby last replayed a write ${when}`}</When>,
          detail: position ? t`Last WAL position received: ${position}.` : undefined,
        };
      }
      case "postgres_replica_wal_limit_lowered": {
        const [primary, current, limit] = note.names;
        if (!primary || !current || !limit) break;
        return {
          key,
          title:
            current === "-1"
              ? t`Lowers slot retention on ${primary} from unlimited to ${limit} MiB for every standby`
              : t`Lowers slot retention on ${primary} from ${current} to ${limit} MiB for every standby`,
          detail: t`If a slot loses required WAL, remove its replica and add it again.`,
        };
      }
      case "postgres_replica_wal_limit": {
        const limit = note.names[2];
        if (!limit) break;
        return {
          key,
          title: t`Caps slot retention on the primary's WAL disk at ${limit} MiB at checkpoints`,
          detail: t`If a slot loses required WAL, remove its replica and add it again.`,
        };
      }
      case "database_failover_async": {
        const [limit, lease] = note.names;
        return {
          key,
          amber: true,
          title:
            limit && lease
              ? t`Automatic failover uses a ${limit} s limit on sampled replication lag`
              : t`Recent writes can be lost`,
          detail: lease
            ? t`Writes can be lost between samples and until the old primary's ${lease} s lease expires.`
            : t`Writes can be lost between samples and until the old primary's lease expires.`,
        };
      }
      case "database_failover_cache_async": {
        const [lease] = note.names;
        return {
          key,
          amber: true,
          title: t`The backlog limit applies to the last sample`,
          detail: lease
            ? t`Writes can be lost until the old primary's ${lease} s lease expires.`
            : t`Writes can be lost until the old primary's lease expires.`,
        };
      }
      case "automatic_failover_data_loss": {
        const [primary, , , , mode, bound] = note.names;
        if (!primary) break;
        return {
          key,
          amber: true,
          title:
            mode === "sync" ? t`Synchronous replication lost zero committed writes.` : failoverLossWords(i18n, bound),
          detail: t`Automatic failover is off until you rebuild ${primary} as a replica.`,
        };
      }
      case "database_failover_sync":
        return {
          key,
          amber: true,
          title: t`Synchronous failover protects writes once confirmed`,
          detail: t`No committed writes are lost once the standby confirms synchronous replication, but every write waits on it and stalls if it goes down.`,
        };
      case "database_failover_sync_rtt": {
        const [primary, standby, ms] = note.names;
        if (!primary || !standby || !ms) break;
        return {
          key,
          amber: true,
          title: t`Every write waits one ${ms} ms round trip between ${primary} and ${standby}`,
          detail: t`Synchronous mode waits for ${standby} to flush every commit before acknowledging it.`,
        };
      }
      case "database_failover_sync_standby_maintenance": {
        const [primary, standby, dbName] = note.names;
        if (!primary || !standby) break;
        return {
          key,
          amber: true,
          title: t`Writes on ${primary} wait until ${standby} is back`,
          detail: dbName ? t`Synchronous failover for ${dbName} is on.` : t`Synchronous failover is on.`,
        };
      }
      case "database_failover_sync_commit_override": {
        if (!note.names.length) break;
        const items = note.names.map((raw) => {
          const parts = raw.split("|");
          if ((parts[0] === "db" || parts[0] === "role") && parts.length === 3) {
            const [, name, value] = parts;
            return t`${name} (${value})`;
          }
          if (parts[0] === "role_db" && parts.length === 4) {
            const [, role, db, value] = parts;
            return t`${role} on ${db} (${value})`;
          }
          if (parts[0] === "cluster" && parts.length === 3) {
            const [, , value] = parts;
            return t`cluster (${value})`;
          }
          return raw;
        });
        return {
          key,
          amber: true,
          title: t`PostgreSQL overrides synchronous_commit`,
          detail: t`Writes for ${list(items)} can be lost on failover.`,
        };
      }
      case "database_failover_sync_needs_upgrade": {
        const [server] = note.names;
        if (!server) break;
        return {
          key,
          amber: true,
          title: t`${server}'s agent cannot clear PostgreSQL's synchronous setting`,
          detail: t`Upgrade the agent on ${server} so Dockwell clears synchronous_standby_names automatically.`,
        };
      }
      case "mesh_paths_on_apply":
        return {
          key,
          title: t`After you apply, Dockwell tests the approved endpoints and connects servers as their paths pass`,
        };
      case "mesh_probe_candidate": {
        const [server = "", kind = "", endpoint = ""] = note.names;
        const path = mesh.path(kind);
        return { key, title: t`Allow private network tests to ${server} at ${endpoint} over ${path}` };
      }
      case "mesh_skipped": {
        if (note.from !== "no_tested_path") break;
        const [server = ""] = note.names;
        return {
          key,
          title: t`No tested path connects ${server} to another server`,
          detail: t`Check the upstream UDP firewall or review an endpoint override.`,
        };
      }
      case "mesh_relay": {
        const [server = "", port = ""] = note.names;
        if (!server) break;
        return port
          ? { key, title: t`Route encrypted traffic through ${server} on UDP ${port}` }
          : {
              key,
              title: t`Select ${server} for future relay paths`,
              detail: t`No pair has passed both relay tests yet.`,
            };
      }
      case "mesh_tailnet_mtu": {
        if (!note.names.length) break;
        const [mtu] = note.names;
        return {
          key,
          title: t`Use MTU ${mtu} on updated mesh interfaces and new automatic bridges for Tailscale`,
          detail: t`Existing bridges keep their settings.`,
        };
      }
      case "mesh_pair_duplicate_key":
      case "mesh_pair_unreachable":
      case "mesh_path_changed":
      case "mesh_pair_path": {
        const path = note.meshPath;
        if (!path) break;
        const { firstServer, secondServer, relayServer } = path;
        if (note.reason === "mesh_pair_duplicate_key") {
          return {
            key,
            title: t`${firstServer} and ${secondServer} share a WireGuard public key`,
            detail: t`Give each agent its own identity.`,
          };
        }
        const tests = path.tests.map(mesh.evidence).join(" · ");
        if (!path.kind) {
          return {
            key,
            title: t`No tested path connects ${firstServer} and ${secondServer}`,
            detail: tests,
            more: t`Check the upstream UDP firewall or review an endpoint override.`,
          };
        }
        const kind = mesh.path(path.kind);
        if (note.reason === "mesh_path_changed") {
          const describe = (kind: string, endpoints: string[]) =>
            [mesh.path(kind), endpoints.join(" · ")].filter(Boolean).join(" · ");
          const before = path.previousKind ? describe(path.previousKind, path.previousEndpoints) : t`no path`;
          const after = describe(path.kind, path.endpoints);
          return {
            key,
            title: t`${firstServer} and ${secondServer} changed from ${before} to ${after}`,
            detail: tests,
          };
        }
        const title = relayServer
          ? t`${firstServer} and ${secondServer} will relay through ${relayServer}`
          : t`${firstServer} and ${secondServer} will use ${kind}`;
        return { key, title, detail: [path.endpoints.join(" · "), tests].filter(Boolean).join(" · ") };
      }
      // A domain served from every server, or not from some of them (ADR 0120). Each names the domain first.
      // A server down or waiting for its agent is added once it's back, so it's a quiet line among the
      // plan's notes (useAsides), not a warning to act on (#1049, D3).
      case "fleet_ingress_old_agent": {
        const [domain = "", server = "", id = ""] = note.names;
        if (!server) break;
        // Where its agent is known to be behind, the fix is upgrading it, one step away, as a fleet action.
        const update = id && mayUpdateAgents && agentBehind(id);
        return {
          key,
          server,
          title: t`${server} can't serve fleet addresses, so it won't serve ${domain}`,
          detail: update ? (
            <UpgradeAgentTextLink serverId={id} />
          ) : (
            t`Check its network privileges, then plan this again.`
          ),
        };
      }
      case "fleet_ingress_unreached": {
        const [, server = "", service = "", where = ""] = note.names;
        if (!where) break;
        return {
          key,
          server,
          title: t`${server} won't serve ${where}`,
          detail: t`It isn't on the private network and runs no replica of ${service}.`,
        };
      }
      case "fleet_local_only": {
        const [domain = ""] = note.names;
        return {
          key,
          title: t`Some of these servers send ${domain} only to their own replicas`,
          detail: t`The private network is off on them.`,
        };
      }
      case "owner_dns":
        return {
          key,
          title: t`You keep the records`,
          detail: t`Dockwell checks public DNS and proves the certificate by HTTP on every ingress.`,
        };
      case "owner_dns_old_agent": {
        const [server] = note.names;
        return { key, title: t`Update the agent on ${server}, then plan this again` };
      }
      case "owner_dns_join": {
        const [domain, server, ip] = note.names;
        return { key, title: t`Add ${ip} to ${domain}'s DNS.`, detail: t`Until you do, ${server} serves no visitors.` };
      }
      case "owner_dns_leaving": {
        const [domain, server, ip] = note.names;
        return {
          key,
          title: t`${server} keeps serving ${domain} until DNS stops pointing at it, then stops.`,
          detail: t`Remove ${ip} from ${domain}'s DNS.`,
        };
      }
      case "owner_dns_off_mesh": {
        const [domain, server, ip] = note.names;
        return {
          key,
          title: t`${server} isn't on the private network, so it stops serving ${domain} as soon as it leaves.`,
          detail: t`Visitors DNS sends to ${ip} get no answer. Remove it from ${domain}'s DNS first.`,
        };
      }
      case "owner_dns_stop": {
        const [, ip] = note.names;
        return { key, title: t`Visitors DNS still sends to ${ip} get no answer.` };
      }
      case "owner_dns_remove": {
        const [domain, ip] = note.names;
        return { key, title: t`Remove ${ip} from ${domain}'s DNS first, or visitors sent there get no answer` };
      }
      // When visitors stop being sent to a server a change takes off a fleet
      // domain, and a rollback that keeps a domain's servers (ADR 0147).
      case "fleet_cache_window": {
        const [domain = "", server = "", ttl = ""] = note.names;
        if (!domain || !server) break;
        const seconds = Number(ttl);
        const window =
          seconds >= 3600 && seconds % 3600 === 0
            ? plural(seconds / 3600, { one: "# hour", other: "# hours" })
            : seconds >= 60
              ? plural(Math.ceil(seconds / 60), { one: "# minute", other: "# minutes" })
              : plural(seconds, { one: "# second", other: "# seconds" });
        return {
          key,
          title: t`${server} stops serving ${domain} as this applies`,
          detail:
            ttl === ""
              ? t`Cloudflare stops sending visitors to ${server} once its record comes out.`
              : t`Visitors may still be sent to it until its record comes out, and for up to ${window} after as caches expire.`,
        };
      }
      case "fleet_rollback_kept": {
        const [domain = ""] = note.names;
        if (!domain) break;
        return {
          key,
          title: t`${domain} keeps its servers as they are`,
          detail: t`Rolling it back would leave it with no server shown to serve it.`,
        };
      }
      case "owner_dns_departed": {
        const [domain, server] = note.names;
        return { key, title: t`DNS no longer points ${domain} at ${server}, so it stops serving the domain` };
      }
      // A server that joins a fleet domain (ADR 0145): where its records come from,
      // and the addresses to point a domain Dockwell doesn't keep at, to copy.
      case "ingress_join_records": {
        const [domain, server] = note.names;
        return { key, title: t`${server}'s records are written once it serves ${domain} with its certificate.` };
      }
      case "ingress_join_by_hand": {
        const [domain = "", server = "", ...addresses] = note.names;
        return {
          key,
          title: t`Point ${domain} at ${server} too.`,
          detail: <ByHandActions addresses={addresses} connected />,
        };
      }
      case "owner_dns_waits_key": {
        const [domain, server] = note.names;
        return {
          key,
          title: t`${server} waits for ${domain}'s certificate.`,
          detail: t`Once an install admin sends it, Traffic path gives the record to add.`,
        };
      }
      case "owner_dns_return_waits_key": {
        const [domain, server] = note.names;
        return {
          key,
          title: t`${server} is back, and waits for ${domain}'s certificate.`,
          detail: t`Send it from Traffic path.`,
        };
      }
      case "fleet_records_by_hand": {
        // After the domain, "zone" where a connected zone holds it, then the addresses to point it at (#1049, D3).
        const [domain = "", zone = "", ...addresses] = note.names;
        return {
          key,
          title: t`Dockwell doesn't keep ${domain}'s DNS`,
          detail: <ByHandActions addresses={addresses} connected={zone === "zone"} />,
        };
      }
      case "firewall_access_order": {
        const [server] = note.names;
        return { key, title: t`Firewall edits on ${server} that widen access run first to keep the server reachable` };
      }
      case "firewall_all_ports":
        return { key, title: t`${name} now covers every port for its selected protocols and addresses`, amber: true };
      case "firewall_all_ports_except_proxy": {
        const ports = note.names.join(", ");
        return {
          key,
          title: t`${name} now covers every port except ${ports} for its selected protocols and addresses`,
          amber: true,
        };
      }
      case "route_moves_dns": {
        // A route followed its replica, and Dockwell doesn't keep the domain's record (ADR 0118).
        const [domain = "", ...to] = note.names;
        const where = list(to);
        return {
          key,
          amber: true,
          title: t`${domain} moves to ${where}, and its DNS record still points at the server it leaves`,
          detail: (
            <Link to="/settings/integrations">
              <Trans>Have Dockwell keep its record</Trans>
            </Link>
          ),
        };
      }
      case "managed_elsewhere":
        return managed(note, key);
      case "provider_serves_every_project": {
        const zones = list(note.names.slice(1));
        return {
          key,
          title: t`${name} serves every project, including new ones`,
          detail: t`Developers can publish names in ${zones} and prove the names they publish there by DNS.`,
        };
      }
      case "provider_serves_selected_projects":
        return {
          key,
          title: t`${name} no longer serves every project`,
          detail: t`New projects need an admin to add them before they can publish names through it.`,
        };
      case "provider_stops_serving": {
        const project = note.names[1] ?? "";
        const domains = list(note.names.slice(2));
        return {
          key,
          title: t`${name} no longer serves ${project}`,
          ...(domains
            ? {
                detail: t`DNS records for ${domains} stay in place. To edit those routes while they publish here, ask an admin to restore access. Certificates proved through this provider may stop renewing.`,
              }
            : {}),
        };
      }
      case "workload_stops":
        return {
          key,
          title: t`Stops on every placed server`,
          detail: t`Health checks pause. Routes lose their backend. Apps that use this workload may lose access.`,
        };
      case "workload_starts":
        return {
          key,
          title: t`Starts on every placed server`,
          detail: t`Health checks resume and routes can serve the workload again. Dependent apps keep running.`,
        };
      case "workload_pauses":
        return {
          key,
          title: t`Pauses on every placed server`,
          detail: t`Health checks pause and its service routes answer 503 while it is paused. Host-port routes and existing connections may stall.`,
        };
      case "workload_unpauses":
        return {
          key,
          title: t`Unpauses on every placed server`,
          detail: t`Health checks resume and routes can serve the workload again.`,
        };
      case "workload_routes":
        return { key, title: t`Routes`, detail: list(note.names) };
      case "workload_dependants":
        return { key, title: t`Dependency links`, detail: list(note.names) };
      case "restore_stopped_database": {
        const database = note.names[0] ?? "";
        return { key, title: t`${database} runs only while the dump loads, then stops again.` };
      }
      case "stays_paused": {
        const name = note.resource?.name ?? "";
        return { key, title: t`${name} stays paused`, detail: t`Use Unpause to run it.` };
      }
      case "restart_instance": {
        const id = note.names[0] ?? "";
        return {
          key,
          title: t`Restarts only container ${id} on this server`,
          detail: t`Keeps its identity and files.`,
        };
      }
      case "shares_a_name": {
        const [shared = "", network = "", ...others] = note.names;
        const also = others.join(", ");
        return {
          key,
          title: t`More than one container answers to ${shared} on ${network}`,
          detail: t`This one and ${also} do: point what uses it at a name only one of them has.`,
          more: t`What asks for ${shared} there can reach either.`,
        };
      }
      case "volumes_stay": {
        const names = note.names.join(", ");
        return {
          key,
          title: t`${name} keeps what is in ${names} as it is`,
          detail: applied
            ? t`Check that it reads its data, and restore a backup if it won't.`
            : t`Check that it will before you apply, and restore a backup if it won't.`,
          more: t`A rollback puts back its spec, not its data, so if a newer version changed that data, such as with a migration, the older one may not read it.`,
        };
      }
      case "clickhouse_admin_link": {
        const [app, user] = note.names;
        return {
          key,
          amber: true,
          title: t`${app} connects as administrator ${user}`,
          detail: t`It can read and change every database. Only one app link can use this administrator.`,
        };
      }
      case "clickhouse_upgrade":
        return {
          key,
          title: t`ClickHouse upgrades in place`,
          detail: t`If the new release doesn't become healthy, the old one starts again on the same data.`,
        };
      case "clickhouse_major_upgrade":
        return {
          key,
          title: t`A native backup runs before the ClickHouse upgrade`,
          detail: t`If the backup fails, the upgrade stops. If the new release doesn't become healthy, the old one starts again on the same data.`,
        };
      case "clickhouse_password":
        return {
          key,
          title: t`ClickHouse restarts with a password hash`,
          detail: t`Clients with their own settings need the new password.`,
        };
      case "clickhouse_logs":
        return {
          key,
          title: t`ClickHouse restarts with bounded logging`,
          detail: t`Existing logs stay on disk.`,
        };
      case "first_steps":
        return { key, title: t`What to do first`, detail: note.message };
      // An agent from before fleet upgrades is upgraded once by the install script on its server (ADR 0094).
      case "ssh_keys_unavailable":
      case "ssh_keys_upgrade":
        return {
          key,
          amber: true,
          title: note.message,
          detail:
            note.reason === "ssh_keys_upgrade" && mayUpdateAgents ? (
              <UpgradeAgentTextLink serverId={note.from} />
            ) : undefined,
        };
      case "older_agent": {
        const names = list(note.names);
        return note.names.length === 1
          ? {
              key,
              title: t`${names}'s agent is older than fleet upgrades, so it isn't in this change`,
              detail: t`Upgrade it by running the install script on it once.`,
            }
          : {
              key,
              title: t`${names} have agents older than fleet upgrades, so they aren't in this change`,
              detail: t`Upgrade each by running the install script on it once.`,
            };
      }
      // A fleet action leaves out what isn't connected (ADR 0094).
      case "servers_offline": {
        const names = list(note.names);
        // Waiting for their agents where the fleet says every one is; down otherwise (#1049's review, M3).
        const waiting =
          note.names.length > 0 &&
          note.names.every((name) => fleetServers?.find((s) => s.name === name)?.connection === Connection.PENDING);
        if (waiting) {
          return note.names.length === 1
            ? {
                key,
                title: t`${names} is waiting for its agent, so it isn't in this change`,
                detail: t`Run it again once its agent connects.`,
              }
            : {
                key,
                title: t`${names} are waiting for their agents, so they aren't in this change`,
                detail: t`Run it again once their agents connect.`,
              };
        }
        return note.names.length === 1
          ? {
              key,
              title: t`${names} is down, so it isn't in this change`,
              detail: t`Run it again once it's back.`,
            }
          : {
              key,
              title: t`${names} are down, so they aren't in this change`,
              detail: t`Run it again once they're back.`,
            };
      }
      case "panel_domains_unguarded":
        // A state a person confirms with in view: what Dockwell read, it can't promise is all (ADR 0089).
        return { key, title: t`No login or address limit found on the old proxy`, detail: note.names.join(", ") };
      case "panel_domains_unsure":
        return {
          key,
          title: t`No clear answer for ${note.names.join(", ")}`,
          detail: t`A request answered 404, which says nothing of a login.`,
        };
      case "panel_domains_asked_from": {
        const from = note.names[0] ?? "";
        return {
          key,
          title: t`Asked from ${from}`,
          detail: t`An address limit that lets in this server or private networks can't be seen.`,
        };
      }
      case "backup_first":
        return {
          key,
          title: t`Its volumes are backed up first`,
          more: t`If a backup fails, the upgrade stops there, with nothing else done. Undoing this puts the old version back, but not what the new one changed in its data: restore the backup for that.`,
        };
      case "backup_unmeasured":
        return {
          key,
          title: t`The hour ${name}'s backup gets is a guess`,
          detail: t`Back it up once from Backups, and the next plan goes by how large that was.`,
          more: t`It took too long to measure. If an hour is too short, this stops there, with nothing else done.`,
        };
      case "undo_backup_first": {
        const [taken = "", ...ids] = note.names;
        const which = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(ids);
        const when = taken ? formatDateTime(new Date(taken), i18n.locale) : "";
        const gone = ids.length === 0;
        return {
          key,
          title: t`The old version may not read its data`,
          detail: applied
            ? gone
              ? t`Check that the app reads its data.`
              : t`Check that the app reads its data, and if it doesn't, restore ${which}, from ${when}.`
            : gone
              ? t`Back up what you can't lose before this.`
              : t`Restore ${which}, from ${when}, from Backups after this.`,
          more: applied
            ? gone
              ? t`This put the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it. The backup the upgrade took first is gone.`
              : t`This put the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it. The upgrade backed it up first.`
            : gone
              ? t`This puts the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it. The backup the upgrade took first is gone.`
              : t`This puts the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it. The upgrade backed it up first.`,
        };
      }
      case "no_backup":
        return {
          key,
          title: t`No backup is taken first`,
          detail: t`Back up what you can't lose first.`,
          more: t`You asked for none. Undoing this puts the old version back, but not what the new one changed in its data, such as a database it migrated.`,
        };
      case "raises_features": {
        const [from = "", to = ""] = note.names;
        return {
          key,
          title: t`${name}'s features go up to ${from} before it moves to ${to}`,
          detail: t`Undoing this puts back ${from}. The release before it can't run the data.`,
          more: t`MongoDB moves only from data at the release it leaves, so its feature compatibility version goes up to ${from} first, and its data may then use ${from}'s features.`,
        };
      }
      case "provider_links_stop": {
        // How many people sign in to Dockwell with the provider (ADR 0095).
        const count = Number(note.names[0] ?? "0");
        return {
          key,
          title: plural(count, {
            one: `# person signs in to Dockwell with ${name}`,
            other: `# people sign in to Dockwell with ${name}`,
          }),
          detail: t`They'd sign in with their passkeys instead, and the sessions it began end.`,
        };
      }
      case "tasks_as_root": {
        const tasks: string[] = [];
        for (let i = 0; i + 1 < note.names.length; i += 2) tasks.push(`${note.names[i]}: ${note.names[i + 1]}`);
        const list = tasks.join("; ");
        return {
          key,
          title: t`${name}'s scheduled tasks get the same reach`,
          detail: t`They are ${list}.`,
          more: t`They run in what ${name} runs, so they reach what it reaches on its server too.`,
        };
      }
      case "lowers_release": {
        const [, to = "", features = ""] = note.names;
        return features
          ? {
              key,
              title: t`${name}'s data uses ${features}'s features, which ${to} can't run`,
              detail: t`Lower its feature compatibility version to ${to} first.`,
              more: t`Its last reading says so. Applying this stops before it moves, with nothing changed.`,
            }
          : {
              key,
              title: t`${name} moves back to ${to} only if its data allows`,
              detail: t`Lower its feature compatibility version to ${to} first if it's higher.`,
              more: t`Before it moves, Dockwell asks what features its data uses, and stops with nothing changed if ${to} can't run them.`,
            };
      }
      case "unbacked_move":
        return {
          key,
          title: t`${name}'s data isn't backed up first`,
          detail: t`Back it up yourself before you apply this.`,
          more: t`It isn't in a volume Dockwell made. Undoing this puts the old release back, not what the new one changed in its data.`,
        };
      case "tmpfs_no_size": {
        const [target = ""] = note.names;
        return {
          key,
          title: t`${name}'s tmpfs at ${target} has no size`,
          detail: t`Give it one, such as ${target}:size=64m, or give ${name} a memory limit.`,
          more: t`It can take half the server's memory.`,
        };
      }
      case "loss_partition":
        return {
          key,
          title: t`A lost server can still serve direct traffic`,
          detail: t`While a lost server is cut off but still running, its copy can keep serving visitors who reach that server directly. It stops when the server reconnects.`,
        };
      case "loss_eligibility":
        return {
          key,
          title: t`Only stateless, automatically placed services move`,
        };
      case "loss_guard":
        return {
          key,
          title: t`Recovery waits for the control plane to reach the same bound`,
          detail: t`If more than half of the source pool is unreachable, recovery waits because the control plane's network may be down.`,
        };
      // A link across servers (ADR 0134): the path it opens, how far, and how.
      case "promotion_no_path": {
        const [app = "", server = "", target = "", database = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`${app} on ${server} has no working path to ${target}, so it loses ${database}`,
        };
      }
      case "promotion_cache_admin_password": {
        const [reader = "", readerId = "", environment = "", cache = "", target = "", targetId = ""] = note.names;
        return {
          key,
          amber: true,
          title: (
            <Trans>
              <RefLink kind="app" id={readerId} look="plain">
                {reader}
              </RefLink>{" "}
              will send the administrator password for {cache} across each server's bridge in clear text
            </Trans>
          ),
          detail: (
            <>
              <Trans>The promotion can go ahead. Give the app its own cache user or move it beside the cache.</Trans>{" "}
              {!applied && <PlaceCacheReader {...{ reader, readerId, environment, cache, target, targetId }} />}
            </>
          ),
        };
      }
      case "promotion_cache_topology": {
        const [cache = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`The promoted ${cache} may be unreachable to apps on other servers`,
          detail: t`For connections across servers, use a supported standalone Redis or Valkey.`,
          more: note.message,
        };
      }
      case "promotion_cache_agent": {
        const [target = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`The agent on ${target} can't end sessions when it rotates a cache password`,
          detail: t`Update the agent so it can disconnect sessions that used the old password.`,
        };
      }
      case "promotion_cache_scope": {
        const [cache = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`A remote app in another environment uses a login without its own key prefix on ${cache}`,
          detail: t`Reconnect the app with its own prefixed cache user or run it beside the cache.`,
        };
      }
      case "drain_no_path":
        return {
          key,
          amber: true,
          title: t`Some replicas stay, as no other server has a private path to their database`,
          detail: (
            <Link to="/servers">
              <Trans>Open private network</Trans>
            </Link>
          ),
          more: note.message,
        };
      case "drain_beside":
        // The scheduler says why a replica needs to stay beside its database (ADR 0134).
        return {
          key,
          amber: true,
          title: t`Some replicas stay beside the database they read`,
          more: note.message,
        };
      case "cache_link_password":
        return {
          key,
          amber: true,
          title: t`The app's cache password crosses each server's bridge in clear text`,
          detail: t`WireGuard encrypts it between servers.`,
        };
      case "cache_admin_link_password": {
        const [cache = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`The administrator password for ${cache} crosses each server's bridge in clear text`,
          detail: t`WireGuard encrypts it between servers.`,
        };
      }
      case "clickhouse_link_password":
        return {
          key,
          amber: true,
          title: t`ClickHouse sends the app password in clear text inside each server`,
          detail: t`WireGuard encrypts it between servers.`,
        };
      case "port_path_far": {
        const [database = "", ms = "", from = "", total = ""] = note.names;
        return {
          key,
          title: t`${database} is ${ms} ms from ${from}`,
          detail:
            Number(total) >= 1000
              ? t`Each query waits that long, so a page that makes 30 queries one after another takes over a second more.`
              : t`Each query waits that long, so a page that makes 30 queries one after another takes ${total} ms more.`,
        };
      }
      case "port_path_relay": {
        const [from = "", to = "", relay = ""] = note.names;
        return { key, title: t`${from} reaches ${to} through ${relay}, which carries it encrypted` };
      }
      case "environment_link_wait": {
        const [app = "", on = "", link = ""] = note.names;
        return {
          key,
          title: t`${app} starts on ${on} once DNS answers for its link ${link} on the environment's private network`,
          detail: t`If it doesn't reach its database within 30 s of starting, its step fails and the change rolls back.`,
        };
      }
      case "link_apart_again": {
        const [app = "", on = "", database = "", link = ""] = note.names;
        return {
          key,
          title: t`${app} runs on ${on}, where ${database} doesn't, so Dockwell prepares the private network for its link ${link}`,
        };
      }
      case "link_together": {
        // A reader lands on its database's server, so it joins the link network there (the review's H2).
        const [app = "", on = "", database = "", network = ""] = note.names;
        return {
          key,
          title: t`${app} runs on ${on} beside ${database}, so it reaches it there on the link network ${network}`,
          detail: t`By the same private name its link holds.`,
        };
      }
      case "catalog_need_server": {
        // A database an install makes beside an app on several servers runs on one of them, and why (ADR 0134). With
        // no load known, the sixth name says whether the fewest services or the first name decided it.
        const [database = "", on = "", app = "", others = "", why = "", free = "", memory = "", cpu = ""] = note.names;
        const detail = t`${app} on ${others} reaches it by its private name.`;
        if (why === "picked") return { key, title: t`${database} runs on ${on} alone, as picked`, detail };
        if (why === "unknown")
          return {
            key,
            title:
              free === "fewest"
                ? t`${database} runs on ${on} alone: no server of ${app}'s has said its load yet, so it takes the one running the fewest services`
                : t`${database} runs on ${on} alone: no server of ${app}'s has said its load yet, so it takes the first by name`,
            detail,
          };
        const memoryFree = free ? `${formatBytes(BigInt(free), i18n.locale)} (${memory}%)` : `${memory}%`;
        return {
          key,
          title: t`${database} runs on ${on} alone: the most free memory of ${app}'s servers, ${memoryFree}, and ${cpu}% CPU free`,
          detail,
        };
      }
      case "link_apart": {
        // A reader goes where its database isn't, so the link takes the name
        // every server answers (ADR 0134).
        const [app = "", on = "", database = "", link = "", name = ""] = note.names;
        return {
          key,
          title: t`${app} runs on ${on}, where ${database} doesn't, so its link ${link} takes ${database}'s private name`,
          detail: t`${name}, which every server answers. ${app} restarts with it.`,
        };
      }
      // A new PostgreSQL's reader whose agent is too old to check it starts without waiting for its name, as
      // before ADR 0134's checks; the fix is upgrading the agent, one step away (the check's C4).
      case "link_unchecked_agent": {
        const [app = "", server = "", database = "", id = ""] = note.names;
        if (!server) break;
        const update = id && mayUpdateAgents && agentBehind(id);
        return {
          key,
          amber: true,
          server,
          title: t`${server}'s agent is too old to check whether ${app} reaches ${database}`,
          detail: update ? (
            <>
              {t`${app} starts there without waiting for its name.`} <UpgradeAgentTextLink serverId={id} />
            </>
          ) : (
            t`${app} starts there without waiting for its name.`
          ),
        };
      }
      case "link_cut": {
        const [server = "", apps = "", database = "", end = "", databaseId = "", appId = ""] = note.names;
        // Its ways out, one step away: the database's page, where Move is, and the app's, where its need's
        // Use another database is (the review's L6).
        return end === "database"
          ? {
              key,
              title: t`Removing ${server} cuts the link of ${apps} to ${database}, which runs there`,
              ...(databaseId || appId
                ? {
                    detail: (
                      <>
                        {databaseId ? (
                          // Move is on the service's own page, which opens with it (the re-check's R7).
                          <Link to="/apps/$serviceId" params={{ serviceId: databaseId }} search={{ add: "move" }}>
                            <Trans>Move {database}</Trans>
                          </Link>
                        ) : null}
                        {databaseId && appId ? " · " : null}
                        {appId ? (
                          <Link to="/apps/$serviceId" params={{ serviceId: appId }}>
                            <Trans>Use another database</Trans>
                          </Link>
                        ) : null}
                      </>
                    ),
                  }
                : {}),
            }
          : { key, title: t`Removing ${server} cuts the link of ${apps} on it to ${database}, whose path closes` };
      }
      case "cache_admin_password_stays": {
        const [server = "", database = "", databaseId = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`${server} may have held the administrator password for ${database}`,
          detail: databaseId ? (
            <Link to="/databases/$serviceId" params={{ serviceId: databaseId }} hash="connect">
              <Trans>Change password</Trans>
            </Link>
          ) : (
            t`Change it from the database page.`
          ),
        };
      }
      case "link_set_once": {
        const [apps = "", database = ""] = note.names;
        return {
          key,
          title: t`${apps} keeps the password it installed with, so its old password still signs in to ${database}`,
          detail: t`Rotate anyway gives it a new one, which cuts ${apps} off until it's given that.`,
        };
      }
      case "link_new_password": {
        const [server = "", user = "", database = "", apps = "", ends = "ends"] = note.names;
        return {
          key,
          title:
            ends === "ends"
              ? t`${user} gets a new password on ${database}, and every session it has open ends`
              : t`${user} gets a new password on ${database}, and the sessions it has open keep running until they close`,
          detail:
            ends === "ends"
              ? t`${server} held its password. ${apps} on other servers restarts with the new one.`
              : t`${server} held its password. ${apps} on other servers restarts with the new one. Restarting ${database} ends the open sessions.`,
        };
      }
      case "link_taken_on": {
        // The app brought this user with it: its password is the app's own (ADR 0134). Its secret is a step away
        // (the re-check's R7).
        const [server = "", user = "", database = "", apps = "", appId = ""] = note.names;
        return {
          key,
          amber: true,
          title: t`${user}'s password on ${database} stays as ${apps} set it, though ${server} held it`,
          // In this order: the database user takes the new password from the app, then the app reads it from
          // its secret (the third check's C7).
          detail: appId ? (
            <Trans>
              Change it in {apps} first, then{" "}
              <Link to="/apps/$serviceId/environment" params={{ serviceId: appId }}>
                in its secret
              </Link>
              .
            </Trans>
          ) : (
            t`Change it in ${apps} first, then in its secret.`
          ),
        };
      }
      case "fleet_move_cache_early_writes":
        return {
          key,
          amber: true,
          title: t`Unmanaged clients can reach the destination during the move`,
          detail: t`Their writes there are lost if the move rolls back.`,
        };
      case "fleet_move_cache_accounts": {
        const users = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(note.names);
        return {
          key,
          title: t`Move cache users ${users} and keep their passwords`,
          detail: t`Dockwell checks that apps can sign in before switching them to the destination.`,
        };
      }
      case "fleet_move_links": {
        const apps = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(note.names);
        return { key, title: t`Update links and restart ${apps} after the service starts on its destination` };
      }
      case "loss_rebalance": {
        const [source, destination] = note.names;
        return {
          key,
          title:
            source && destination
              ? t`Check a new replica on ${destination} before removing the copy on ${source}`
              : note.message,
        };
      }
      case "fleet_restart": {
        // A move keeps a service's count of copies, so it restarts it, as a deploy of
        // a single replica does (ADR 0147).
        const [service = "", where = "", unavailable = ""] = note.names;
        return {
          key,
          title: t`${service} restarts on ${where}`,
          ...(unavailable ? { detail: t`${service} is unavailable until it starts there.` } : {}),
        };
      }
      case "lost_replica": {
        const [source, destination] = note.names;
        return {
          key,
          title:
            source && destination ? t`Replace a replica of ${name} from ${source} on ${destination}` : note.message,
        };
      }
      case "fleet_move_copy": {
        const [size = "", source = "", target = ""] = note.names;
        return {
          key,
          title: t`Copy ${size} while ${name} runs on ${source}`,
          detail: t`Connections pause during the final copy and health check on ${target}.`,
        };
      }
      case "fleet_move_estimate": {
        const [duration = "", rate = "", pack, unpack, importTime] = note.names;
        if (pack && unpack && importTime) {
          return {
            key,
            title: t`Estimated time while the service is stopped`,
            detail: t`Allow ${pack} to pack, ${duration} to transfer at ${rate}/s, ${unpack} to unpack and ${importTime} to verify and install the files. Startup and the health check take additional time.`,
          };
        }
        return {
          key,
          title: t`Allow about ${duration} for the final transfer`,
          detail: t`Measured at ${rate}/s, plus time to verify the data and start the service.`,
        };
      }
      case "fleet_move_disk": {
        const [target = "", size = "", source = "", spool = ""] = note.names;
        return {
          key,
          title: t`${target} needs about ${size} of free disk space`,
          detail: source ? t`${source} needs about ${spool} to stage its archives.` : undefined,
        };
      }
      case "fleet_move_return": {
        const [source = ""] = note.names;
        return {
          key,
          title: t`${source} keeps the old volumes for 7 days`,
          detail: t`Move back copies the latest data before starting the service there.`,
        };
      }
      case "fleet_move_route": {
        const [target = ""] = note.names;
        return {
          key,
          title: t`${name} follows the service after its health check`,
          detail: t`If you manage DNS yourself, update the record to ${target}.`,
        };
      }
      case "undo_no_backup":
        return {
          key,
          title: t`The old version may not read its data`,
          detail: applied
            ? t`Check that the app reads its data, and restore a backup of your own if it doesn't.`
            : t`Back up what you can't lose first, or stay on the new version.`,
          more: applied
            ? t`This put the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it, and no backup was taken.`
            : t`This puts the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it, and no backup was taken.`,
        };
      case "values_latest": {
        const names = note.names.join(", ");
        return {
          key,
          title: t`${name} runs with the latest value of ${names}`,
          detail: t`To go back on a value, change it in Variables.`,
          more: t`A rollback puts back which variables and secrets it uses, not what they held then.`,
        };
      }
      case "kept_logs_offline": {
        const [server = ""] = note.names;
        return {
          key,
          title: t`${server} is offline, so what it kept of ${name} stays on its disk until it's back`,
          more: t`It can't be read meanwhile, and it goes once the server is back and the 7 days are up.`,
        };
      }
      case "updates_project": {
        // A plan kept from before it said what would go has names all the same, and only
        // its message says what it deletes.
        if (!note.named) break;
        const [project = "", ...running] = note.names;
        const names = running.join(", ");
        const deleted = note.deleted.join(", ");
        return {
          key,
          // What it deletes is the fact to weigh, so it's in the title.
          title:
            deleted !== ""
              ? t`${project} already runs ${names}, and this deletes ${deleted}`
              : t`${project} already runs ${names}`,
          detail: t`If that isn't what you meant, change name: in the file to give it a project of its own.`,
          more:
            deleted !== ""
              ? t`A service of the same name in the file replaces it, and one the file doesn't name is deleted.`
              : t`A service of the same name in the file replaces it.`,
        };
      }
      case "digest_pinned": {
        const [image = "", revision = "", digest = ""] = note.names;
        if (digest === "") break;
        return {
          key,
          title: t`${name} runs ${image} as revision ${revision} ran it, ${digest}, even if the tag has moved since`,
        };
      }
      case "digest_gone": {
        const [image = "", revision = "", digest = ""] = note.names;
        if (digest === "") break;
        return {
          key,
          title: t`The ${image} that revision ${revision} ran, ${digest}, isn't on the server, and its registry won't give it, so ${name} runs what ${image} is now`,
        };
      }
      case "digest_differs": {
        const [image = "", revision = ""] = note.names;
        if (revision === "") break;
        return {
          key,
          title: t`Revision ${revision} ran different images of ${image} on each server, so ${name} runs what ${image} is now`,
        };
      }
      case "catalog_source_refuses": {
        // The catalog's own check says why, in its words, after the file it's about.
        const [file = ""] = note.names;
        const at = note.message.indexOf(": ");
        const why = at < 0 ? note.message : note.message.slice(at + 2);
        return { key, title: t`Leaves out ${file}`, detail: why };
      }
      case "catalog_source_takes_away": {
        const names = note.names.join(", ");
        return {
          key,
          title: t`Takes away ${names}`,
          more: t`Installs of them keep running, with no upgrades.`,
        };
      }
      case "catalog_source_removed":
        return {
          key,
          title: t`Its apps leave the catalog`,
          more: t`Installs of them keep running, with no upgrades.`,
        };
      // A host such as GitHub serves a fork's commits through the repository it was forked from.
      case "catalog_source_unnamed":
        return {
          key,
          title: t`No branch or tag is at this commit now`,
          detail: t`Check it's the commit you mean.`,
          more: t`It may be an older commit, or a fork's.`,
          notice: true,
        };
      case "catalog_source_unlisted":
        return {
          key,
          title: t`Dockwell couldn't list the repository's branches and tags`,
          detail: t`Check it's the commit you mean.`,
          notice: true,
        };
      case "catalog_source_takes": {
        const ids = note.names.join(", ");
        return {
          key,
          title: t`Takes ${ids} from another catalog`,
          more: t`This catalog comes first, so the catalog shows its apps.`,
        };
      }
      case "catalog_source_gives": {
        const ids = note.names.join(", ");
        return {
          key,
          title: t`${ids} will come from another catalog`,
          more: t`Nothing installed from this catalog upgrades to them.`,
        };
      }
      case "catalog_source_strands": {
        const projects = note.names.join(", ");
        return {
          key,
          title: t`${projects} will have no upgrades`,
          more: t`Each keeps running as it is.`,
        };
      }
      case "catalog_need_other_engine": {
        // No dump reads across engines, so this is the fact to weigh before anything (ADR 0084).
        const [app = "", before = "", after = ""] = note.names;
        return {
          key,
          title: t`${app}'s data stays in ${before}; ${after} starts empty`,
          detail: t`Undo this change to put ${app} back on its data.`,
        };
      }
      case "exposed_more":
        return {
          key,
          title: t`The file writes more variables in plain sight than these`,
          detail: t`Read it for the rest before you pass one a secret.`,
        };
      case "exposed_variable": {
        const [variable = "", field = ""] = note.names;
        const where =
          field === "healthcheck"
            ? t`health check`
            : field === "driver_opts"
              ? t`driver options`
              : field === "environment"
                ? t`environment variable names`
                : field;
        // The API says where the value came from, and an .env is where someone may not have looked.
        const fromEnv = note.from === "env_file";
        // A file's own field, in its own words, so its name says how many it is.
        const several = field === "environment" || (field.endsWith("s") && field !== "dns" && field !== "tmpfs");
        const title = several
          ? fromEnv
            ? t`${name}'s ${where} hold the value of ${variable} from your .env`
            : t`${name}'s ${where} hold the value of ${variable}`
          : fromEnv
            ? t`${name}'s ${where} holds the value of ${variable} from your .env`
            : t`${name}'s ${where} holds the value of ${variable}`;
        return {
          key,
          title,
          ...(field === "command" || field === "entrypoint"
            ? {
                detail: t`To keep it hidden, write the ${where} as a list, with each word its own variable.`,
                more: t`Anyone who can read this app can see it. Its value has a space, a quote or another character Compose reads as part of the line, so one name can't stand for it.`,
              }
            : field === "environment"
              ? {
                  detail: t`Don't write a secret in a variable's name.`,
                  more: t`Anyone who can read this app can see it. Only a variable's value is hidden.`,
                }
              : {
                  detail: t`If it's a secret, set it in environment for the app to read instead.`,
                  more: t`Anyone who can read this app can see it, as it can't be hidden there.`,
                }),
        };
      }
      case "dns_move_unproxy": {
        const [domain = "", toProvider = "", scope = ""] = note.names;
        const fleet = scope === "fleet";
        return {
          key,
          title:
            domain && toProvider
              ? t`${domain} leaves Cloudflare's proxy for DNS-only records at ${toProvider}`
              : `${note.message}.`,
          detail: fleet
            ? t`Anyone can look up the servers' addresses at ${toProvider} from now on, and the proxy no longer protects them. Undo cancels the move while public DNS still points at Cloudflare, but the addresses stay known. This also covers address changes on those servers while the move runs.`
            : t`Anyone can look up the server's address at ${toProvider} from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known.`,
        };
      }
      case "dns_move_dnssec": {
        const [, zone = "", fromProvider = ""] = note.names;
        return {
          key,
          title: zone && fromProvider ? t`${zone} is signed with DNSSEC at ${fromProvider}` : `${note.message}.`,
          detail: t`Remove the DS record at your registrar before turning off DNSSEC and changing nameservers.`,
        };
      }
    }
    const [title, detail] = factAndRest(note.message);
    return { key, title, detail };
  });
  const routes = (plan?.servers ?? []).flatMap((server) =>
    server.steps.flatMap((step, i) => {
      const key = `${server.serverId}/${step.resourceId}/${i}`;
      const out: Notice[] = [];
      const returning = words.returning(step.returningContainers, server.serverName);
      if (returning) out.push({ key: `returning-${key}`, title: returning });
      const handEdited = words.handEdited(step.handEditedBeside, server.serverName);
      if (handEdited) out.push({ key: `hand-edited-${key}`, title: handEdited });
      // What DNS said as this was planned stops mattering once the domain serves.
      const dns = serving.includes(step.domainCheck?.domain ?? "") ? "" : words.domain(step.domainCheck);
      if (dns) out.push({ key: `dns-${key}`, title: dns });
      return out;
    }),
  );
  // These say what a pull does, which is no warning: there is nothing to weigh.
  // And what an edit kept of an app's own values: information, which an aside says once.
  const quiet = new Set([
    "pulls_again",
    "leaves_pin",
    "starts_stopped",
    "keeps_env",
    "catalog_source_reads",
    "catalog_source_adds",
    "catalog_source_changes",
    "catalog_source_commit",
    "catalog_source_restores",
    "catalog_source_follows",
    "catalog_source_pinned",
    "catalog_source_followed",
    "labels_only",
    "servers_unchanged",
    "control_server",
    "placement",
    "pin_changes",
    "route_moves",
    "cordon",
    "uncordon",
    "drain_cordoned",
    "drain_control",
    "fleet_route",
    "fleet_records_follow",
    "fleet_address_slot",
    "fleet_ingress_away",
    "fleet_ingress_waiting",
    "dns_move_start",
    "dns_move_take_on",
    "dns_move_cancel",
    "dns_move_cancel_release",
    "dns_move_finish",
    "dns_move_finish_release",
    "dns_move_wildcard_start",
    "dns_move_wildcard_finish",
    "dns_move_wildcard_cancel",
    "ufw_takeover",
    "ufw_restore",
    "ufw_restore_traffic",
    "firewall_proxy_ports_closed",
    "firewall_proxy_ports_opened",
    "port_path",
    "port_path_wait",
  ]);
  const fromRollouts = rollouts
    .filter((line) => line.warn)
    .map(
      (line): Notice => ({
        key: line.key,
        title: line.lead ?? line.text,
        detail: line.lead ? `${line.text}.` : undefined,
      }),
    );
  return [
    ...rest,
    ...fromRollouts,
    ...routes,
    ...notes.filter((_, i) => {
      const note = worthWarning[i];
      // Older source plans carry only a sentence, including unnamed-commit warnings.
      if (note?.reason === "catalog_source_commit" && note.names.length === 0) return true;
      return !quiet.has(note?.reason ?? "");
    }),
  ];
}

/**
 * What is worth knowing beyond the diff, quietly, from the plan's steps: data
 * it brings back, and a health check it can't know yet.
 */
export function useAsides(plan: Plan | undefined, applied: boolean): Notice[] {
  const { t, i18n } = useLingui();
  const words = useChangeWords();
  const detected = useDetectionWords();
  const rollouts = useRolloutLines(plan);
  // A build through a GitHub App's installation names its account (ADR 0098).
  const throughApp = (plan?.servers ?? []).some((s) => s.steps.some((st) => st.build?.gitLogin));
  const apps = useGitHubApps(throughApp).data?.apps;
  const out: Notice[] = [];
  // Nothing to warn of: it says only that this may come to nothing.
  const image = plan?.intent?.image ?? "";
  for (const [i, note] of (plan?.notes ?? []).entries()) {
    const name = note.resource?.name ?? "";
    if (note.reason === "ufw_takeover") {
      out.push({
        key: `ufw-takeover-${i}`,
        title: t`Your ufw rules stay on disk for undo. Forwarding for Podman, LXD or libvirt installed later stays blocked.`,
      });
    }
    // The firewall policy step also says when ufw comes back.
    if (
      note.reason === "ufw_restore" &&
      !plan?.servers.some((server) =>
        server.steps.some(
          (step) =>
            step.resource?.kind === "firewall.policy" &&
            step.resource.scope === note.resource?.scope &&
            step.changes.some((field) => field.path === "ufw_evidence" && !field.to),
        ),
      )
    ) {
      out.push({
        key: `ufw-restore-${i}`,
        title: t`Enable ufw before removing the imported rules`,
      });
    }
    if (note.reason === "ufw_restore_traffic") {
      // Separate words that the list formatter would attach to a rule name.
      // Punctuation and the names themselves keep their original spacing.
      const rules = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" })
        .formatToParts(note.names)
        .map(({ type, value }) =>
          type === "literal" ? value.replace(/^\p{Letter}/u, " $&").replace(/\p{Letter}$/u, "$& ") : value,
        )
        .join("");
      out.push({
        key: `ufw-restore-traffic-${i}`,
        title:
          note.names.length === 1
            ? t`Rule ${rules} allows traffic that ufw will block after it is restored.`
            : t`Rules ${rules} allow traffic that ufw will block after it is restored.`,
      });
    }
    if (note.reason === "route_check") {
      const domain = note.names[0];
      out.push({
        key: `route-check-${i}`,
        title: domain ? t`Checks ${domain} every minute` : note.message,
      });
    }
    if (note.reason === "leaves_pin") {
      out.push({
        key: "leaves-pin",
        title:
          image && name
            ? t`Pulls ${image} again, and replaces ${name} with what that names now, in place of the digest it's pinned to.`
            : note.message,
      });
    }
    // External access crosses the network unencrypted, which it says once, with the safer
    // way beside it where the page that opened the plan offers one (#798).
    if (note.reason === "unencrypted") {
      out.push({
        key: `unencrypted-${i}`,
        reason: note.reason,
        notice: true,
        title: t`The connection to ${name} isn't encrypted`,
        detail: t`An SSH tunnel is the safer way`,
      });
    }
    // Only the server can say a plan will start what isn't running, and it says how it found it.
    if (note.reason === "starts_stopped") out.push({ key: `starts-${i}`, title: `${note.message}.` });
    // What serving a domain from every server does, which there's nothing to weigh in (ADR 0120, ADR 0129).
    if (note.reason === "fleet_route") {
      const [domain = "", ...servers] = note.names;
      const on = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(servers);
      out.push({
        key: `${note.reason}-${i}`,
        title: on
          ? t`${domain} is served from ${on}, each sending requests to the healthy replicas wherever they run.`
          : `${note.message}.`,
      });
    }
    // A server the plan leaves out for now, which Dockwell adds once it's back (ADR 0120, #1049).
    if (note.reason === "fleet_ingress_away" || note.reason === "fleet_ingress_waiting") {
      const [, server = "", , awaited = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        // Only a plan that awaits the server says it's added when it's back: an older one, made before the control
        // plane did that, says its own sentence (the review's L3).
        title:
          !server || awaited !== "awaited"
            ? `${note.message}.`
            : note.reason === "fleet_ingress_waiting"
              ? t`${server} is waiting for its agent · added when it connects`
              : t`${server} is down · added when it's back`,
      });
    }
    if (note.reason === "fleet_records_follow") {
      const [domain = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title: t`Each server's DNS record is written once it serves ${domain} with its certificate, and taken out within 30 s while it doesn't.`,
      });
    }
    if (note.reason === "dns_move_start") {
      const [domain = "", fromProvider = "", toProvider = "", zone = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          domain && fromProvider && toProvider
            ? t`Writes matching records for ${domain} at ${toProvider} while keeping ${fromProvider} live.`
            : `${note.message}.`,
        detail:
          zone && toProvider
            ? t`Once destination records are live and DNSSEC checks pass, Traffic path will show ${toProvider}'s nameservers for ${zone} to enter at your registrar.`
            : undefined,
      });
    }
    if (note.reason === "dns_move_take_on") {
      const [, toProvider = "", rawCount = ""] = note.names;
      const count = Number(rawCount);
      out.push({
        key: `${note.reason}-${i}`,
        title:
          toProvider && Number.isFinite(count) && count > 0
            ? plural(count, {
                one: `Takes on # matching DNS record already at ${toProvider} without recreating it.`,
                other: `Takes on # matching DNS records already at ${toProvider} without recreating them.`,
              })
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_cancel") {
      const [domain = "", fromProvider = "", toProvider = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          domain && fromProvider && toProvider
            ? t`Removes Dockwell's records for ${domain} at ${toProvider} and keeps ${fromProvider} serving.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_cancel_release") {
      const [domain = "", fromProvider = "", toProvider = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          domain && fromProvider && toProvider
            ? t`Keeps ${domain} serving through ${fromProvider} and lets go of the new records at ${toProvider} without contacting it.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_finish") {
      const [domain = "", fromProvider = "", toProvider = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          domain && fromProvider && toProvider
            ? t`Switches ${domain} to ${toProvider} and removes Dockwell's old records at ${fromProvider}.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_finish_release") {
      const [domain = "", fromProvider = "", toProvider = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          domain && fromProvider && toProvider
            ? t`Switches ${domain} to ${toProvider} and lets go of the old records at ${fromProvider} without contacting it.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_wildcard_start") {
      const [cert = "", domains = "", , toProvider = "", zone = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          cert && domains && toProvider && zone
            ? t`Moves shared certificate ${cert} (${domains}) with ${zone}: renewals hand off to ${toProvider} once public DNS agrees, and Finish switches the certificate to ${toProvider}.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_wildcard_finish") {
      const [cert = "", domains = "", fromProvider = "", toProvider = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          cert && domains && fromProvider && toProvider
            ? t`Switches shared certificate ${cert} (${domains}) to renew through ${toProvider} instead of ${fromProvider}.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "dns_move_wildcard_cancel") {
      const [cert = "", domains = "", fromProvider = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          cert && domains && fromProvider
            ? t`Keeps shared certificate ${cert} (${domains}) renewing through ${fromProvider}.`
            : `${note.message}.`,
      });
    }
    if (note.reason === "fleet_address_slot") {
      const [, service = "", slot = ""] = note.names;
      out.push({
        key: `${note.reason}-${i}`,
        // The address's number is the control plane's; what a person needs is that it has its own.
        title: slot ? t`${service} gets its own fleet address on each server it runs on.` : `${note.message}.`,
      });
    }
    // Where the scheduler puts each replica, and why, as the control plane decided it (ADR 0118).
    if (note.reason === "placement" || note.reason === "pin_changes" || note.reason === "route_moves") {
      out.push({ key: `${note.reason}-${i}`, title: `${note.message}.` });
    }
    if (note.reason === "cordon" || note.reason === "uncordon" || note.reason === "drain_cordoned") {
      const on = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(note.names);
      const many = note.names.length > 1;
      out.push({
        key: `${note.reason}-${i}`,
        title:
          note.reason === "cordon"
            ? many
              ? t`${on} take no new replica; what runs there stays.`
              : t`${on} takes no new replica; what runs there stays.`
            : note.reason === "uncordon"
              ? t`${on} may take replicas again; nothing moves back on its own.`
              : many
                ? t`${on} stay cordoned once drained. Uncordon takes them back.`
                : t`${on} stays cordoned once drained. Uncordon takes it back.`,
      });
    }
    if (note.reason === "drain_control") {
      out.push({
        key: `drain-control-${i}`,
        title: t`The control plane stays on its server: a drain moves apps, not the panel.`,
      });
    }
    // Only the control plane keeps labels, so a change of them alone runs nothing anywhere (ADR 0091).
    if (note.reason === "labels_only") {
      const on = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(note.names);
      out.push({ key: `labels-${i}`, title: t`Labels alone: no step runs on ${on}, online or offline.` });
    }
    // A fleet action's servers that take no step, and the control server an agent upgrade
    // leaves out, are in no wave (ADR 0094).
    if (note.reason === "servers_unchanged") {
      const on = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(note.names);
      out.push({
        key: `unchanged-${i}`,
        title:
          note.names.length === 1
            ? t`${on} needs nothing, so it takes no step.`
            : t`${on} need nothing, so they take no step.`,
      });
    }
    if (note.reason === "control_server") {
      const on = note.names[0] ?? "";
      out.push({
        key: `control-${i}`,
        title: t`${on} is the control server, whose agent is the control plane, so it isn't in this change. Upgrade it by running the install script on it.`,
      });
    }
    // What an edit kept unread of an app's own values, as the server says it, once for each app:
    // the server notes it for each server the app's step is on.
    if (note.reason === "keeps_env") {
      const key = `keeps-${note.resource?.scope ?? ""}/${name}`;
      if (!out.some((n) => n.key === key)) out.push({ key, title: `${note.message}.` });
    }
    // What a catalog's commit holds is what a person reviews it for, and no warning.
    if (note.reason === "catalog_source_reads") {
      const count = note.names.length;
      const names = note.names.join(", ");
      out.push({
        key: `catalog-reads-${i}`,
        title:
          count === 0
            ? t`The catalog shows no apps from this commit.`
            : plural(count, {
                one: `The catalog shows # app from this commit: ${names}.`,
                other: `The catalog shows # apps from this commit: ${names}.`,
              }),
      });
    }
    if (note.reason === "catalog_source_adds") {
      const names = note.names.join(", ");
      out.push({ key: `catalog-adds-${i}`, title: t`Adds ${names}.` });
    }
    if (note.reason === "catalog_source_changes") {
      const names = note.names.join(", ");
      out.push({
        key: `catalog-moves-${i}`,
        title: note.names.length ? t`Moves ${names} on, which an install of each can upgrade to.` : note.message,
      });
    }
    // Which branches and tags are at the commit, as refs/heads/main and refs/tags/v1.
    if (note.reason === "catalog_source_commit" && note.names.length > 0) {
      const at = note.names
        .map((ref) =>
          ref.startsWith("refs/tags/")
            ? t`the tag ${ref.slice("refs/tags/".length)}`
            : t`the branch ${ref.slice("refs/heads/".length)}`,
        )
        .join(", ");
      out.push({
        key: `catalog-commit-${i}`,
        title: plural(note.names.length, {
          one: `It's the commit ${at} is at.`,
          other: `It's the commit ${at} are at.`,
        }),
      });
    }
    if (note.reason === "catalog_source_restores") {
      const projects = note.names.join(", ");
      out.push({
        key: `catalog-restores-${i}`,
        title: t`${projects} can upgrade again, from the catalog each came from.`,
      });
    }
    // Following a branch, as refs/heads/main: what the catalog offers moves, and what runs doesn't.
    if (note.reason === "catalog_source_follows" || note.reason === "catalog_source_followed") {
      const branch = (note.names[0] ?? "").replace(/^refs\/heads\//, "");
      out.push({
        key: `catalog-follows-${i}`,
        title:
          branch === ""
            ? note.message
            : note.reason === "catalog_source_follows"
              ? t`Follows ${branch}: Dockwell moves the catalog along it, by changes you can undo.`
              : t`Dockwell moves it as ${branch} moved.`,
        more: t`Installed apps don't change. An upgrade is a plan you apply.`,
      });
    }
    if (note.reason === "catalog_source_pinned") {
      out.push({
        key: `catalog-pinned-${i}`,
        title: t`Stops following its branch, and stays at this commit until you move it.`,
      });
    }
    if (note.reason === "port_path") {
      const [database = "", port = "", on = "", app = "", from = ""] = note.names;
      out.push({
        key: `port-path-${i}`,
        title: t`Opens ${database}'s port ${port} on ${on} to ${app} on ${from}`,
      });
    }
    if (note.reason === "port_path_wait") {
      // The app's step starts it only once both ends hold its path (ADR 0134).
      const [app = "", on = "", links = ""] = note.names;
      out.push({
        key: `port-path-wait-${i}`,
        title: t`${app} starts on ${on} once the private network holds the path of its link ${links} at both ends`,
        detail: t`If it doesn't reach its database within 30 s of starting, its step fails and the change rolls back.`,
      });
    }
    if (note.reason !== "pulls_again") continue;
    // More than its image may differ on a server, and then the pull doesn't decide it.
    out.push({
      key: "pulls-again",
      title: onlyIfNewer(plan)
        ? t`Pulls ${image} again, and replaces ${name} only if that's a newer image.`
        : t`Pulls ${image} again, and replaces ${name} whatever that finds, as more than its image differs.`,
    });
  }
  // After what says it starts or pulls, as these go on from that. How each step replaces
  // what runs is one line that opens, as the step's own line says how long it's down
  // (#798); what stands out stays a line of its own.
  const how: string[] = [];
  for (const line of rollouts) {
    if (line.warn) continue;
    if (line.notice) out.push({ key: line.key, title: `${line.text}.`, notice: true });
    else how.push(`${line.text}.`);
  }
  // A rollback says this as a warning, as that is when it is news.
  if (plan?.intent?.kind !== IntentKind.ROLL_BACK) {
    for (const note of plan?.notes ?? []) {
      if (note.reason !== "volumes_stay") continue;
      const name = note.resource?.name ?? "";
      const names = note.names.join(", ");
      how.push(t`If ${name} is rolled back, ${names} stays as it is: what the new version writes there isn't undone.`);
    }
  }
  if (how.length === 1) out.push({ key: "rollout", title: how[0] });
  if (how.length > 1) out.push({ key: "rollout", title: t`How this works`, more: how.join(" ") });
  // Browsers keep a permanent redirect, so an undo takes up to a day to reach someone who
  // followed one: said once, however many redirects the plan makes (ADR 0070).
  const keepsRedirect = (plan?.servers ?? []).some((server) =>
    server.steps.some((step) => step.redirects && !step.redirects.temporary && !step.redirects.stops),
  );
  // A redirect that sends back where an earlier one sent from turns what browsers kept
  // into a circle: the same line says that, in its place.
  const reversed = plan?.notes.find((note) => note.reason === "redirect_reversed");
  const [back = "", to = ""] = reversed?.names ?? [];
  if (reversed && back && to) {
    out.push({
      key: "redirect-kept",
      title: t`Browsers keep ${back}'s earlier redirect to ${to} for up to a day. Anyone who loaded ${back} since goes round in a circle until it expires: clearing the browser's cache ends it sooner.`,
      notice: true,
    });
  } else if (keepsRedirect) {
    out.push({
      key: "redirect-kept",
      title: t`Browsers keep a permanent redirect for up to a day, through an undo too.`,
      notice: true,
    });
  }
  const hiddenLogs = new Set<string>();
  const tunnelled = tunnelledRoutes(plan);
  for (const server of plan?.servers ?? []) {
    for (const step of server.steps) {
      const name = step.resource?.name ?? step.resourceId;
      const key = `${server.serverId}/${step.resourceId}`;
      if (step.stays?.exceptedProxyPorts.length && !applied) {
        const ports = step.stays.exceptedProxyPorts.map((port) => `${port}/tcp`).join(", ");
        out.push({
          key: `proxy-exceptions-${key}`,
          title: t`The control plane and every website served on ${ports} stay reachable from these addresses`,
        });
      }
      for (const note of words.ingress(step.ingress, server.serverName))
        out.push({ key: `ingress-${key}-${note.title}`, ...note, server: server.serverName });
      for (const line of reachLines(words, step, server.serverName, tunnelled.has(step.resourceId))) {
        out.push({ key: `answers-${key}-${line}`, title: line, notice: true });
      }
      if (step.goes) out.push({ key: `goes-${key}`, title: words.goes(step.goes), notice: true });
      if (step.moves) out.push({ key: `moves-${key}`, title: words.moves(step.moves), notice: true });
      if (step.redirects) {
        out.push({ key: `redirects-${key}`, title: words.redirects(step.redirects), notice: true });
      }
      // A server's proxy reloads once for all its routes, so it's said once.
      if (reloadsProxy(step) && !out.some((n) => n.key === `reload-${server.serverId}`)) {
        out.push({ key: `reload-${server.serverId}`, ...words.reload(server.serverName), server: server.serverName });
      }
      if (step.restores) out.push({ key: `restores-${key}`, title: t`${name} gets back the data the server kept.` });
      if (step.hidesLogs) hiddenLogs.add(name);
      if (step.build) {
        // What a step builds comes before anything about it stops (ADR 0046).
        const repository = shownRepository(step.build.url);
        const commit = step.build.commit.slice(0, 7);
        const ref = shownRef(step.build.ref);
        // What reading the commit found, when the plan read it: its Dockerfile, or
        // what Railpack makes of it, which is what it builds.
        const d = step.build.detection;
        const railpack = d?.builder === ImageBuild_Builder.RAILPACK;
        const login = step.build.gitLogin;
        const deployKey = deployKeyNameOf(login);
        const gitlabConn = gitlabConnectionNameOf(login);
        const account =
          login && !deployKey && !gitlabConn ? (installationOf(apps, login)?.installation?.account ?? "") : "";
        out.push({
          key: `build-${key}`,
          title: !login
            ? ref
              ? t`Builds ${repository} at ${commit} (${ref}) on ${server.serverName} first. If the build fails, what runs stays as it is.`
              : t`Builds ${repository} at ${commit} on ${server.serverName} first. If the build fails, what runs stays as it is.`
            : deployKey
              ? ref
                ? t`Builds ${repository} at ${commit} (${ref}) on ${server.serverName} first, with deploy key ${deployKey}. If the build fails, what runs stays as it is.`
                : t`Builds ${repository} at ${commit} on ${server.serverName} first, with deploy key ${deployKey}. If the build fails, what runs stays as it is.`
              : gitlabConn
                ? ref
                  ? t`Builds ${repository} at ${commit} (${ref}) on ${server.serverName} first, through GitLab connection ${gitlabConn}. If the build fails, what runs stays as it is.`
                  : t`Builds ${repository} at ${commit} on ${server.serverName} first, through GitLab connection ${gitlabConn}. If the build fails, what runs stays as it is.`
                : account
                  ? ref
                    ? t`Builds ${repository} at ${commit} (${ref}) on ${server.serverName} first, through the GitHub App on ${account}. If the build fails, what runs stays as it is.`
                    : t`Builds ${repository} at ${commit} on ${server.serverName} first, through the GitHub App on ${account}. If the build fails, what runs stays as it is.`
                  : ref
                    ? t`Builds ${repository} at ${commit} (${ref}) on ${server.serverName} first, through the GitHub App. If the build fails, what runs stays as it is.`
                    : t`Builds ${repository} at ${commit} on ${server.serverName} first, through the GitHub App. If the build fails, what runs stays as it is.`,
        });
        // What it builds with, on a line of its own after the build.
        // One span, so its words and code flow as a sentence in the note's row.
        const builtWith = d ? (
          railpack ? (
            <span>
              <Trans>With Railpack, as {detected.what(d)}.</Trans> {detected.steps(d)}
              {detected.packages(d).length > 0 ? ` ${t`Installs ${detected.packages(d).join("; ")}.`}` : null}
            </span>
          ) : d.dockerfile === "Dockerfile" ? (
            d.baseImage ? (
              <span>
                <Trans>
                  With its Dockerfile, from <code>{d.baseImage}</code>.
                </Trans>
              </span>
            ) : (
              <Trans>With its Dockerfile.</Trans>
            )
          ) : d.baseImage ? (
            <span>
              <Trans>
                With its Dockerfile at <code>{d.dockerfile}</code>, from <code>{d.baseImage}</code>.
              </Trans>
            </span>
          ) : (
            <span>
              <Trans>
                With its Dockerfile at <code>{d.dockerfile}</code>.
              </Trans>
            </span>
          )
        ) : step.build.builder === ImageBuild_Builder.RAILPACK ? (
          <Trans>With Railpack, which reads the commit as the build starts.</Trans>
        ) : undefined;
        if (builtWith) out.push({ key: `build-with-${key}`, title: builtWith });
        for (const warning of d && railpack ? detected.warnings(d) : []) {
          out.push({ key: `build-warns-${key}-${warning}`, title: t`Railpack says: ${warning}`, notice: true });
        }
      } else if (step.healthUnknown) {
        out.push({
          key: `health-${key}`,
          title: t`${name} may take longer to be healthy, as its image isn't on the server yet.`,
        });
      }
    }
  }
  if (hiddenLogs.size > 0) {
    const names = new Intl.ListFormat(i18n.locale, { style: "long", type: "conjunction" }).format(
      [...hiddenLogs].sort((a, b) => a.localeCompare(b, i18n.locale)),
    );
    out.push({
      key: "hides-logs",
      // A removal has no undo to bring them back (ADR 0090).
      title:
        hiddenLogs.size === 1
          ? plan?.removes
            ? t`${names}'s kept logs can't be read from then on, and go in 7 days.`
            : t`${names}'s kept logs can't be read from then on, and go in 7 days. Undoing this brings them back.`
          : plan?.removes
            ? t`Kept logs for ${names} become unreadable and expire in 7 days.`
            : t`Kept logs for ${names} become unreadable and expire in 7 days. Undoing the change brings them back.`,
    });
  }
  return out;
}

/** What a plan is about, for the words around it: its one resource's name, or how many. */
export function useSubject(plan: Plan | undefined): string {
  const all = changing(plan);
  if (all.length === 1) return all[0]?.resource?.name ?? "";
  return plural(all.length, { one: "# resource", other: "# resources" });
}

/**
 * The way to a domain's DNS where Dockwell doesn't keep it: its zone to connect, where no
 * connected zone holds it, and the addresses to point it at, to copy (#1049, D3).
 */
function ByHandActions({ addresses, connected }: { addresses: readonly string[]; connected: boolean }) {
  const { t } = useLingui();
  const count = addresses.length;
  return (
    <span className="plan-note-actions">
      {connected ? null : (
        // A button's size, so a finger has 44 px of it on a phone (#1049's review, L2).
        <RouterButtonLink to="/settings/integrations" size="sm" variant="secondary">
          <Trans>Connect Cloudflare</Trans>
        </RouterButtonLink>
      )}
      {count > 0 ? (
        <CopyButton
          text={addresses.join("\n")}
          label={plural(count, { one: "Copy the address", other: "Copy the # addresses" })}
          copiedLabel={t`Addresses copied`}
          size="sm"
          variant={connected ? "secondary" : "ghost"}
        />
      ) : null}
    </span>
  );
}
